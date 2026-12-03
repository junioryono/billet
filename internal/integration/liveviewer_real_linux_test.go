//go:build linux

package integration

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// THE LIVE VIEW ON A PHONE, END TO END (#1026's done-when): a real Chrome under billet's
// own engine (guestbrowser.NewEngine and ServeOn, the guest's code, on loopback in place
// of vsock) behind billet's own edge (edge.New, its CDP, view and viewer page routes, over
// TLS), an application's page on another origin framing the viewer with billet's SDK,
// and a person on an emulated phone (Playwright's Chromium with a phone's viewport, touch
// and user agent) who taps the remote sign-in form's fields, types an email with the
// keyboard, pastes a password from the clipboard, corrects a typo with Backspace and
// submits with Enter, all through the viewer's mirrored field. The site records what it
// was sent. A page list carrying markup (put in the engine's stream by the test, since the
// engine's own list holds no title, #1331) shows as text and runs nothing; a page on an
// origin the application does not name is refused the frame and given no token. Then the
// token is revoked and the view says so (4401), and a second token's view ends with its
// session (4409); each end is visible in the frame. The edge answers 404 to the token
// offered to another session's view (the source's own refusal; the ledger's is
// internal/app's, tested there).
//
// It runs as root in a disposable container holding Google Chrome, Xvfb and a
// billet-browser account, as the engine's own real tests do (`BILLET_TEST_CHROME`, the
// Chrome binary), with `BILLET_TEST_PLAYWRIGHT` a directory whose node_modules holds
// playwright-core, beside which testdata/liveviewer.mjs is run as an account of no
// privilege. It writes the fork's proofs (/run/billet/unique and Chrome's hardened path)
// as the hold and `billet guest browser harden` do, which only a disposable container may.
func TestRealLiveViewOnAPhone(t *testing.T) {
	chrome, modules := os.Getenv("BILLET_TEST_CHROME"), os.Getenv("BILLET_TEST_PLAYWRIGHT")
	if chrome == "" || modules == "" {
		t.Skip("set BILLET_TEST_CHROME and BILLET_TEST_PLAYWRIGHT, in a disposable container, to run this")
	}

	switch {
	case os.Geteuid() != 0:
		t.Fatal("the live view's real test runs as root, which starts Chrome as the browser account")
	case !fileExists("/.dockerenv"):
		t.Fatal("the live view's real test writes the machine's Chrome policy and the fork's proofs, so it runs " +
			"in a disposable container")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)

	// THE FORK'S PROOFS, as a guest's hold and harden leave them.
	if err := os.MkdirAll(filepath.Dir(guestbrowser.UniqueMarker), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(guestbrowser.UniqueMarker, []byte("test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := guestbrowser.Harden(chrome); err != nil {
		t.Fatalf("harden Chrome's path: %v", err)
	}

	engine, ports := startEngine(ctx, t, chrome)

	// THE SESSION'S CHROME, started as a phone the person signs in on.
	conn := dialPort(ctx, t, ports, guestbrowser.ControlPort)

	started, err := guestbrowser.StartLearning(ctx, conn, guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 412, Height: 915}, Window: guestbrowser.Size{Width: 600, Height: 1000},
		Viewport: &guestbrowser.Size{Width: 412, Height: 800}, Scale: 2.625, TouchPoints: 5,
		Device: guestbrowser.DeviceCompact, Mode: guestbrowser.ModeHeadful, Rendering: guestbrowser.RenderingSoftware,
	}, nil, 0)
	_ = conn.Close()

	if err != nil {
		t.Fatalf("start the session's Chrome: %v\n%s", err, engine.logged())
	}

	t.Logf("the session's browser is %s", started.Product)

	site := startSignInSite(t)

	key := newToken(t, webauth.ApplicationKeyPrefix)
	first, second := newToken(t, webauth.LiveViewTokenPrefix), newToken(t, webauth.LiveViewTokenPrefix)

	edgeLn, edgeOrigin := tlsListener(t)
	embedLn, embedOrigin := tlsListener(t)
	strangerLn, strangerOrigin := tlsListener(t)

	life, endLife := context.WithCancel(ctx)
	t.Cleanup(endLife)

	src := &phoneStreams{ports: ports, session: phoneSession, life: life, embed: embedOrigin,
		tokens: map[string]string{first.Hash(): "v1", second.Hash(): "v2"}}

	srv, err := edge.New(ctx, edge.Options{Origin: edgeOrigin, Secure: true, Lifetime: time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: noSessions{},
		GitHub: noGitHub{}, API: http.NotFoundHandler(), Schema: []byte(`{}`), Now: time.Now,
		Log: slog.New(slog.DiscardHandler), Applications: &edge.ApplicationOptions{Store: phoneKey{hash: key.Hash()}},
		Browsers: src, Views: src, ViewBandwidth: 4 << 20})
	if err != nil {
		t.Fatalf("edge.New: %v", err)
	}

	// THE EDGE'S WATCH, which ends a view whose token was revoked, as the controller runs it.
	watching, stopWatching := context.WithCancel(ctx)
	watched := make(chan struct{})

	go func() {
		defer close(watched)

		srv.Watch(watching)
	}()

	t.Cleanup(func() {
		stopWatching()
		<-watched
	})

	edgeServer := serveTLS(t, edgeLn, srv.Handler())
	embedServer := serveTLS(t, embedLn, embedPage(edgeOrigin))
	strangerServer := serveTLS(t, strangerLn, embedPage(edgeOrigin))

	t.Cleanup(func() {
		endLife()
		strangerServer.Close()
		embedServer.Close()
		edgeServer.Close()

		joined, stop := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer stop()

		srv.WaitAttaches(joined)
	})

	viewerURL := edgeOrigin + api.ViewerPath(phoneSession)

	// THE TOKEN OPENS NO OTHER SESSION'S VIEW.
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	other := "wss" + strings.TrimPrefix(edgeOrigin, "https") + "/api/v1/browser/sessions/" +
		strings.Repeat("f", 32) + "/view"

	s, resp, err := websocket.DialOffering(ctx, other, []string{api.LiveViewSubprotocol,
		api.LiveViewTokenProtocol + first.Reveal()}, api.LiveViewSubprotocol, nil, client)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	switch {
	case err == nil:
		_ = s.Close()

		t.Fatal("the token opened another session's view")
	case resp == nil || resp.StatusCode != http.StatusNotFound:
		t.Errorf("another session's view answered %v, want 404", resp)
	}

	driver := phoneDriver(t, modules)

	cmd := exec.CommandContext(ctx, "node", driver.script,
		"wss"+strings.TrimPrefix(edgeOrigin, "https")+"/api/v1/browser/sessions/"+phoneSession+"/cdp",
		site.url, embedOrigin+"/embed.html", viewerURL, chrome, strangerOrigin+"/embed.html", hostileTitle)
	cmd.Dir = filepath.Dir(driver.script)
	// THE KEY AND THE TOKENS IN AN ENVIRONMENT BUILT FROM NOTHING, never argv.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + driver.home, "TMPDIR=" + driver.home,
		"BILLET_APPLICATION_KEY=" + key.Reveal(), "BILLET_LIVE_VIEW_TOKEN=" + first.Reveal(),
		"BILLET_LIVE_VIEW_TOKEN_2=" + second.Reveal(),
		// THE TEST'S OWN CERTIFICATES, which only this driver is told to take.
		"NODE_TLS_REJECT_UNAUTHORIZED=0"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: driver.uid, Gid: driver.gid},
		Cloneflags: syscall.CLONE_NEWPID, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 10 * time.Second

	var stderr strings.Builder

	cmd.Stderr = &limitedWriter{w: &stderr, left: 64 << 10}

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	goOn, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start the driver: %v", err)
	}

	steps := bufio.NewScanner(out)
	seen := map[string]phoneStep{}

	for steps.Scan() {
		var s phoneStep
		if json.Unmarshal(steps.Bytes(), &s) != nil {
			continue
		}

		seen[s.Step] = s
		t.Logf("%s %s", s.Step, s.Detail)

		switch s.Step {
		case "signed-in":
			// THE TOKEN REVOKED, as its application's DELETE does: the edge's watch ends the
			// view within its look's two seconds.
			src.revoke("v1")
		case "second-open":
			// THE SESSION STOPS RUNNING, as its release does.
			endLife()
		}

		if s.Step == "second-open" || s.Step == "signed-in" {
			if _, err := io.WriteString(goOn, "go\n"); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("the driver: %v\n%s", err, redact(stderr.String(), key.Reveal(), first.Reveal(), second.Reveal()))
	}

	for _, want := range []string{"site", "stranger-refused", "framed", "connected", "held", "drawn", "unasked", "email",
		"password", "titled", "submitted", "signed-in", "revoked", "second-open", "session-ended"} {
		if _, ok := seen[want]; !ok {
			t.Errorf("the driver never said %q", want)
		}
	}

	// WHAT THE SITE WAS SENT is exactly what the person typed, corrected and pasted; a
	// mismatch says which field, never what it was sent.
	if email, password, _ := strings.Cut(site.posted(), "\x00"); email != "person@example.com" ||
		password != "correct horse battery staple" {
		t.Errorf("the site was sent another email or password (email right: %t, password right: %t)",
			email == "person@example.com", password == "correct horse battery staple")
	}

	if strings.Contains(engine.logged(), "correct horse") || strings.Contains(engine.logged(), "person@example") {
		t.Error("the engine's log holds what the person typed")
	}
}

// phoneSession is the one session the test's edge reaches.
const phoneSession = "0123456789abcdef0123456789abcdef"

// hostileTitle is a page title carrying markup, which the viewer must show as text.
const hostileTitle = `Sign in <img src=x onerror="window.__pwned=1">`

// titledStream is an engine's input stream with one page list of the test's own put in
// after the engine's first, at a frame's boundary: a page titled with markup, which the
// engine's own list cannot carry (#1331).
type titledStream struct {
	net.Conn

	buf []byte
}

func (s *titledStream) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		var head [5]byte
		if _, err := io.ReadFull(s.Conn, head[:]); err != nil {
			return 0, err
		}

		body := make([]byte, binary.BigEndian.Uint32(head[1:]))
		if _, err := io.ReadFull(s.Conn, body); err != nil {
			return 0, err
		}

		s.buf = append(head[:], body...)

		// EVERY PAGE LIST CARRIES THE TITLED PAGE beside the engine's own, so whichever
		// list the viewer holds last holds it; the engine's pages keep their places.
		if head[0] == 't' {
			var list struct {
				Pages []map[string]any `json:"pages"`
			}

			if err := json.Unmarshal(body, &list); err != nil {
				return 0, err
			}

			list.Pages = append(list.Pages, map[string]any{"id": "hostile", "url": "https://site.example/",
				"title": hostileTitle, "watched": false})

			pages, err := json.Marshal(list)
			if err != nil {
				return 0, err
			}

			framed := make([]byte, 5, 5+len(pages))
			framed[0] = 't'
			binary.BigEndian.PutUint32(framed[1:], uint32(len(pages)))
			framed = append(framed, pages...)
			s.buf = framed
		}
	}

	n := copy(p, s.buf)
	s.buf = s.buf[n:]

	return n, nil
}

// phoneStep is one line the driver prints.
type phoneStep struct {
	Step   string `json:"step"`
	Detail string `json:"detail"`
}

func fileExists(p string) bool {
	_, err := os.Stat(p)

	return err == nil
}

func newToken(t *testing.T, prefix string) webauth.Secret {
	t.Helper()

	s, err := webauth.NewToken(prefix)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

// realEngine is the engine under test and its log.
type realEngine struct {
	mu  sync.Mutex
	log strings.Builder
}

func (r *realEngine) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.log.Write(p)
}

func (r *realEngine) logged() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.log.String()
}

// startEngine serves a real engine on four loopback listeners, answering each port's
// address, until ctx ends.
func startEngine(ctx context.Context, t *testing.T, chrome string) (*realEngine, map[int]string) {
	t.Helper()

	r := &realEngine{}

	state := t.TempDir()
	for _, dir := range []string{state, filepath.Dir(state)} {
		if err := os.Chmod(dir, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	account := os.Getenv("BILLET_TEST_CHROME_USER")
	if account == "" {
		account = "billet-browser"
	}

	e := guestbrowser.NewEngine(guestbrowser.Config{Chrome: chrome, Xvfb: "/usr/bin/Xvfb", User: account,
		State: filepath.Join(state, "browser"), Log: slog.New(slog.NewTextHandler(r, nil))})

	ports := map[int]string{}

	var ls guestbrowser.Listeners

	var lc net.ListenConfig

	for port, into := range map[int]*net.Listener{guestbrowser.ControlPort: &ls.Control,
		guestbrowser.CDPPort: &ls.CDP, guestbrowser.ViewPort: &ls.View, guestbrowser.InputPort: &ls.Input} {
		l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		*into, ports[port] = l, l.Addr().String()
	}

	served, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)

	go func() { done <- guestbrowser.ServeOn(served, e, ls) }()

	t.Cleanup(func() {
		stop()

		if err := <-done; err != nil {
			t.Errorf("the engine ended: %v", err)
		}

		e.Shutdown(context.WithoutCancel(t.Context()))
	})

	return r, ports
}

func dialPort(ctx context.Context, t *testing.T, ports map[int]string, port int) net.Conn {
	t.Helper()

	var d net.Dialer

	c, err := d.DialContext(ctx, "tcp", ports[port])
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// signInSite is a sign-in form whose title carries markup, and what it was posted.
type signInSite struct {
	url  string
	mu   sync.Mutex
	sent string
}

func (s *signInSite) posted() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sent
}

func startSignInSite(t *testing.T) *signInSite {
	t.Helper()

	s := &signInSite{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /signin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		writePage(w, `<!doctype html><html><head><meta name="viewport" content="width=device-width">`+
			`<title>Sign in &lt;img src=x onerror=parent.__pwned=1&gt;</title></head><body>`+
			`<form method="post" action="/signin">`+
			`<input id="email" name="email" type="email" autocomplete="username" style="font-size:20px;margin:40px 10px;width:300px">`+
			`<input id="password" name="password" type="password" autocomplete="current-password" style="font-size:20px;margin:40px 10px;width:300px">`+
			`<button>Sign in</button></form></body></html>`)
	})
	mux.HandleFunc("POST /signin", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)

			return
		}

		s.mu.Lock()
		s.sent = r.PostForm.Get("email") + "\x00" + r.PostForm.Get("password")
		s.mu.Unlock()

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		writePage(w, "<!doctype html><title>Signed in</title><h1 id=done>Signed in as "+
			html.EscapeString(r.PostForm.Get("email"))+"</h1>")
	})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	s.url = ts.URL + "/signin"

	return s
}

// writePage writes a page's body; a write that fails is a browser that has gone, which
// the driver's own step then says.
func writePage(w io.Writer, body string) {
	if _, err := io.WriteString(w, body); err != nil {
		return
	}
}

// tlsListener is a loopback listener and the https origin it is reached on.
func tlsListener(t *testing.T) (net.Listener, string) {
	t.Helper()

	var lc net.ListenConfig

	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return l, "https://" + l.Addr().String()
}

func serveTLS(t *testing.T, l net.Listener, h http.Handler) *httptest.Server {
	t.Helper()

	s := httptest.NewUnstartedServer(h)
	// A BROWSER'S FIRST LOOK AT A CERTIFICATE IT DOES NOT TRUST is a refused handshake,
	// which is no failure of the test's.
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	_ = s.Listener.Close()
	s.Listener = l
	s.StartTLS()

	return s
}

// embedPage is an application's page that frames the viewer with billet's SDK, loaded
// from the edge; the driver mounts it with the token, as the application's own backend
// would render it.
func embedPage(edgeOrigin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embed.html" {
			http.NotFound(w, r)

			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1">`+
			`<title>An application</title><script src="%s/browser/live-view/sdk.js"></script></head>`+
			`<body style="margin:0"><div id="view" style="width:100vw;height:100vh"></div></body></html>`,
			html.EscapeString(edgeOrigin))
	})
}

// phoneStreams is the edge's source: the one session's CDP and input ports on the
// engine's listeners, its tokens by their hashes, and its application's one embed
// origin.
type phoneStreams struct {
	ports   map[int]string
	session string
	life    context.Context
	embed   string
	tokens  map[string]string

	mu      sync.Mutex
	revoked []edge.EndedSession
}

func (p *phoneStreams) revoke(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.revoked = append(p.revoked, edge.EndedSession{ID: id, EndedAt: time.Now()})
}

func (p *phoneStreams) dial(ctx context.Context, id string, port int) (net.Conn, *api.Refusal) {
	if id != p.session || p.life.Err() != nil {
		return nil, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound, Message: "no such session"}
	}

	var d net.Dialer

	c, err := d.DialContext(ctx, "tcp", p.ports[port])
	if err != nil {
		return nil, &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
			Message: "the engine did not answer"}
	}

	return c, nil
}

func (p *phoneStreams) OpenCDP(ctx context.Context, _ *webauth.Grant, id string) (*edge.CDPStream, *api.Refusal) {
	c, refused := p.dial(ctx, id, guestbrowser.CDPPort)
	if refused != nil {
		return nil, refused
	}

	return &edge.CDPStream{Stream: c, Life: p.life, End: func() {}, Abort: func() { _ = c.Close() }}, nil
}

func (p *phoneStreams) ResolveView(_ context.Context, id, hash string) (edge.ViewRef, *api.Refusal) {
	viewID, ok := p.tokens[hash]
	if id != p.session || !ok {
		return edge.ViewRef{}, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
			Message: "no such live view"}
	}

	return edge.ViewRef{SessionID: p.session, ApplicationID: "a1", KeyID: "k1", ViewID: viewID, Input: true,
		OpensUntil: time.Now().Add(time.Hour)}, nil
}

func (p *phoneStreams) OpenView(ctx context.Context, ref edge.ViewRef) (*edge.ViewStream, *api.Refusal) {
	c, refused := p.dial(ctx, ref.SessionID, guestbrowser.InputPort)
	if refused != nil {
		return nil, refused
	}

	return &edge.ViewStream{Stream: &titledStream{Conn: c}, Life: p.life, End: func() {},
		Abort: func() { _ = c.Close() }}, nil
}

func (p *phoneStreams) Now() time.Time { return time.Now() }

func (p *phoneStreams) EmbedOrigins(_ context.Context, id string) ([]string, error) {
	if id != p.session {
		return []string{}, nil
	}

	return []string{p.embed}, nil
}

func (p *phoneStreams) ViewsRevokedSince(_ context.Context, since time.Time, after string, _ int,
) ([]edge.EndedSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var out []edge.EndedSession

	for _, r := range p.revoked {
		if r.EndedAt.After(since) || (r.EndedAt.Equal(since) && r.ID > after) {
			out = append(out, r)
		}
	}

	return out, nil
}

func (p *phoneStreams) ViewsStanding(_ context.Context, ids []string, _ time.Time) (map[string]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := map[string]bool{}
	for _, id := range ids {
		out[id] = !slices.ContainsFunc(p.revoked, func(r edge.EndedSession) bool { return r.ID == id })
	}

	return out, nil
}

// phoneKey is the application's one key, carrying browser:sessions.
type phoneKey struct{ hash string }

func (k phoneKey) ByHash(_ context.Context, hash string) (edge.ApplicationKey, error) {
	if hash != k.hash {
		return edge.ApplicationKey{}, edge.ErrNoApplicationKey
	}

	return edge.ApplicationKey{ID: "k1", ApplicationID: "a1", ApplicationName: "real", CreatedAt: time.Unix(1, 0),
		Scopes: []string{webauth.ScopeBrowserSessions}}, nil
}

func (k phoneKey) ByIDs(ctx context.Context, _ []string) ([]edge.ApplicationKey, error) {
	key, err := k.ByHash(ctx, k.hash)

	return []edge.ApplicationKey{key}, err
}

func (phoneKey) EndedSince(context.Context, time.Time, string, int) ([]edge.EndedSession, error) {
	return nil, nil
}

func (phoneKey) Touch(context.Context, string, time.Time) error { return nil }

// noSessions is a session store nobody signs in to: none ever ends.
type noSessions struct{ edge.SessionStore }

func (noSessions) EndedSince(context.Context, time.Time, string, int) ([]edge.EndedSession, error) {
	return nil, nil
}

func (noSessions) Standing(context.Context, time.Time, string, int) ([]string, error) {
	return nil, nil
}

type noGitHub struct{ edge.GitHub }

// phoneRun is where the driver runs, as an account of no privilege.
type phoneRun struct {
	script, home string
	uid, gid     uint32
}

// phoneDriver writes testdata/liveviewer.mjs beside a link to modules' node_modules, in a
// directory the driver's account reads, with a home of its own.
func phoneDriver(t *testing.T, modules string) phoneRun {
	t.Helper()

	script, err := os.ReadFile(filepath.Join("testdata", "liveviewer.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	abs, err := filepath.Abs(modules)
	if err != nil {
		t.Fatal(err)
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Fatal(err)
	}

	uid, _ := strconv.ParseUint(nobody.Uid, 10, 32) //nolint:errcheck // the account database's own number
	gid, _ := strconv.ParseUint(nobody.Gid, 10, 32) //nolint:errcheck // as above

	dir, err := os.MkdirTemp("", "billet-phone-") //nolint:usetesting // the driver's account must pass its parent
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	home := filepath.Join(dir, "home")

	for _, step := range []error{
		os.Chmod(dir, 0o755),
		os.Symlink(filepath.Join(abs, "node_modules"), filepath.Join(dir, "node_modules")),
		os.WriteFile(filepath.Join(dir, "liveviewer.mjs"), script, 0o644),
		os.Mkdir(home, 0o700),
		os.Chown(home, int(uid), int(gid)),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}

	return phoneRun{script: filepath.Join(dir, "liveviewer.mjs"), home: home, uid: uint32(uid), gid: uint32(gid)}
}

// limitedWriter keeps at most left bytes of what it is written.
type limitedWriter struct {
	w    io.Writer
	left int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	n := len(p)
	if l.left <= 0 {
		return n, nil
	}

	if len(p) > l.left {
		p = p[:l.left]
	}

	l.left -= len(p)

	if _, err := l.w.Write(p); err != nil {
		return 0, err
	}

	return n, nil
}

// redact is s with each secret replaced.
func redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}

	return s
}
