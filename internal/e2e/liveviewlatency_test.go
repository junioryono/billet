package e2e

import (
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	sessions "github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// envMeasureViews opts into TestLeaseCommandsWhileViewsStream, a measurement rather
// than a check: it runs for about a minute and its figures are recorded by hand.
const envMeasureViews = "BILLET_TEST_MEASURE_VIEWS"

// streamingView is a session's engine's view port as a page that never stops changing:
// a frame of frameSize as fast as the viewer takes them, until its viewer leaves.
func streamingView(engines *sessionEngines, frameSize int) func(string, int) simulated.Serve {
	payload := make([]byte, 4+2+frameSize)
	meta := []byte(`{}`)
	binary.BigEndian.PutUint32(payload, uint32(len(meta)))
	copy(payload[4:], meta)

	frame := make([]byte, 5+len(payload))
	frame[0] = 'f'
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)

	return func(session string, port int) simulated.Serve {
		if port != guestbrowser.ViewPort {
			return engines.serve(session, port)
		}

		return func(c net.Conn) {
			defer c.Close()

			for {
				if _, err := c.Write(frame); err != nil {
					return
				}
			}
		}
	}
}

// LEASE COMMANDS WHILE LIVE VIEWS STREAM (#1026's done-when): a session's start (its
// compute's launch command, carried to the node over the long-poll) and its release
// (the destroy) are timed, from the API's answer to the ledger's record, with no view
// open and then with views streaming at their budget over the same node's relay channel.
// The figures go into docs/reference/records/browser-sessions.md; the test fails only if
// a view is not held to its budget or a command never completes.
func TestLeaseCommandsWhileViewsStream(t *testing.T) {
	if os.Getenv(envMeasureViews) == "" {
		t.Skipf("set %s=1 to measure lease commands while live views stream", envMeasureViews)
	}

	cycles, views, frameSize := 10, 8, 256<<10
	if raw := os.Getenv(envMeasureViews); raw != "1" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 32 {
			views = n
		}
	}

	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(streamingView(engines, frameSize))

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

	s := newStack(t, browserStackOpts(host, &gatedProvider{}, withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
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

	app, err := s.alloc.CreateApplication(t.Context(), alloc.NewApplication{Name: "e2e-measure",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 4, SessionsPerMinute: 120},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 600}, By: "e2e"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	key := webauth.ApplicationKeyPrefix + strings.Repeat("M", 43)
	if _, err := s.alloc.CreateApplicationKey(t.Context(), alloc.NewApplicationKey{ApplicationID: app.ID,
		Hash: webauth.HashOf(key), Prefix: key[:12], Label: "e2e",
		Scopes: []string{webauth.ScopeBrowserLiveView, webauth.ScopeBrowserSessions}, By: "operator e2e"}); err != nil {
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

	waitUntil(t, "the controller to serve its edge", func() bool {
		code, _ := call(http.MethodGet, "/healthz", "")

		return code == http.StatusOK
	})

	start := func() string {
		t.Helper()

		code, body := call(http.MethodPost, "/api/v1/browser/sessions", `{}`)

		var started api.BrowserSessionResponse
		if code != http.StatusCreated || json.Unmarshal(body, &started) != nil {
			t.Fatalf("a session's start answered %d %s", code, body)
		}

		return started.ID
	}

	// cycle starts a session and releases it, timing each command from the API's answer
	// (the ledger's record of the request, which the node's long-poll then carries) to the
	// first read that finds its outcome recorded.
	cycle := func() (time.Duration, time.Duration) {
		id := start()
		began := time.Now()
		awaitSession(t, s, id, sessions.StateRunning)
		running := time.Since(began)

		if code, body := call(http.MethodPost, "/api/v1/browser/sessions/"+id+"/release", ""); code !=
			http.StatusAccepted {
			t.Fatalf("a release answered %d %s", code, body)
		}

		began = time.Now()
		awaitSession(t, s, id, sessions.StateReleased)

		return running, time.Since(began)
	}

	measure := func(label string) {
		var starts, releases []time.Duration

		for range cycles {
			a, b := cycle()
			starts, releases = append(starts, a), append(releases, b)
		}

		t.Logf("%s: start to running %s, release to released %s", label, spread(starts), spread(releases))
	}

	measure("no view open")

	// THE STREAMED SESSION AND ITS VIEWS, each a viewer reading as fast as it can.
	streamed := start()
	awaitSession(t, s, streamed, sessions.StateRunning)

	code, body := call(http.MethodPost, "/api/v1/browser/sessions/"+streamed+"/live-view", `{"mode": "view"}`)

	var minted api.MintedLiveViewResponse
	if code != http.StatusCreated || json.Unmarshal(body, &minted) != nil {
		t.Fatalf("the live view's mint answered %d", code)
	}

	var readers sync.WaitGroup

	// EACH VIEWER'S OWN COUNT, and whether its stream ended: one viewer that stops is not
	// hidden by another that runs.
	carried := make([]atomic.Int64, views)
	stopped := make([]atomic.Bool, views)

	streamsBegan := time.Now()

	for i := range views {
		viewer, resp, err := websocket.DialOffering(t.Context(), minted.URL,
			[]string{api.LiveViewSubprotocol, api.LiveViewTokenProtocol + minted.Token}, api.LiveViewSubprotocol, nil,
			client)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		if err != nil {
			t.Fatalf("a viewer could not open the view: %v", err)
		}

		t.Cleanup(func() { _ = viewer.Close() })

		readers.Go(func() {
			defer stopped[i].Store(true)

			buf := make([]byte, 64<<10)

			for {
				n, err := viewer.Read(buf)
				carried[i].Add(int64(n))

				if err != nil {
					return
				}
			}
		})
	}

	total := func() []int64 {
		out := make([]int64, views)
		for i := range carried {
			out[i] = carried[i].Load()
		}

		return out
	}

	// EVERY VIEWER FLOWING, then its burst spent, before anything is timed: the rate is
	// counted from after each view's second's burst.
	waitUntil(t, "every viewer to be sent a frame", func() bool {
		for i := range carried {
			if carried[i].Load() < int64(frameSize) {
				return false
			}
		}

		return true
	})

	time.Sleep(2 * time.Second)

	fromBytes, from := total(), time.Now()

	measure("with " + strconv.Itoa(views) + " views streaming")

	// AT LEAST TEN SECONDS COUNTED, however quickly the cycles ran.
	if left := 10*time.Second - time.Since(from); left > 0 {
		time.Sleep(left)
	}

	elapsed, toBytes := time.Since(from), total()
	budget := float64(config.DefaultViewBandwidth)

	var sum float64

	// EACH VIEW HELD TO ITS BUDGET, and each still flowing at nearly all of it: a view that
	// stopped, or one starved by another, fails here.
	for i := range views {
		rate := float64(toBytes[i]-fromBytes[i]) / elapsed.Seconds()
		sum += rate

		switch {
		case stopped[i].Load():
			t.Errorf("viewer %d's stream ended while it was measured", i+1)
		case rate > budget*1.05:
			t.Errorf("viewer %d carried %.2f MiB/s, past its budget of %.0f MiB/s", i+1, rate/(1<<20), budget/(1<<20))
		case rate < budget*0.8:
			t.Errorf("viewer %d carried %.2f MiB/s, well short of its budget of %.0f MiB/s", i+1, rate/(1<<20),
				budget/(1<<20))
		}
	}

	t.Logf("%d views carried %.1f MiB/s in all over %s after their burst, %.2f MiB/s a view on average against a "+
		"budget of %.0f MiB/s (%s since they opened)", views, sum/(1<<20), elapsed.Round(time.Millisecond),
		sum/float64(views)/(1<<20), budget/(1<<20), time.Since(streamsBegan).Round(time.Millisecond))

	if code, body := call(http.MethodPost, "/api/v1/browser/sessions/"+streamed+"/release", ""); code !=
		http.StatusAccepted {
		t.Fatalf("the streamed session's release answered %d %s", code, body)
	}

	awaitSession(t, s, streamed, sessions.StateReleased)

	// THE VIEWERS' STREAMS END WITH THE SESSION, within a bound.
	joined := make(chan struct{})

	go func() {
		readers.Wait()
		close(joined)
	}()

	select {
	case <-joined:
	case <-time.After(30 * time.Second):
		t.Fatal("a viewer's stream did not end within 30s of its session's release")
	}
}

// spread is durations' median, 95th percentile and largest.
func spread(d []time.Duration) string {
	s := slices.Clone(d)
	slices.Sort(s)

	at := func(q float64) time.Duration {
		return s[min(len(s)-1, int(q*float64(len(s))))].Round(time.Millisecond)
	}

	return "p50 " + at(0.5).String() + ", p95 " + at(0.95).String() + ", max " + s[len(s)-1].Round(time.Millisecond).String()
}
