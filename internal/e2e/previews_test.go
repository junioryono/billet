package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/ops/fleetops"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// previewsDomain is the domain this suite's previews are served under, a site of its own.
const previewsDomain = "previews.example-preview.net"

// A WORKSPACE'S PREVIEW IS ITS OWNER'S, REACHED THROUGH THE EDGE AND THE NODE'S OWN RELAY
// CHANNEL, AND IT ENDS WITH ITS AUTHORISATION AND ITS COMPUTE (#511, ADR-040).
//
// The owner signs in at the controller's edge over TLS, opens the workspace's preview on an
// origin of its own, is handed a preview session there by a single-use code, and is served
// the guest's port by the simulated backend, which is reached by nothing but a stream the
// plane opens on the channel the node dialled. A port the workspace does not list previews
// nothing; a stream open when the workspace is suspended ends, and the next request is told
// the workspace is not running; a stream open when every session is revoked from the
// controller's host ends too.
func TestAWorkspacesPreviewReachesItsGuestOverTheRelay(t *testing.T) {
	// OCTOCAT (1001) SIGNS IN, the owner grantedWriteAccess proves.
	gh := newSignInGitHub(t, "acme/test")

	edgeCert, edgeKey, pool := edgeCertificate(t)
	previewCert, previewKey := wildcardCertificate(t, pool, "*."+previewsDomain)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-sign-in-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// THE EDGE CLOSES IT FIRST when it stops serving; closing it again only says so.
		if err := ln.Close(); err != nil {
			_ = err
		}
	})

	addr := ln.Addr().String()
	_, port, _ := net.SplitHostPort(addr) //nolint:errcheck // a listener's own address splits
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	host := simulated.NewHost()
	gate := &gatedProvider{}

	opts := append(workspaceStackOpts(host, gate), withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(c *config.Config) {
			c.GitHub = &config.GitHubConfig{Org: "acme", AppID: 12345, InstallationID: 67890}
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: workspaceAllow},
					PreviewPorts: workspacePorts},
			}
			c.Server.Metrics = &config.MetricsConfig{Listen: "127.0.0.1:0"}
			c.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:    &config.EdgeTLSConfig{CertFile: edgeCert, KeyFile: edgeKey},
				GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Previews: &config.EdgePreviewsConfig{Domain: previewsDomain,
					TLS: &config.EdgeTLSConfig{CertFile: previewCert, KeyFile: previewKey}}}
		}))

	s := newStack(t, opts...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	ctl := s.scheduler.Workspaces()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "preview",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	// THE GUEST IS TOLD EACH PREVIEW'S URL, as the edge spells it, through the plane, the
	// node and its backend.
	want := (&config.EdgeConfig{PublicURL: origin, Previews: &config.EdgePreviewsConfig{Domain: previewsDomain}}).
		PreviewOrigin(workspacePorts[0], ws.ID)

	if told, running := host.PreviewURLs(ws.ID); !running || len(told) != 1 || told[0].Port != workspacePorts[0] ||
		told[0].URL != want || want == "" {
		t.Fatalf("the workspace's guest was told the preview URLs %+v (running %t), want %s", told, running, want)
	}

	// THE GUEST'S DEV SERVER, on the workspace's listed port, answering with its path, and on
	// /events?stream=N streaming a line each time the test pokes stream N, until its
	// connection ends: each stream its own, so one that ended takes no other's poke.
	pokes := map[string]chan struct{}{"1": make(chan struct{}), "2": make(chan struct{})}
	host.ServeGuest(ws.ID, int(workspacePorts[0]), serveHTTP(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/events" {
			w.WriteHeader(http.StatusOK)

			for {
				if _, err := io.WriteString(w, "pong\n"); err != nil {
					return
				}

				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}

				select {
				case <-pokes[r.URL.Query().Get("stream")]:
				case <-r.Context().Done():
					return
				}
			}
		}

		_, _ = io.WriteString(w, "workspace "+ws.ID+" says "+r.URL.Path) //nolint:errcheck // the browser reads it
	})))

	// EVERY NAME DIALS THE ONE LISTENER, as a resolver pointing the preview domain at the
	// edge does; the name a request is for is its SNI and its Host.
	client := &http.Client{Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer

				return d.DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	b := &browser{t: t, origin: origin, client: client}

	status, session := b.signIn()
	if status != http.StatusSeeOther || session == nil {
		t.Fatalf("the owner's sign-in: %d, session %v", status, session)
	}

	previewOrigin := "https://p3000-" + ws.ID + "." + previewsDomain + ":" + port

	// THE HAND-OFF: the preview sends the browser to be authorised, the control plane
	// hands its session off by a code, and the preview redeems it for this browser alone.
	first := fetch(t, client, previewOrigin+"/hello")
	var handoff *http.Cookie

	for _, c := range first.cookies {
		if strings.HasPrefix(c.Name, "__Host-billet-preview-handoff-") {
			handoff = c
		}
	}

	to := first.Header.Get("Location")
	if first.StatusCode != http.StatusSeeOther || !strings.HasPrefix(to, origin+"/previews/authorize?") ||
		handoff == nil {
		t.Fatalf("a preview with no session answered %d to %q", first.StatusCode, to)
	}

	authorized := fetch(t, client, to, session)

	back := authorized.Header.Get("Location")
	if authorized.StatusCode != http.StatusSeeOther || !strings.HasPrefix(back, previewOrigin+"/__billet/") {
		t.Fatalf("authorize answered %d to %q", authorized.StatusCode, back)
	}

	redeemed := fetch(t, client, back, handoff)
	preview := cookieNamed(redeemed, "__Host-billet-preview")

	if redeemed.StatusCode != http.StatusSeeOther || redeemed.Header.Get("Location") != "/hello" || preview == nil {
		t.Fatalf("the hand-off answered %d to %q", redeemed.StatusCode, redeemed.Header.Get("Location"))
	}

	page := fetch(t, client, previewOrigin+"/hello", preview)
	if page.StatusCode != http.StatusOK || string(page.Body) != "workspace "+ws.ID+" says /hello" {
		t.Fatalf("the preview answered %d %q, want the guest's page", page.StatusCode, page.Body)
	}

	// A BREACH OF THE PREVIEW CONTRACT IS SERVED, STRIPPED, AND COUNTED ON THE CONTROL
	// PLANE'S OWN ENDPOINT (ADR-045): a front end's cookie, as Cloudflare Access sets one.
	const stripped = `billet_edge_preview_stripped_total{reason="cloudflare_access"}`
	if before := scrapeMetric(t, s.assembled.metrics.Addr().String(), stripped); before != "0" {
		t.Fatalf("before any breach the endpoint said %s %s, want 0", stripped, before)
	}
	breached := fetch(t, client, previewOrigin+"/hello", preview, &http.Cookie{Name: "CF_Authorization",
		Value: "front-door"})
	if breached.StatusCode != http.StatusOK {
		t.Fatalf("a request carrying a front end's cookie answered %d, want it served", breached.StatusCode)
	}
	if after := scrapeMetric(t, s.assembled.metrics.Addr().String(), stripped); after != "1" {
		t.Errorf("after one breach the endpoint said %s %s, want 1", stripped, after)
	}

	// A PORT THE WORKSPACE DOES NOT LIST PREVIEWS NOTHING, however the guest serves it.
	host.ServeGuest(ws.ID, 3001, serveHTTP(http.NotFoundHandler()))

	unlisted := url.Values{"host": {"p3001-" + ws.ID + "." + previewsDomain},
		"proof": {strings.Repeat("0", 64)}}
	if got := fetch(t, client, origin+"/previews/authorize?"+unlisted.Encode(), session); got.StatusCode != http.StatusNotFound {
		t.Errorf("a port the workspace does not list was authorised: %d", got.StatusCode)
	}

	// A STREAM ENDS WITH ITS COMPUTE: suspended, the workspace's preview stream ends, and the
	// next request is told it is not running.
	stream := openStream(t, client, previewOrigin+"/events?stream=1", preview)
	ended := stream.aliveThenWatch(t, pokes["1"])

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("a preview's stream outlived its workspace's compute")
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateSuspended)

	if got := fetch(t, client, previewOrigin+"/hello", preview); got.StatusCode != http.StatusConflict {
		t.Errorf("a suspended workspace's preview answered %d, want 409", got.StatusCode)
	}

	// A STREAM ENDS WITH ITS AUTHORISATION: resumed, the preview streams again, and a revocation
	// of every session from the controller's host ends it.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("resume: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	stream = openStream(t, client, previewOrigin+"/events?stream=2", preview)
	ended = stream.aliveThenWatch(t, pokes["2"])

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	if err := fleetops.Sessions(t.Context(), env, []string{"revoke", "--config", operatorConfig(t, s.dir),
		"--all"}); err != nil {
		t.Fatalf("billet sessions revoke --all: %v", err)
	}

	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("a preview's stream outlived its owner's session")
	}

	if got := fetch(t, client, previewOrigin+"/hello", preview); got.StatusCode != http.StatusSeeOther {
		t.Errorf("a revoked session's preview answered %d, want to be authorised again", got.StatusCode)
	}
}

// previewStream is a streaming preview request's answer, read a line at a time.
type previewStream struct {
	lines *bufio.Reader
}

// openStream opens a streaming preview request, its headers waited for within a bound and
// its body closed when the test ends, and reads the guest's first line from it.
func openStream(t *testing.T, client *http.Client, target string, preview *http.Cookie) *previewStream {
	t.Helper()

	// THE WHOLE OPEN WITHIN A BOUND, the connection and its handshake included, and the
	// body for as long as it streams: the timer is disarmed once the headers came.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	opening := time.AfterFunc(30*time.Second, cancel)
	defer opening.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	req.AddCookie(preview)

	resp, err := (&http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect}).Do(req)
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if !opening.Stop() {
		t.Fatal("the stream took more than its bound to open")
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the stream answered %d", resp.StatusCode)
	}

	return &previewStream{lines: bufio.NewReader(resp.Body)}
}

// aliveThenWatch proves the stream open by reading the guest's line, pokes the guest and
// reads its next line on the same stream, and answers a channel closed when the stream
// then ends: what ends it is what the test does next.
func (p *previewStream) aliveThenWatch(t *testing.T, poke chan<- struct{}) <-chan struct{} {
	t.Helper()

	read := func(what string) {
		got := make(chan error, 1)

		go func() {
			line, err := p.lines.ReadString('\n')
			if err == nil && line != "pong\n" {
				err = errors.New("the guest wrote " + line)
			}

			got <- err
		}()

		select {
		case err := <-got:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: nothing came", what)
		}
	}

	read("the stream's first line")

	select {
	case poke <- struct{}{}:
	case <-time.After(30 * time.Second):
		t.Fatal("the guest was not there to poke")
	}

	read("the stream's line just before the test acts")

	ended := make(chan struct{})

	go func() {
		defer close(ended)

		_, _ = io.Copy(io.Discard, p.lines) //nolint:errcheck // the stream ends one way or another, and its end is what is waited on
	}()

	return ended
}

// fetch is one request a browser makes, carrying cookies, read whole.
func fetch(t *testing.T, client *http.Client, target string, cookies ...*http.Cookie) reply {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range cookies {
		req.AddCookie(c)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read GET %s: %v", target, err)
	}

	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: body, cookies: resp.Cookies()}
}

// serveHTTP serves h on each connection the guest is dialled on.
func serveHTTP(h http.Handler) simulated.Serve {
	return func(conn net.Conn) {
		l := &oneShotListener{conn: conn, done: make(chan struct{})}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second,
			ConnState: func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed || state == http.StateHijacked {
					l.end()
				}
			}}

		_ = srv.Serve(l) //nolint:errcheck // it ends with its one connection
	}
}

// oneShotListener accepts one connection, and then nothing until it is ended.
type oneShotListener struct {
	mu   sync.Mutex
	conn net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneShotListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()

	if c != nil {
		return c, nil
	}

	<-l.done

	return nil, net.ErrClosed
}

func (l *oneShotListener) end() { l.once.Do(func() { close(l.done) }) }

func (l *oneShotListener) Close() error {
	l.end()

	return nil
}

func (l *oneShotListener) Addr() net.Addr { return &net.TCPAddr{} }

// wildcardCertificate writes a self-signed certificate for name and its key, owner-only,
// adds it to pool, and answers their paths.
func wildcardCertificate(t *testing.T, pool *x509.CertPool, name string) (string, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "previews.crt"), filepath.Join(dir, "previews.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	pool.AppendCertsFromPEM(certPEM)

	return certPath, keyPath
}

// scrapeMetric is the value the metrics endpoint at addr reports for the sample named
// series, its labels included, or "absent".
func scrapeMetric(t *testing.T, addr, series string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/metrics", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("scrape %s: %v", addr, err)
	}
	defer func() { _ = resp.Body.Close() }()

	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if value, ok := strings.CutPrefix(lines.Text(), series+" "); ok {
			return value
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatalf("read the scrape of %s: %v", addr, err)
	}

	return "absent"
}
