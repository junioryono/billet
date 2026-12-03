package e2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/websocket"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// signedIn is a person signed in at the edge: their session and its CSRF cookie.
type signedIn struct {
	session, csrf *http.Cookie
}

// signInAs signs login (GitHub user id) in at the edge through the sign-in App's stand-in.
func signInAs(t *testing.T, gh *signInGitHub, b *browser, login string, id int64) signedIn {
	t.Helper()

	gh.mu.Lock()
	gh.login, gh.id = login, id
	gh.mu.Unlock()

	start := b.get("/auth/github/start")
	if start.StatusCode != http.StatusFound {
		t.Fatalf("%s's sign-in start: %d", login, start.StatusCode)
	}

	callback := authorise(t, start.Header.Get("Location"))
	cb := b.get(callback.Path+"?"+callback.RawQuery, cookieNamed(start, "__Host-billet-signin"))

	p := signedIn{session: cookieNamed(cb, "__Host-billet-session"), csrf: cookieNamed(cb, "__Host-billet-csrf")}
	if cb.StatusCode != http.StatusSeeOther || p.session == nil || p.csrf == nil {
		t.Fatalf("%s's sign-in: %d", login, cb.StatusCode)
	}

	return p
}

// api is one call to the edge's API as p, a mutation carrying the session's CSRF token from
// the public origin, as the app sends one.
func (b *browser) api(p signedIn, method, path, body string) reply {
	b.t.Helper()

	var r io.Reader = http.NoBody
	if body != "" {
		r = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(b.t.Context(), method, b.origin+path, r)
	if err != nil {
		b.t.Fatal(err)
	}

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	if method != http.MethodGet {
		req.Header.Set("Origin", b.origin)
		req.Header.Set("X-Billet-Csrf", p.csrf.Value)
	}

	req.AddCookie(p.session)
	req.AddCookie(p.csrf)

	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	read, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatalf("read %s %s: %v", method, path, err)
	}

	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: read, cookies: resp.Cookies()}
}

// openPreview hands p's session off to the preview at previewOrigin and answers its preview
// session's cookie.
func openPreview(t *testing.T, client *http.Client, origin, previewOrigin string, p signedIn) *http.Cookie {
	t.Helper()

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

	authorized := fetch(t, client, to, p.session)

	back := authorized.Header.Get("Location")
	if authorized.StatusCode != http.StatusSeeOther || !strings.HasPrefix(back, previewOrigin+"/__billet/") {
		t.Fatalf("authorize answered %d to %q", authorized.StatusCode, back)
	}

	redeemed := fetch(t, client, back, handoff)

	preview := cookieNamed(redeemed, "__Host-billet-preview")
	if redeemed.StatusCode != http.StatusSeeOther || preview == nil {
		t.Fatalf("the hand-off answered %d", redeemed.StatusCode)
	}

	return preview
}

// A WORKSPACE SHARED WITH TEAMMATES (#1322), END TO END: its owner shares it with a viewer
// and a collaborator through the edge's API; the viewer opens its preview and reads it, as a
// viewer, and is refused a terminal and every other workspace of the owner's; the
// collaborator attaches; and the owner's revocation ends the viewer's open preview and the
// collaborator's terminal at once, each next request answered as about a workspace that
// does not exist.
func TestASharedWorkspaceIsSeenAndAttachedByRoleUntilRevoked(t *testing.T) {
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
	t.Cleanup(func() { _ = ln.Close() })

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

	create := func(name string) workspace.Workspace {
		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
			Repository: "acme/test", Name: name, GoldenID: golden.ID, By: "octocat"})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		return awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
	}

	ws, other := create("shared"), create("not-shared")

	host.ServeGuest(ws.ID, int(workspacePorts[0]), serveHTTP(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/events" {
			w.WriteHeader(http.StatusOK)

			if _, err := io.WriteString(w, "pong\n"); err != nil {
				return
			}

			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}

			<-r.Context().Done()

			return
		}

		_, _ = io.WriteString(w, "workspace "+ws.ID+" says "+r.URL.Path) //nolint:errcheck // the browser reads it
	})))

	// THE GUEST'S TERMINAL says it is ready, then echoes what it is sent until the edge
	// closes it.
	host.ServeGuest(ws.ID, guestattach.Port, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()

		if relay.WriteFrame(conn, relay.KindData, []byte("ready\n")) != nil {
			return
		}

		for {
			f, err := relay.ReadFrame(conn)
			if err != nil {
				return
			}

			if f.Kind == relay.KindData && relay.WriteFrame(conn, relay.KindData, f.Payload) != nil {
				return
			}
		}
	})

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

	// EVERYONE SIGNS IN ONCE, so the control plane knows them.
	octocat := signInAs(t, gh, b, "octocat", 1001)
	hubot := signInAs(t, gh, b, "hubot", 1002)
	monalisa := signInAs(t, gh, b, "monalisa", 1003)

	shares := "/api/v1/workspaces/" + ws.ID + "/shares"

	// NOT YET SHARED: the workspace is no viewer's.
	if got := b.api(hubot, http.MethodGet, "/api/v1/workspaces/"+ws.ID, ""); got.StatusCode != http.StatusNotFound {
		t.Fatalf("a workspace not yet shared answered %d", got.StatusCode)
	}

	for _, share := range []string{`{"login":"hubot","role":"viewer"}`,
		`{"login":"monalisa","role":"collaborator","acknowledge_owner_access":true}`} {
		got := b.api(octocat, http.MethodPut, shares, share)

		var made apiwire.ShareResponse
		if err := json.Unmarshal(got.Body, &made); err != nil || got.StatusCode != http.StatusOK ||
			!strings.Contains(made.Notice, "drives your agent on your sign-in") {
			t.Fatalf("the share %s: %d %s", share, got.StatusCode, got.Body)
		}
	}

	// THE VIEWER SEES IT, AS A VIEWER, AND NOTHING ELSE OF THE OWNER'S.
	got := b.api(hubot, http.MethodGet, "/api/v1/workspaces/"+ws.ID, "")

	var seen apiwire.WorkspaceResponse
	if err := json.Unmarshal(got.Body, &seen); err != nil || got.StatusCode != http.StatusOK ||
		seen.Role != "viewer" || len(seen.Shares) != 0 {
		t.Fatalf("the viewer's read: %d %s", got.StatusCode, got.Body)
	}

	// AND LISTS IT AMONG WHAT IS SHARED WITH THEM, over the real proof cache: each row held
	// to the very proof its pass kept.
	for _, p := range []signedIn{hubot, monalisa} {
		listed := b.api(p, http.MethodGet, "/api/v1/workspaces?shared=true", "")

		var list apiwire.WorkspaceList
		if err := json.Unmarshal(listed.Body, &list); err != nil || listed.StatusCode != http.StatusOK ||
			len(list.Workspaces) != 1 || list.Workspaces[0].ID != ws.ID {
			t.Fatalf("a grantee's shared list: %d %s", listed.StatusCode, listed.Body)
		}
	}

	for _, p := range []signedIn{hubot, monalisa} {
		if got := b.api(p, http.MethodGet, "/api/v1/workspaces/"+other.ID, ""); got.StatusCode != http.StatusNotFound {
			t.Errorf("the owner's other workspace answered a grantee %d", got.StatusCode)
		}
	}

	previewOrigin := "https://p3000-" + ws.ID + "." + previewsDomain + ":" + port

	viewerPreview := openPreview(t, client, origin, previewOrigin, hubot)
	if page := fetch(t, client, previewOrigin+"/hello", viewerPreview); page.StatusCode != http.StatusOK ||
		string(page.Body) != "workspace "+ws.ID+" says /hello" {
		t.Fatalf("the viewer's preview answered %d %q", page.StatusCode, page.Body)
	}

	// THE VIEWER IS REFUSED A TERMINAL, before any upgrade, and told why.
	attachURL := "wss://" + addr + "/api/v1/workspaces/" + ws.ID + "/attach"
	dialer := &http.Client{Transport: client.Transport}

	_, refused, err := websocket.Dial(t.Context(), attachURL, "billet.attach.v1",
		http.Header{"Cookie": {hubot.session.String()}}, dialer)
	if err == nil || refused == nil || refused.StatusCode != http.StatusForbidden {
		t.Fatalf("the viewer's attach: %v, %+v", err, refused)
	}
	_ = refused.Body.Close()

	// THE COLLABORATOR ATTACHES.
	terminal, upgraded, err := websocket.Dial(t.Context(), attachURL, "billet.attach.v1",
		http.Header{"Cookie": {monalisa.session.String()}}, dialer)
	if upgraded != nil && upgraded.Body != nil {
		_ = upgraded.Body.Close()
	}

	if err != nil {
		t.Fatalf("the collaborator's attach: %v", err)
	}
	defer func() { _ = terminal.Close() }()

	// THE TERMINAL'S FRAMES, read beside the test, and the code it closed with.
	frames := make(chan string, 8)
	terminalEnded := make(chan int, 1)

	readerDone := make(chan struct{})
	t.Cleanup(func() {
		_ = terminal.Close()
		<-readerDone
	})

	go func() {
		defer close(readerDone)

		for {
			f, err := relay.ReadFrame(terminal)
			if err != nil {
				terminalEnded <- websocket.CloseCode(err)

				return
			}

			select {
			case frames <- string(f.Payload):
			case <-t.Context().Done():
				return
			}
		}
	}()

	frame := func(what string) string {
		t.Helper()

		select {
		case got := <-frames:
			return got
		case code := <-terminalEnded:
			t.Fatalf("%s: the terminal closed with %d", what, code)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: nothing came", what)
		}

		return ""
	}

	if got := frame("the collaborator's terminal"); got != "ready\n" {
		t.Fatalf("the collaborator's terminal read %q", got)
	}

	stream := openStream(t, client, previewOrigin+"/events", viewerPreview)

	firstLine := make(chan string, 1)
	go func() {
		line, _ := stream.lines.ReadString('\n') //nolint:errcheck // an empty line fails the comparison below
		firstLine <- line
	}()

	select {
	case line := <-firstLine:
		if line != "pong\n" {
			t.Fatalf("the viewer's preview stream read %q", line)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the viewer's preview stream said nothing")
	}

	streamEnded := make(chan struct{})
	go func() {
		defer close(streamEnded)

		_, _ = io.Copy(io.Discard, stream.lines) //nolint:errcheck // its end is what is waited on
	}()

	// THE OWNER REVOKES THE VIEWER: their open preview, still open as the revocation is
	// asked, ends within seconds, and the collaborator's terminal, which another share
	// opened, goes on.
	select {
	case <-streamEnded:
		t.Fatal("the viewer's preview stream ended before its share was revoked")
	default:
	}

	if got := b.api(octocat, http.MethodDelete, shares+"?login=hubot", ""); got.StatusCode != http.StatusOK {
		t.Fatalf("revoking hubot: %d %s", got.StatusCode, got.Body)
	}

	select {
	case <-streamEnded:
	case <-time.After(30 * time.Second):
		t.Fatal("the viewer's preview stream outlived the revocation of their share")
	}

	// THE PASS THAT ENDED THE VIEWER'S STREAM JUDGED THE COLLABORATOR'S TERMINAL TOO, which
	// still answers.
	if err := relay.WriteFrame(terminal, relay.KindData, []byte("still here")); err != nil {
		t.Fatalf("write to the collaborator's terminal: %v", err)
	}

	if got := frame("the collaborator's terminal after the viewer's revocation"); got != "still here" {
		t.Fatalf("the collaborator's terminal echoed %q", got)
	}

	// THEN THE COLLABORATOR: their terminal closes as its authorisation ended.
	if got := b.api(octocat, http.MethodDelete, shares+"?login=monalisa", ""); got.StatusCode != http.StatusOK {
		t.Fatalf("revoking monalisa: %d %s", got.StatusCode, got.Body)
	}

	select {
	case code := <-terminalEnded:
		if code != websocket.CloseAuthorisationEnded {
			t.Errorf("the collaborator's terminal closed with %d, want %d", code, websocket.CloseAuthorisationEnded)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the collaborator's terminal outlived the revocation of their share")
	}

	if page := fetch(t, client, previewOrigin+"/hello", viewerPreview); page.StatusCode != http.StatusNotFound {
		t.Errorf("a revoked viewer's preview answered %d, want 404", page.StatusCode)
	}

	if got := b.api(hubot, http.MethodGet, "/api/v1/workspaces/"+ws.ID, ""); got.StatusCode != http.StatusNotFound {
		t.Errorf("a revoked viewer's read answered %d, want 404", got.StatusCode)
	}
}
