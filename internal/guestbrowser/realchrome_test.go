//go:build linux

package guestbrowser

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// THE REAL TESTS run the engine against a real Google Chrome and Xvfb, as root (Chrome
// runs as the browser account), and skip unless BILLET_TEST_CHROME names the Chrome
// binary. They are run in an Ubuntu 24.04 container with Chrome, Xvfb, fonts and sqlite3,
// with seccomp and AppArmor unconfined, the nearest a container comes to a guest:
//
//	BILLET_TEST_CHROME=/opt/google/chrome/chrome go test -run '^TestRealChrome' ./internal/guestbrowser
//
// BILLET_TEST_CHROME_PACK_OUT names a file the sign-in's pack is written to, and
// BILLET_TEST_CHROME_PACK_IN one TestRealChromeRestoresAPackFromAnotherHost restores,
// so a second container is the other host.

// The real tests' environment.
const (
	envChrome  = "BILLET_TEST_CHROME"
	envXvfb    = "BILLET_TEST_XVFB"
	envUser    = "BILLET_TEST_CHROME_USER"
	envPackOut = "BILLET_TEST_CHROME_PACK_OUT"
	envPackIn  = "BILLET_TEST_CHROME_PACK_IN"
	// siteAddr is the test site's fixed address, so a restored profile's origins are
	// the ones it was saved with.
	siteAddr = "127.0.0.1:18090"
)

// realEngine is an engine on the real Chrome, with the barrier's proof in place, and its
// log captured.
type realEngine struct {
	*Engine
	log      *bytes.Buffer
	logMu    *sync.Mutex
	observed chan observed
	// lastHeader is the Accept-Language header Chrome sent for the last verification.
	lastHeader string
}

func newRealEngine(t *testing.T) *realEngine {
	t.Helper()

	chrome := os.Getenv(envChrome)
	if chrome == "" {
		t.Skipf("%s is not set: the real Chrome tests run in a container with Chrome and Xvfb", envChrome)
	}

	if os.Geteuid() != 0 {
		t.Skip("the real Chrome tests run as root, which starts Chrome as the browser account")
	}

	// A DISPOSABLE MACHINE ONLY: every launch writes the machine's own Chrome policy,
	// which a test on a shared host would change for every Chrome there.
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatalf("%s is set outside a container: the real Chrome tests replace the machine's Chrome "+
			"policy, so they run in a disposable container", envChrome)
	}

	xvfb := os.Getenv(envXvfb)
	if xvfb == "" {
		xvfb = "/usr/bin/Xvfb"
	}

	account := os.Getenv(envUser)
	if account == "" {
		account = "billet-browser"
	}

	marker := filepath.Join(t.TempDir(), "unique")
	if err := os.WriteFile(marker, []byte("test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &realEngine{log: &bytes.Buffer{}, logMu: &sync.Mutex{}, observed: make(chan observed, 8)}

	// THE ACCOUNT MUST REACH ITS PROFILE, as it does under /run/billet in a guest: a test's
	// temporary directories are root's alone.
	state := t.TempDir()
	// ONLY WHAT THE TEST MADE: its directory and the one testing made above it.
	for _, dir := range []string{state, filepath.Dir(state)} {
		if err := os.Chmod(dir, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the engine's log:\n%s", r.logged())
		}
	})

	e := NewEngine(Config{
		Chrome: chrome, Xvfb: xvfb, User: account, State: filepath.Join(state, "browser"),
		Log: slog.New(slog.NewTextHandler(lockedWriter{r.log, r.logMu}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	e.marker = marker

	// THE CONTAINER'S CHROME IS ROOT'S ALONE, as a fork's is once its path is taken, which
	// is what the proof stands for here.
	e.hardened = filepath.Join(t.TempDir(), "hardened")
	if err := os.WriteFile(e.hardened, proofOf(chrome), 0o644); err != nil {
		t.Fatal(err)
	}
	e.observedBy = func(_ version, o observed, header string) {
		select {
		case r.observed <- o:
		default:
		}

		r.logMu.Lock()
		r.lastHeader = header
		r.logMu.Unlock()
	}

	r.Engine = e

	ending := context.WithoutCancel(t.Context())
	t.Cleanup(func() { e.Shutdown(ending) })

	return r
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(p)
}

func (r *realEngine) logged() string {
	r.logMu.Lock()
	defer r.logMu.Unlock()

	return r.log.String()
}

// chromeVersion is the build the binary reports.
func chromeVersion(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), os.Getenv(envChrome), "--version").Output()
	if err != nil {
		t.Fatal(err)
	}

	fields := strings.Fields(string(out))

	return fields[len(fields)-1]
}

// learned is an identity whose guest-decided values are what a first, refused launch
// read: as a context pins them from its first run (#1023). The refusal proves a launch
// that differs is stopped; the values the identity applies are the test's own.
func (r *realEngine) learned(t *testing.T, id Identity) Identity {
	t.Helper()

	build := chromeVersion(t)
	major, _, _ := strings.Cut(build, ".")

	fonts, err := FontDigest(FontDirs)
	if err != nil {
		t.Fatal(err)
	}

	id.Chrome = build
	name := "Chrome"
	if id.Mode == ModeHeadless {
		name = "HeadlessChrome"
	}

	id.UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) " +
		name + "/" + major + ".0.0.0 Safari/537.36"
	id.Fonts = fonts
	id.CPUs = 1024
	id.DeviceMemory = 0.25
	id.WebGLRenderer = "no renderer"

	for len(r.observed) > 0 {
		<-r.observed
	}

	_, err = r.Start(t.Context(), id, false, nil)
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityMismatch || e.Field != "cpus" {
		select {
		case o := <-r.observed:
			t.Logf("the page read %+v", o)
		default:
		}

		t.Fatalf("a launch with a CPU count the guest has not: %v, want a mismatch on cpus", err)
	}

	if got := r.Status(); got.State != StateIdle {
		t.Fatalf("Status = %+v after a refused launch", got)
	}

	o := <-r.observed
	id.CPUs, id.DeviceMemory, id.WebGLRenderer = o.CPUs, o.DeviceMemory, o.WebGLRenderer

	if !strings.Contains(id.WebGLRenderer, "SwiftShader") {
		t.Errorf("the renderer is %q, not SwiftShader", id.WebGLRenderer)
	}

	return id
}

// site is the test's own web site: it reports the Accept-Language it was sent, signs in
// with a cookie that persists and one that does not, and serves forms that offer to
// save a password and an address.
type site struct {
	mu             sync.Mutex
	acceptLanguage string
	addressPosts   int
	server         *http.Server
}

func startSite(t *testing.T) *site {
	t.Helper()

	s := &site{}
	mux := http.NewServeMux()

	mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.acceptLanguage = r.Header.Get("Accept-Language")
		s.mu.Unlock()

		writeBody(w, "<!doctype html><title>report</title>")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		persist, err1 := r.Cookie("persist")
		session, err2 := r.Cookie("session")

		if err1 == nil && err2 == nil && persist.Value == "ok" && session.Value == "ok" {
			writeBody(w, "<!doctype html><title>in</title><body>SIGNED-IN</body>")

			return
		}

		writeBody(w, "<!doctype html><title>out</title><body>SIGNED-OUT</body>")
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			http.SetCookie(w, &http.Cookie{Name: "persist", Value: "ok", Path: "/", MaxAge: 86400, HttpOnly: true})
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/", http.StatusSeeOther)

			return
		}

		writeBody(w, `<!doctype html><body><form method=post action=/login>
<input id=u name=username autocomplete=username>
<input id=p name=password type=password autocomplete=current-password>
<button type=submit>Sign in</button></form></body>`)
	})
	mux.HandleFunc("/address", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.ParseForm() == nil && r.PostForm.Get("name") == "Alice Example" &&
				r.PostForm.Get("address") == "1 Main Street" && r.PostForm.Get("freeform") == "free text value" {
				s.mu.Lock()
				s.addressPosts++
				s.mu.Unlock()
			}

			writeBody(w, "<!doctype html><body>saved</body>")

			return
		}

		writeBody(w, `<!doctype html><body><form method=post action=/address>
<input id=n name=name autocomplete=name><input id=a name=address autocomplete=street-address>
<input id=c name=city autocomplete=address-level2><input id=z name=zip autocomplete=postal-code>
<input id=e name=email autocomplete=email><input id=q name=freeform>
<button type=submit>Save</button></form></body>`)
	})
	mux.HandleFunc("/field", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `<!doctype html><body><input id=f type=email inputmode=email autocomplete=username autofocus></body>`)
	})
	mux.HandleFunc("/state", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, "<!doctype html><title>state</title>")
	})
	// A SITE'S ACCOUNT PAGE AS A KEEP-ALIVE'S PROBE MEETS IT (#1032): the account to a
	// signed-in profile, and a redirect to the sign-in form otherwise.
	mux.HandleFunc("/probe/account", func(w http.ResponseWriter, r *http.Request) {
		persist, err1 := r.Cookie("persist")
		session, err2 := r.Cookie("session")

		if err1 != nil || err2 != nil || persist.Value != "ok" || session.Value != "ok" {
			http.Redirect(w, r, "/login", http.StatusFound)

			return
		}

		writeBody(w, "<!doctype html><body><div id=account>Alice's account</div></body>")
	})
	mux.HandleFunc("/probe/both", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `<!doctype html><body><div id=account></div><form action="/login"></form></body>`)
	})
	mux.HandleFunc("/probe/neither", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, "<!doctype html><body>maintenance</body>")
	})
	mux.HandleFunc("/probe/late", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `<!doctype html><body><script>setTimeout(() => {
  const d = document.createElement('div'); d.id = 'account'; document.body.append(d); }, 1500)</script></body>`)
	})

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", siteAddr)
	if err != nil {
		t.Fatalf("the test site's address: %v", err)
	}

	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		if err := s.server.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the test site: %v", err)
		}
	}()

	t.Cleanup(func() { _ = s.server.Close() })

	return s
}

// writeBody writes a test page's body; a client that went away has its answer.
func writeBody(w io.Writer, body string) {
	_, _ = io.WriteString(w, body) //nolint:errcheck // a client that went away
}

// page opens url in the running browser and answers its session, once it has loaded.
func (r *realEngine) page(t *testing.T, url string) string {
	t.Helper()

	b := r.running(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": url}, &created); err != nil {
		t.Fatalf("open %s: %v", url, err)
	}

	session, err := b.sessionFor(ctx, created.TargetID)
	if err != nil {
		t.Fatalf("the page at %s was not attached: %v", url, err)
	}

	if err := awaitReady(ctx, b.cdp, session, url); err != nil {
		t.Fatalf("the page at %s did not load: %v", url, err)
	}

	return session
}

func (r *realEngine) running(t *testing.T) *browser {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cur == nil {
		t.Fatal("no browser is running")
	}

	return r.cur
}

func (r *realEngine) eval(t *testing.T, session, expr string, out any) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := evaluate(ctx, r.running(t).cdp, session, expr, out); err != nil {
		t.Fatalf("evaluate %q: %v", expr, err)
	}
}

func (r *realEngine) call(t *testing.T, session, method string, params any) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := r.running(t).cdp.Call(ctx, session, method, params, nil); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

// navigate loads url in session.
func (r *realEngine) navigate(t *testing.T, session, url string) {
	t.Helper()

	r.call(t, session, "Page.navigate", map[string]any{"url": url})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := awaitReady(ctx, r.running(t).cdp, session, url); err != nil {
		t.Fatalf("%s did not load: %v", url, err)
	}
}

// typeInto focuses the field sel and types text into it as a person's keyboard would.
func (r *realEngine) typeInto(t *testing.T, session, sel, text string) {
	t.Helper()

	var ok bool
	r.eval(t, session, fmt.Sprintf(`(() => { const e = document.querySelector(%q); if (!e) return false; e.focus(); return true; })()`, sel), &ok)

	if !ok {
		t.Fatalf("no %s on the page", sel)
	}

	r.call(t, session, "Input.insertText", map[string]any{"text": text})
}

// submit presses Enter in the focused field and waits for the page it leads to.
func (r *realEngine) submit(t *testing.T, session, next string) {
	t.Helper()

	for _, typ := range []string{"rawKeyDown", "char", "keyUp"} {
		p := map[string]any{"type": typ, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}
		if typ == "char" {
			p["text"] = "\r"
		}

		r.call(t, session, "Input.dispatchKeyEvent", p)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := awaitReady(ctx, r.running(t).cdp, session, next); err != nil {
		t.Fatalf("the form did not lead to %s: %v", next, err)
	}
}

// withLanguages is id speaking languages, the first its locale.
func withLanguages(id Identity, languages ...string) Identity {
	id.Locale = languages[0]
	id.Languages = languages

	return id
}

func desktopIdentity() Identity {
	id := validIdentity()
	id.Scale = 1.25
	id.Screen = Size{Width: 1536, Height: 864}

	return id
}

// A GUEST STARTS CHROME FROM AN IDENTITY, AND THE IDENTITY'S VALUES ARE WHAT A PAGE READS,
// checked with a page of the test's own and the header its server was sent.
func TestRealChromeAppliesTheIdentityAPageReads(t *testing.T) {
	cases := map[string]Identity{
		"headful desktop":  desktopIdentity(),
		"headless desktop": headless(desktopIdentity()),
		"headful compact":  compactIdentity(),
		// REGIONS WITHOUT THEIR LANGUAGE: whatever Chrome sends for them is what the
		// engine must expect.
		"regions alone": withLanguages(desktopIdentity(), "en-US", "fr-FR"),
		"two regions":   withLanguages(desktopIdentity(), "en-US", "en-GB"),
	}

	r := newRealEngine(t)
	s := startSite(t)

	for name, base := range cases {
		t.Run(name, func(t *testing.T) {
			id := r.learned(t, base)

			started, err := r.Start(t.Context(), id, false, nil)
			if err != nil {
				r.logMu.Lock()
				header := r.lastHeader
				r.logMu.Unlock()

				t.Fatalf("Start: %v (Chrome sent Accept-Language %q, the engine expected %q)", err, header,
					acceptLanguage(id.Languages))
			}

			if want := id.product(); started.Product != want {
				t.Errorf("the product is %q, want %q", started.Product, want)
			}

			session := r.page(t, "http://"+siteAddr+"/report")

			var o observed
			r.eval(t, session, observeScript, &o)

			v := version{Product: started.Product, UserAgent: id.UserAgent}
			if field := id.mismatch(v, o); field != "" {
				t.Errorf("the test's own page read %s differently: %+v", field, o)
			}

			s.mu.Lock()
			header := s.acceptLanguage
			s.mu.Unlock()

			if header != acceptLanguage(id.Languages) {
				t.Errorf("the site was sent Accept-Language %q, want %q", header, acceptLanguage(id.Languages))
			}

			if _, err := r.Stop(t.Context(), started.Launch, false); err != nil {
				t.Fatalf("Stop: %v", err)
			}

			if got := r.Status(); got.State != StateIdle {
				t.Errorf("Status = %+v after a stop", got)
			}

			if entries, err := os.ReadDir(r.cfg.State); err != nil || slices.ContainsFunc(entries,
				func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "launch-") }) {
				t.Errorf("a stop left its launch directory: %v, %v", entries, err)
			}
		})
	}
}

// wsDial opens a WebSocket on the proxy at addr.
func wsDial(t *testing.T, addr, path string) (net.Conn, *bufio.Reader) {
	t.Helper()

	conn := dial(t, addr)

	key := make([]byte, 16)
	_, _ = rand.Read(key)

	req := "GET " + path + " HTTP/1.1\r\nHost: edge.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)

	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade: %v, %v", resp, err)
	}

	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}

	return conn, br
}

// wsSend sends text as one masked frame, as a client must.
func wsSend(t *testing.T, conn net.Conn, text string) {
	t.Helper()

	payload := []byte(text)
	frame := []byte{0x81}

	switch n := len(payload); {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	default:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	}

	mask := make([]byte, 4)
	_, _ = rand.Read(mask)
	frame = append(frame, mask...)

	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}

	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// wsRead reads one text frame's payload.
func wsRead(t *testing.T, br *bufio.Reader) []byte {
	t.Helper()

	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatal(err)
	}

	n := uint64(hdr[1] & 0x7f)

	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatal(err)
		}

		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatal(err)
		}

		n = binary.BigEndian.Uint64(ext[:])
	}

	payload := make([]byte, n)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatal(err)
	}

	return payload
}

// serveReal serves r on loopback listeners and answers their addresses.
func serveReal(t *testing.T, r *realEngine) map[string]string {
	t.Helper()

	addrs := map[string]string{}

	var ls Listeners

	for name, into := range map[string]*net.Listener{"control": &ls.Control, "cdp": &ls.CDP, "view": &ls.View,
		"input": &ls.Input} {
		l := listen(t)
		*into = l
		addrs[name] = l.Addr().String()
	}

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	served := make(chan error, 1)

	go func() { served <- ServeOn(ctx, r.Engine, ls) }()

	t.Cleanup(func() {
		cancel()

		if err := <-served; err != nil {
			t.Errorf("ServeOn: %v", err)
		}
	})

	// SERVING BEFORE IT IS USED: the engine accepts only once it has removed what an
	// earlier one left, which would otherwise race the test's own launches.
	if _, err := Status(t.Context(), dial(t, addrs["control"])); err != nil {
		t.Fatalf("the engine did not answer before it was used: %v", err)
	}

	return addrs
}

// A GUEST SERVES CDP, A SCREENCAST AND INPUT, AND STOPS: the node's half starts it over
// the control port, a CDP client drives it through the proxy, a viewer is sent frames
// and the focused field, what the input port types reaches the page and not the log,
// and the node's half stops it.
func TestRealChromeServesCDPAndALiveView(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)
	_ = startSite(t)

	id := r.learned(t, desktopIdentity())

	to := func(name string) net.Conn { return dial(t, addrs[name]) }

	started, err := Start(t.Context(), to("control"), id, nil, 0)
	if err != nil {
		t.Fatalf("the node's Start: %v", err)
	}

	if report, err := Status(t.Context(), to("control")); err != nil ||
		report != (Report{State: StateRunning, Launch: started.Launch}) {
		t.Fatalf("Status = %+v, %v", report, err)
	}

	conn, br := wsDial(t, addrs["cdp"], "/devtools/browser")
	wsSend(t, conn, `{"id":1,"method":"Browser.getVersion"}`)

	var reply struct {
		ID     int `json:"id"`
		Result struct {
			Product string `json:"product"`
		} `json:"result"`
	}

	if err := json.Unmarshal(wsRead(t, br), &reply); err != nil || reply.ID != 1 ||
		reply.Result.Product != "Chrome/"+id.Chrome {
		t.Errorf("CDP through the proxy answered %+v, %v", reply, err)
	}

	session := r.page(t, "http://"+siteAddr+"/field")

	view := to("view")
	input := to("input")

	var (
		gotFrame bool
		page     string
		doc      uint64
		focus    Focus
	)

	deadline := time.Now().Add(30 * time.Second)

	for (!gotFrame || focus.Tag == "") && time.Now().Before(deadline) {
		if err := view.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := readLiveFrame(view, maxEngineFrame)
		if err != nil {
			t.Errorf("the view ended: %v", err)

			break
		}

		switch kind {
		case kindFrame:
			n := binary.BigEndian.Uint32(payload[:4])

			var meta frameMeta
			if err := json.Unmarshal(payload[4:4+n], &meta); err != nil {
				t.Fatalf("a frame's meta is not JSON: %v", err)
			}

			if img := payload[4+n:]; len(img) > 2 && img[0] == 0xff && img[1] == 0xd8 && meta.Page != "" {
				gotFrame, page, doc = true, meta.Page, meta.Doc
			}
		case kindFocus:
			if err := json.Unmarshal(payload, &focus); err != nil {
				t.Fatalf("a focus that is not JSON: %v", err)
			}
		}
	}

	if !gotFrame {
		t.Error("the view was sent no JPEG frame")
	}

	// THE FIELD NAMES THE DOCUMENT ITS FRAMES SHOW.
	if focus.Page != page || focus.Doc != doc {
		t.Errorf("the view was told the focus of page %q document %d, while its frames show %q document %d",
			focus.Page, focus.Doc, page, doc)
	}

	focus.Page, focus.Doc = "", 0

	if want := (Focus{Tag: "input", Type: "email", InputMode: "email", Autocomplete: "username"}); focus != want {
		t.Errorf("the view was told the focus %+v, want %+v", focus, want)
	}

	// THE INPUT PORT'S FRAMES ARE READ ON, the latest document they show kept.
	var shownDoc atomic.Uint64

	go func() {
		for {
			kind, payload, err := readLiveFrame(input, maxEngineFrame)
			if err != nil {
				return
			}

			if kind != kindFrame {
				continue
			}

			var meta frameMeta
			if n := binary.BigEndian.Uint32(payload[:4]); json.Unmarshal(payload[4:4+n], &meta) == nil {
				shownDoc.Store(meta.Doc)
			}
		}
	}()

	const secret = "typed-secret-4815162342"

	deadline = time.Now().Add(30 * time.Second)

	// THE VIEW FIRST, AND TO ITS END: it sends text and hangs up its side, and the engine's
	// closing the connection after proves every frame the view sent was read, in order,
	// before anything is typed on the input port.
	if err := writeLiveFrame(view, kindText, mustMarshal(t, map[string]any{"page": page, "doc": doc, "text": "from-the-view"})); err != nil {
		t.Fatal(err)
	}

	if err := closeWrite(t, view); err != nil {
		t.Fatal(err)
	}

	if err := view.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, view); err != nil {
		t.Fatalf("the view was not ended once it hung up: %v", err)
	}

	if err := writeLiveFrame(input, kindText, mustMarshal(t, map[string]any{"page": page, "doc": doc, "text": secret})); err != nil {
		t.Fatal(err)
	}

	var value string

	for time.Now().Before(deadline) {
		r.eval(t, session, `document.getElementById('f').value`, &value)

		if value == secret {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if value != secret {
		t.Errorf("the field holds %q, want what the input port typed and nothing from the view", value)
	}

	if strings.Contains(r.logged(), "secret") {
		t.Errorf("the engine's log carries what was typed: %s", r.logged())
	}

	// A NAVIGATION IS A NEW DOCUMENT, AS REAL CHROME SAYS IT: the same address loaded
	// again is another commit, its frames name another document, and what names the last
	// one is dropped while what names the new one lands.
	r.navigate(t, session, "http://"+siteAddr+"/field")

	for deadline := time.Now().Add(30 * time.Second); shownDoc.Load() == doc || shownDoc.Load() == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("no frame of a new document came after a navigation; the frames name document %d still", doc)
		}

		time.Sleep(50 * time.Millisecond)
	}

	next := shownDoc.Load()

	// THE NEW DOCUMENT'S FIELD HAS ITS FOCUS before anything is typed: a frame of it can
	// come before autofocus is applied, and text inserted then lands nowhere.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var focused bool

		r.eval(t, session, `document.activeElement && document.activeElement.id === 'f'`, &focused)

		if focused {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the new document's field never took the focus")
		}
	}

	for _, ev := range []map[string]any{{"page": page, "doc": doc, "text": "for-the-last-document"},
		{"page": page, "doc": next, "text": "fresh"}} {
		if err := writeLiveFrame(input, kindText, mustMarshal(t, ev)); err != nil {
			t.Fatal(err)
		}
	}

	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		r.eval(t, session, `document.getElementById('f').value`, &value)

		if value != "" || time.Now().After(deadline) {
			break
		}
	}

	if value != "fresh" {
		t.Errorf("after a navigation the field holds %q, want what named the new document alone", value)
	}

	if n, err := Stop(t.Context(), to("control"), started.Launch, false, io.Discard); err != nil || n != 0 {
		t.Errorf("the node's Stop = %d, %v", n, err)
	}

	if report, err := Status(t.Context(), to("control")); err != nil || report != (Report{State: StateIdle}) {
		t.Errorf("Status after a stop = %+v, %v", report, err)
	}
}

// signIn signs in to the test site, keeps state in every store a page has, and submits
// forms that offer to save the password and an address.
func (r *realEngine) signIn(t *testing.T) {
	t.Helper()

	session := r.page(t, "http://"+siteAddr+"/login")
	r.typeInto(t, session, "#u", "alice@example.com")
	r.typeInto(t, session, "#p", "hunter2-password")
	r.submit(t, session, "http://"+siteAddr+"/")

	var body string
	r.eval(t, session, "document.body.innerText", &body)

	if body != "SIGNED-IN" {
		t.Fatalf("the sign-in left %q", body)
	}

	r.navigate(t, session, "http://"+siteAddr+"/state")

	var stored bool
	r.eval(t, session, `(async () => {
  localStorage.setItem('k', 'local-value');
  await new Promise((res, rej) => { const o = indexedDB.open('db', 1); o.onupgradeneeded = () => o.result.createObjectStore('s');
    o.onsuccess = () => { const tx = o.result.transaction('s', 'readwrite'); tx.objectStore('s').put('idb-value', 'k'); tx.oncomplete = res; tx.onerror = rej; }; o.onerror = rej; });
  return true;
})()`, &stored)

	r.navigate(t, session, "http://"+siteAddr+"/address")

	for sel, v := range map[string]string{"#n": "Alice Example", "#a": "1 Main Street", "#c": "Springfield",
		"#z": "12345", "#e": "alice@example.com", "#q": "free text value"} {
		r.typeInto(t, session, sel, v)
	}

	r.submit(t, session, "http://"+siteAddr+"/address")

	// THE ANSWER IS AT THE FORM'S OWN ADDRESS, so its loading is no sign the answer came:
	// the page's text is.
	for deadline := time.Now().Add(30 * time.Second); ; {
		r.eval(t, session, "document.body.innerText", &body)

		if body == "saved" {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the address form left %q, not its answer", body)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// sqliteCount counts the rows of table in the database at path, read-only.
func sqliteCount(t *testing.T, path, table string) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "sqlite3", "file:"+path+"?mode=ro", "select count(*) from "+table).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3 %s %s: %v: %s", filepath.Base(path), table, err, out)
	}

	return strings.TrimSpace(string(out))
}

// A PACKED PROFILE HOLDS ONLY THE ALLOWLISTED FILES, checked by listing, AND NO LOGIN DATA
// OR WEB DATA even after a page offered to save a password and an address, whose own
// databases hold nothing either; it restores the sign-in, its session cookie included.
func TestRealChromePacksASignInAndRestoresIt(t *testing.T) {
	r := newRealEngine(t)
	s := startSite(t)

	id := r.learned(t, desktopIdentity())

	started, err := r.Start(t.Context(), id, false, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	r.signIn(t)

	s.mu.Lock()
	posted := s.addressPosts
	s.mu.Unlock()

	if posted != 1 {
		t.Fatalf("the site was sent %d address forms whole, want the one", posted)
	}

	var checked atomic.Bool

	r.exitedBy = func(profile string) {
		checked.Store(true)

		for db, tables := range map[string][]string{"Login Data": {"logins"}, "Web Data": {"autofill", "addresses"}} {
			for _, table := range tables {
				if got := sqliteCount(t, filepath.Join(profile, "Default", db), table); got != "0" {
					t.Errorf("%s's %s holds %s rows; the policy stores nothing", db, table, got)
				}
			}
		}
	}

	saved, err := r.Stop(t.Context(), started.Launch, true)
	if err != nil {
		t.Fatalf("Stop with a save: %v", err)
	}

	// THE CHECK OF WHAT CHROME STORED RAN, or the assertions in it were never made.
	if !checked.Load() {
		t.Fatal("the profile was packed without its databases being read")
	}

	pack, err := io.ReadAll(saved.Body)
	_ = saved.Body.Close()

	if err != nil || int64(len(pack)) != saved.Size {
		t.Fatalf("the pack: %d bytes of %d, %v", len(pack), saved.Size, err)
	}

	names := packListing(t, pack)

	for _, name := range names {
		if !packAllowed(strings.TrimSuffix(name, "/")) && !packAncestor(strings.TrimSuffix(name, "/")) {
			t.Errorf("the pack holds %s", name)
		}
	}

	for _, want := range []string{"Default/Cookies", "Default/Preferences"} {
		if !slices.Contains(names, want) {
			t.Errorf("the pack lacks %s: %q", want, names)
		}
	}

	t.Logf("the pack is %d bytes of %d entries", len(pack), len(names))

	// THE KEPT PACK IS ANSWERED AGAIN, to a node that lost the first answer.
	again, err := r.Stop(t.Context(), started.Launch, true)
	if err != nil {
		t.Fatalf("a second save: %v", err)
	}

	second, err := io.ReadAll(again.Body)
	_ = again.Body.Close()

	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(second, pack) {
		t.Error("a second save answered another pack")
	}

	if out := os.Getenv(envPackOut); out != "" {
		if err := os.WriteFile(out, pack, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	restoreAndCheck(t, newRealEngine(t), id, pack)
}

// restoreAndCheck starts r from pack and checks the sign-in and the stores are back.
func restoreAndCheck(t *testing.T, r *realEngine, base Identity, pack []byte) {
	t.Helper()

	id := r.learned(t, base)

	if _, err := r.Start(t.Context(), id, false, bytes.NewReader(pack)); err != nil {
		t.Fatalf("Start from the pack: %v", err)
	}

	session := r.page(t, "http://"+siteAddr+"/")

	var body string
	r.eval(t, session, "document.body.innerText", &body)

	if body != "SIGNED-IN" {
		t.Errorf("the restored profile is %q, not signed in", body)
	}

	r.navigate(t, session, "http://"+siteAddr+"/state")

	var state struct {
		Local string `json:"local"`
		IDB   string `json:"idb"`
	}

	r.eval(t, session, `(async () => ({
  local: localStorage.getItem('k'),
  idb: await new Promise((res) => { const o = indexedDB.open('db', 1); o.onupgradeneeded = () => o.result.createObjectStore('s');
    o.onsuccess = () => { const g = o.result.transaction('s').objectStore('s').get('k'); g.onsuccess = () => res(g.result ?? ''); g.onerror = () => res(''); }; o.onerror = () => res(''); }),
}))()`, &state)

	if state.Local != "local-value" || state.IDB != "idb-value" {
		t.Errorf("the restored stores hold %+v", state)
	}
}

// A STOP NAMING AN EARLIER LAUNCH TOUCHES NOTHING OF A NEWER ONE, with a save or
// without: the newer runs on, its profile its own.
func TestRealChromeAStaleStopTouchesNoNewerLaunch(t *testing.T) {
	r := newRealEngine(t)
	_ = startSite(t)

	id := r.learned(t, desktopIdentity())

	first, err := r.Start(t.Context(), id, false, nil)
	if err != nil {
		t.Fatalf("the first Start: %v", err)
	}

	// WITH A SAVE, so the first launch's pack is kept until the next start.
	saved, err := r.Stop(t.Context(), first.Launch, true)
	if err != nil {
		t.Fatalf("the first Stop: %v", err)
	}

	_ = saved.Body.Close()

	second, err := r.Start(t.Context(), id, false, nil)
	if err != nil {
		t.Fatalf("the second Start: %v", err)
	}

	for _, save := range []bool{true, false} {
		if _, err := r.Stop(t.Context(), first.Launch, save); !errors.Is(err, ErrNotRunning) {
			t.Errorf("a stale stop (save %v): %v, want ErrNotRunning", save, err)
		}
	}

	if got := r.Status(); got != (Report{State: StateRunning, Launch: second.Launch}) {
		t.Errorf("Status = %+v after stale stops, want the newer launch running", got)
	}

	session := r.page(t, "http://"+siteAddr+"/")

	var body string
	r.eval(t, session, "document.body.innerText", &body)

	if body == "" {
		t.Error("the newer launch's browser does not answer")
	}

	if _, err := r.Stop(t.Context(), second.Launch, false); err != nil {
		t.Errorf("the newer launch's own Stop: %v", err)
	}
}

// TestRealChromeRestoresAPackFromAnotherHost restores the pack another container wrote,
// so the restore is on another host.
func TestRealChromeRestoresAPackFromAnotherHost(t *testing.T) {
	in := os.Getenv(envPackIn)
	if in == "" {
		t.Skipf("%s is not set", envPackIn)
	}

	pack, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}

	r := newRealEngine(t)
	_ = startSite(t)

	restoreAndCheck(t, r, desktopIdentity(), pack)
}

func packListing(t *testing.T, pack []byte) []string {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(pack))
	if err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(zr)

	var names []string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}

		if err != nil {
			t.Fatal(err)
		}

		names = append(names, hdr.Name)
	}
}

// ENDING THE ACCOUNT ENDS ITS PROCESSES AND NO OTHER ACCOUNT'S: a process of the account
// started in a session of its own, as Chrome's crash handler is, is ended, and another
// account's still answers after. Run as root in the disposable container, with
// throwaway ids no account has.
func TestRealChromeEndingTheAccountEndsItAlone(t *testing.T) {
	_ = newRealEngine(t)

	const browserUID, otherUID = 64001, 64002

	start := func(uid uint32, script string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
		cmd := exec.Command("/bin/sh", "-c", script) //nolint:noctx // ended by the test
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: uid, Gid: uid}}

		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}

		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			_ = cmd.Process.Kill() //nolint:errcheck // one already ended
			_ = cmd.Wait()         //nolint:errcheck // reaped, whatever its status
		})

		return cmd, in, bufio.NewReader(out)
	}

	mine, _, _ := start(browserUID, "exec sleep 600")
	_, otherIn, otherOut := start(otherUID, "read x; echo alive; read y")

	if err := endAccount(browserUID); err != nil {
		t.Fatalf("endAccount: %v", err)
	}

	waited := make(chan error, 1)

	go func() { waited <- mine.Wait() }()

	select {
	case err := <-waited:
		if err == nil {
			t.Error("the account's process exited cleanly, not ended")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the account's process was not ended")
	}

	// THE OTHER ACCOUNT'S PROCESS ANSWERS: alive, not a zombie a signal 0 would reach.
	if _, err := io.WriteString(otherIn, "ping\n"); err != nil {
		t.Fatalf("another account's process could not be asked: %v", err)
	}

	if line, err := otherOut.ReadString('\n'); err != nil || line != "alive\n" {
		t.Errorf("another account's process answered %q, %v; want it alive", line, err)
	}
}

// A START THAT LEARNS READS THE GUEST'S OWN FIELDS FROM ITS PAGE (#1022), through both
// halves of the control protocol: the build the binary reports, the user agent that build
// sends, SwiftShader's renderer, the guest's CPUs and memory, and the fonts the engine read;
// every chosen field as asked. The identity it answers is one a later start pins and is
// verified against, and a page of the test's own reads it.
func TestRealChromeLearnsTheGuestsFields(t *testing.T) {
	r := newRealEngine(t)

	asked := desktopIdentity()

	started, err := StartLearning(t.Context(), answering(t, r.Engine), asked, nil, 0)
	if err != nil {
		t.Fatalf("StartLearning: %v", err)
	}

	got := started.Identity

	fonts, err := FontDigest(FontDirs)
	if err != nil {
		t.Fatal(err)
	}

	build := chromeVersion(t)
	major, _, _ := strings.Cut(build, ".")

	switch {
	case got.Chrome != build || started.Product != "Chrome/"+build:
		t.Errorf("learned the build %q (product %q), want %q", got.Chrome, started.Product, build)
	case !strings.Contains(got.UserAgent, " Chrome/"+major+".0.0.0 ") || strings.Contains(got.UserAgent, "Headless"):
		t.Errorf("learned the user agent %q, want headful Chrome %s's own", got.UserAgent, major)
	case !strings.Contains(got.WebGLRenderer, "SwiftShader"):
		t.Errorf("learned the renderer %q, want SwiftShader", got.WebGLRenderer)
	case got.CPUs < 1 || got.DeviceMemory <= 0:
		t.Errorf("learned %d CPUs and %v of memory", got.CPUs, got.DeviceMemory)
	case got.Fonts != fonts:
		t.Errorf("learned the fonts %q, want the guest's %q", got.Fonts, fonts)
	case !SameChoices(got, asked):
		t.Errorf("the learned identity %+v moved a chosen field of %+v", got, asked)
	}

	if _, err := Stop(t.Context(), answering(t, r.Engine), started.Launch, false, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// PINNED, THE LEARNED IDENTITY IS VERIFIED AS IT WAS LEARNED, and a page of the test's
	// own reads it.
	pinned, err := Start(t.Context(), answering(t, r.Engine), got, nil, 0)
	if err != nil {
		t.Fatalf("a start pinning the learned identity: %v", err)
	}

	startSite(t)

	session := r.page(t, "http://"+siteAddr+"/report")

	var o observed
	r.eval(t, session, observeScript, &o)

	if field := got.mismatch(version{Product: pinned.Product, UserAgent: got.UserAgent}, o); field != "" {
		t.Errorf("the test's own page read %s differently from what was learned: %+v", field, o)
	}

	if _, err := Stop(t.Context(), answering(t, r.Engine), pinned.Launch, false, nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// THE ENGINE'S PROBE ASKS A REAL PAGE WHETHER ITS PROFILE IS SIGNED IN (#1032): signed out
// through a site's redirect to its sign-in form, signed in once the profile is, signed in
// when the page shows its account only after it loads, and unknown, with its reason, for a
// page that shows both, neither, a selector the browser refuses, and a page that never
// loads. Nothing of the page is in the engine's log.
func TestRealChromeProbesASignIn(t *testing.T) {
	r := newRealEngine(t)
	startSite(t)

	started, err := r.Start(t.Context(), r.learned(t, desktopIdentity()), false, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	probe := func(path, signedIn string, within time.Duration) ProbeAnswer {
		t.Helper()

		at := time.Now()

		answer, err := r.Probe(t.Context(), started.Launch, Probe{URL: "http://" + siteAddr + path,
			SignedIn: signedIn, SignedOut: `form[action="/login"]`, Within: within})
		if err != nil {
			t.Fatalf("Probe(%s): %v", path, err)
		}

		t.Logf("the probe of %s answered %s %s in %s", path, answer.Result, answer.Reason,
			time.Since(at).Round(time.Millisecond))

		return answer
	}

	for _, tc := range []struct {
		path, signedIn string
		within         time.Duration
		want           ProbeAnswer
	}{
		{"/probe/account", "#account", 10 * time.Second, ProbeAnswer{Result: ProbeSignedOut}},
		{"/probe/both", "#account", 10 * time.Second, ProbeAnswer{Result: ProbeUnknown, Reason: ProbeBoth}},
		{"/probe/neither", "#account", 10 * time.Second, ProbeAnswer{Result: ProbeUnknown, Reason: ProbeNeither}},
		{"/probe/account", "div[", 10 * time.Second, ProbeAnswer{Result: ProbeUnknown,
			Reason: ProbeInvalidSelector}},
	} {
		if got := probe(tc.path, tc.signedIn, tc.within); got != tc.want {
			t.Errorf("the probe of %s with %q answered %+v, want %+v", tc.path, tc.signedIn, got, tc.want)
		}
	}

	r.signIn(t)

	for _, path := range []string{"/probe/account", "/probe/late"} {
		if got := probe(path, "#account", 10*time.Second); got != (ProbeAnswer{Result: ProbeSignedIn}) {
			t.Errorf("the probe of %s once signed in answered %+v", path, got)
		}
	}

	// A PAGE THAT NEVER LOADS: a port nothing listens on.
	answer, err := r.Probe(t.Context(), started.Launch, Probe{URL: "http://127.0.0.1:9/", SignedIn: "#account",
		SignedOut: "form", Within: 10 * time.Second})
	if err != nil || answer.Result != ProbeUnknown ||
		(answer.Reason != ProbeNavigationFailed && answer.Reason != ProbeNotLoaded) {
		t.Errorf("the probe of a page that never loads answered %+v, %v", answer, err)
	}

	r.logMu.Lock()
	logged := r.log.String()
	r.logMu.Unlock()

	if strings.Contains(logged, "Alice's account") || strings.Contains(logged, "#account") {
		t.Errorf("the engine's log quotes the page or the probe:\n%s", logged)
	}
}
