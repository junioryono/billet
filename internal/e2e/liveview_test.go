package e2e

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	sessions "github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// viewEngine is a session's engine's input port as the test plays it: it sends a viewer
// one frame as it joins and records every frame a viewer sends it.
type viewEngine struct {
	mu   sync.Mutex
	got  [][]byte
	conn int
	done int
}

// serve is what a session's guest answers on port: the control port through engines,
// and the input port as the view engine.
func (v *viewEngine) serve(engines *sessionEngines) func(string, int) simulated.Serve {
	return func(session string, port int) simulated.Serve {
		if port != guestbrowser.InputPort {
			return engines.serve(session, port)
		}

		return func(c net.Conn) {
			defer c.Close()

			v.mu.Lock()
			v.conn++
			v.mu.Unlock()

			defer func() {
				v.mu.Lock()
				v.done++
				v.mu.Unlock()
			}()

			if _, err := c.Write(liveFrame('i', `{"held":true}`)); err != nil {
				return
			}

			for {
				var head [5]byte
				if _, err := io.ReadFull(c, head[:]); err != nil {
					return
				}

				body := make([]byte, binary.BigEndian.Uint32(head[1:]))
				if _, err := io.ReadFull(c, body); err != nil {
					return
				}

				v.mu.Lock()
				v.got = append(v.got, append(head[:], body...))
				v.mu.Unlock()
			}
		}
	}
}

// liveFrame is one live-view frame of kind and payload.
func liveFrame(kind byte, payload string) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], uint32(len(payload)))
	copy(b[5:], payload)

	return b
}

// AN INTERACTIVE SESSION LIVES WHILE ITS VIEWER WATCHES, AND ENDS ON ITS IDLE TIMEOUT ONCE
// THE VIEWER LEAVES (#1022): started and given a live view over the API with an
// application's key, the view opened through the assembled edge with its token in the
// subprotocols, its frames carried over the relay channel to the guest's engine and
// back, and its use recorded while it is open, so a session past its interactive idle
// timeout since it opened still runs while its viewer is there.
func TestAnInteractiveSessionLivesWhileItsViewerWatches(t *testing.T) {
	var (
		mu  sync.Mutex
		now = time.Now()
	)

	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}
	advance := func(d time.Duration) time.Time {
		mu.Lock()
		defer mu.Unlock()

		now = now.Add(d)

		return now
	}

	host := simulated.NewHost()
	engines := newSessionEngines(t)
	view := &viewEngine{}
	host.ServeBrowsers(view.serve(engines))

	gh := newSignInGitHub(t, "acme/billet-test")
	certPath, keyPath, pool := edgeCertificate(t)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-sign-in-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	gate := &gatedProvider{}

	s := newStack(t, browserStackOpts(host, gate, withClock(clock), withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(cfg *config.Config) {
			cfg.Server.Browsers = &config.BrowsersConfig{GoldenImages: []string{workspaceImage},
				MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory}
			cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:          &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				GitHub:       &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Applications: &config.EdgeApplicationsConfig{}}
		}))...)
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)
	app := anApplication(t, s)

	key := webauth.ApplicationKeyPrefix + strings.Repeat("K", 43)
	if _, err := s.alloc.CreateApplicationKey(t.Context(), alloc.NewApplicationKey{ApplicationID: app.ID,
		Hash: webauth.HashOf(key), Prefix: key[:12], Label: "e2e",
		Scopes: []string{webauth.ScopeBrowserEmbed, webauth.ScopeBrowserLiveView, webauth.ScopeBrowserSessions},
		By:     "operator e2e"}); err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	client := &http.Client{Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}

	call := func(method, path, body string) (int, []byte) {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", "Bearer "+key)

		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()

		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}

		return resp.StatusCode, out
	}

	deadline := time.Now().Add(30 * time.Second)
	for code, _ := call(http.MethodGet, "/healthz", ""); code != http.StatusOK; code, _ = call(http.MethodGet,
		"/healthz", "") {
		if time.Now().After(deadline) {
			t.Fatal("the controller never served its edge")
		}

		time.Sleep(50 * time.Millisecond)
	}

	code, body := call(http.MethodPost, "/api/v1/browser/sessions", `{"interactive": true}`)

	var started api.BrowserSessionResponse
	if code != http.StatusCreated || json.Unmarshal(body, &started) != nil {
		t.Fatalf("an interactive session's start answered %d %s", code, body)
	}

	sess := awaitSession(t, s, started.ID, sessions.StateRunning)
	if sess.IdleTimeout != config.DefaultBrowserInteractiveIdleTimeout {
		t.Fatalf("an interactive session idles for %s, want %s", sess.IdleTimeout,
			config.DefaultBrowserInteractiveIdleTimeout)
	}

	code, body = call(http.MethodPost, "/api/v1/browser/sessions/"+sess.ID+"/live-view", `{"mode": "input"}`)

	var minted api.MintedLiveViewResponse
	if code != http.StatusCreated {
		t.Fatalf("the live view's mint answered %d", code)
	}

	// THE BODY HOLDS THE TOKEN, and is never printed.
	if err := json.Unmarshal(body, &minted); err != nil || minted.Token == "" {
		t.Fatal("the live view's mint answered no token")
	}

	// THE VIEWER'S PAGE (#1026), on the edge's own origin and never carrying the token: framed
	// nowhere until the application names where, then by exactly that, read from the ledger.
	// A URL CARRYING THE TOKEN IS NEVER PRINTED.
	if want := origin + "/browser/sessions/" + sess.ID + "/live"; strings.Contains(minted.ViewerURL, minted.Token) {
		t.Fatal("viewer_url carries the live view's token")
	} else if minted.ViewerURL != want {
		t.Fatalf("viewer_url is %q, want %q", minted.ViewerURL, want)
	}

	ancestors := func() (string, string) {
		t.Helper()

		resp, err := client.Get(minted.ViewerURL) //nolint:noctx // the client's own timeout bounds it
		if err != nil {
			t.Fatalf("the viewer's page: %v", err)
		}
		defer resp.Body.Close()

		page, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "/browser/live-view/boot.js") {
			t.Fatalf("the viewer's page answered %d (%v)", resp.StatusCode, err)
		}

		for d := range strings.SplitSeq(resp.Header.Get("Content-Security-Policy"), ";") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(d), "frame-ancestors "); ok {
				return v, resp.Header.Get("X-Frame-Options")
			}
		}

		t.Fatalf("the viewer's page names no frame-ancestors: %q", resp.Header.Get("Content-Security-Policy"))

		return "", ""
	}

	if got, xfo := ancestors(); got != "'none'" || xfo != "DENY" {
		t.Errorf("an application with no embed origins: frame-ancestors %q, X-Frame-Options %q", got, xfo)
	}

	if code, body := call(http.MethodPut, "/api/v1/application/embed-origins",
		`{"origins": ["https://app.example"]}`); code != http.StatusOK {
		t.Fatalf("the application's embed origins answered %d %s", code, body)
	}

	if got, xfo := ancestors(); got != "https://app.example" || xfo != "" {
		t.Errorf("an application embedding at https://app.example: frame-ancestors %q, X-Frame-Options %q", got, xfo)
	}

	viewer, resp, err := websocket.DialOffering(t.Context(), "wss://"+addr+"/api/v1/browser/sessions/"+sess.ID+"/view",
		[]string{api.LiveViewSubprotocol, api.LiveViewTokenProtocol + minted.Token}, api.LiveViewSubprotocol, nil,
		client)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("the viewer could not open the view: %v", err)
	}
	defer viewer.Close()

	// THE ENGINE'S FRAME REACHES THE VIEWER, and the viewer's reaches the engine.
	first := make([]byte, len(liveFrame('i', `{"held":true}`)))
	if _, err := io.ReadFull(viewer, first); err != nil || !bytes.Equal(first, liveFrame('i', `{"held":true}`)) {
		t.Fatalf("the viewer read %q (%v), want the engine's frame", first, err)
	}

	typed := liveFrame('x', `{"page":"p1","text":"a person signing in"}`)
	if _, err := viewer.Write(typed); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, "the engine read the viewer's frame", func() bool {
		view.mu.Lock()
		defer view.mu.Unlock()

		return len(view.got) == 1 && bytes.Equal(view.got[0], typed)
	})

	// THE VIEWER WATCHES PAST THE IDLE TIMEOUT: the clock moves less than the timeout at a
	// time, and each time the open view's use is recorded at the new time, so the session
	// is never idle for as long as its timeout though more than it has passed in all.
	step := config.DefaultBrowserInteractiveIdleTimeout * 2 / 3
	for range 2 {
		at := advance(step)

		waitUntil(t, "the open view's use recorded at the moved clock", func() bool {
			got, err := s.alloc.BrowserSession(t.Context(), sess.ID)

			return err == nil && !got.LastActivity.Before(at)
		})
	}

	// STILL CONNECTED after the last move: a frame the viewer sends reaches the engine.
	again := liveFrame('x', `{"page":"p1","text":" still here"}`)
	if _, err := viewer.Write(again); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, "the engine read the viewer's second frame", func() bool {
		view.mu.Lock()
		defer view.mu.Unlock()

		return len(view.got) == 2 && bytes.Equal(view.got[1], again)
	})

	if got, err := s.alloc.BrowserSession(t.Context(), sess.ID); err != nil || got.State != sessions.StateRunning ||
		got.Request != sessions.RequestNone {
		t.Fatalf("a session watched for %s, past its idle timeout, reads %s with request %q (%v)", 2*step,
			got.State, got.Request, err)
	}

	// THE VIEWER LEAVES, and its idle timeout runs from the moment it left.
	if err := viewer.Close(); err != nil {
		t.Fatal(err)
	}

	// THE VIEW'S END RECORDED: the engine's end of its stream closes, and its last use is
	// written beside the handler's release, at whatever time it is then; so the clock
	// moves past the idle timeout until the release is asked, at most twice.
	waitUntil(t, "the engine's end of the view closed", func() bool {
		view.mu.Lock()
		defer view.mu.Unlock()

		return view.done == 1
	})

	released := false

	for range 2 {
		advance(config.DefaultBrowserInteractiveIdleTimeout + time.Second)

		deadline := time.Now().Add(15 * time.Second)
		for !released && time.Now().Before(deadline) {
			got, err := s.alloc.BrowserSession(t.Context(), sess.ID)
			released = err == nil && got.Request == sessions.RequestRelease

			time.Sleep(50 * time.Millisecond)
		}

		if released {
			break
		}
	}

	if !released {
		t.Fatal("an interactive session its viewer left was never asked to release")
	}

	if got := awaitSession(t, s, sess.ID, sessions.StateReleased); got.Reason != sessions.ReleaseIdleTimeout {
		t.Errorf("an interactive session its viewer left was released for %q, want idle_timeout", got.Reason)
	}
}
