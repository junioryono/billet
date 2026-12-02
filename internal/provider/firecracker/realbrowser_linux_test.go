//go:build linux

package firecracker

import (
	"bufio"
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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
)

// A BROWSER SESSION IN A REAL FIRECRACKER GUEST, THROUGH THE REAL JAILER (#1022).
//
// A browser golden is captured from an image carrying the engine, its unit and its
// account, Xvfb, fonts and the licensed google-chrome component, and restored as a browser
// session: a fork in a network namespace of its own, its egress watched, proved unique and
// released before anything reaches it. The engine is then started over its control port,
// learning the guest's own fields, and driven over CDP on its port 5154, each through the
// VMM's vsock exactly as the node's relay streams reach them (DialBrowser). It proves what
// #1021's record left open: Chrome under billet's guest kernel and its sandbox, CDP over a
// real guest's vsock, a page that loads from the network through the session's namespace,
// and the time from a warm golden to a usable CDP endpoint, logged beside
// docs/reference/records/browser-sessions.md. It then destroys the session and finds it
// gone.
//
// It skips wherever requireRealHost does, on a host where a workspace runs, without
// BILLET_TEST_WORKSPACE_NETWORK, and without BILLET_TEST_BROWSER_IMAGE=1, which says
// BILLET_TEST_GOLDEN_IMAGE carries the engine and Chrome. BILLET_TEST_BROWSER_RUNS restores that many sessions one after
// another from the one golden (default 3), each timed.
func TestRealFirecrackerRunsABrowserSession(t *testing.T) {
	env, pool := requireRealBrowserHost(t)

	runs := 3
	if raw := os.Getenv("BILLET_TEST_BROWSER_RUNS"); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &runs); err != nil || runs < 1 || runs > 10 {
			t.Fatalf("BILLET_TEST_BROWSER_RUNS=%q is not 1 to 10", raw)
		}
	}

	p, snapshot, evidence := newRealBrowserGolden(t.Context(), t, env, pool, "selftest-browser-")

	for run := range runs {
		// A RUN THAT FAILED MAY HAVE LEFT ITS SESSION UNSETTLED: no other restores beside it.
		if !t.Run(fmt.Sprintf("session %d", run+1), func(t *testing.T) {
			runRealBrowserSession(t, p, env, snapshot, evidence)
		}) {
			break
		}
	}
}

// requireRealBrowserHost is requireRealHost's host, and the range a session's veth is
// drawn from, once the environment says its golden image carries the browser engine.
func requireRealBrowserHost(t *testing.T) (realHost, string) {
	t.Helper()

	env := requireRealHost(t)

	pool := os.Getenv("BILLET_TEST_WORKSPACE_NETWORK")
	if pool == "" {
		t.Skip("set BILLET_TEST_WORKSPACE_NETWORK to a range for the sessions' veths to run this")
	}

	if os.Getenv("BILLET_TEST_BROWSER_IMAGE") != "1" {
		t.Skip("set BILLET_TEST_BROWSER_IMAGE=1 when BILLET_TEST_GOLDEN_IMAGE carries the browser engine and Chrome")
	}

	// A HOST A PRODUCTION NODE SHARES IS HELD FOR THE RUN BY ITS OPERATOR, never by this
	// test: a session's restore rewrites the host's workspace rules for the test's range,
	// and while its veth is on the host a production node that restarts (an upgrade's
	// rollback included) refuses to start. No lock a test takes reaches either.
	if os.Getenv("BILLET_TEST_HOST_HELD") != "1" {
		t.Skip("set BILLET_TEST_HOST_HELD=1 once no workspace may start on this host and no node on it may " +
			"restart or upgrade until the test ends")
	}

	// A HOST RUNNING A WORKSPACE IS SKIPPED BEFORE ANYTHING ELSE IS ASKED OF IT, and asked
	// again just before the host is touched.
	requireNoWorkspaces(t)

	return env, pool
}

// newRealBrowserGolden is a provider whose sessions draw their veths from pool, their
// egress watched by a host of the test's own, and a browser golden it built and captured
// from env's image as a snapshot named with prefix. The host's workspace tables are held
// as they stood, and the golden's builder, snapshot and system disk removed, at the test's
// end.
func newRealBrowserGolden(ctx context.Context, t *testing.T, env realHost, pool, prefix string) (*Provider, string,
	provider.SnapshotEvidence,
) {
	t.Helper()

	// BEFORE THE HOST IS TOUCHED: a restore would make a running workspace's host rules again.
	requireNoWorkspaces(t)

	cfg := env.cfg
	cfg.WorkspaceNetwork = pool

	host := egress.NewHost(t.TempDir(), slog.Default(), egress.WithFirstMark(0xff00))
	t.Cleanup(host.Close)
	host.Prepare(ctx)

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot watch a session's egress: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	builder := provider.InstanceName(env.lease)
	snapshot := prefix + env.lease[:12]
	published := filepath.Join(p.snapshotsDir(), snapshot)

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if err := env.disk.removeGolden(ctx, goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})
	keepWorkspaceTables(t)
	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, builder); err != nil {
			t.Errorf("cleanup the builder: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := os.RemoveAll(published); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	built := time.Now()

	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 4 * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	evidence, err := p.Capture(ctx, builder, snapshot, "browser:selftest")
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	t.Logf("the browser golden was built and captured in %s", time.Since(built).Round(time.Millisecond))

	return p, snapshot, evidence
}

// runRealBrowserSession restores one browser session from the golden, starts its browser
// learning the guest's fields, drives it over CDP, loads a page from the network, and
// destroys it, logging each step's time.
func runRealBrowserSession(t *testing.T, p *Provider, env realHost, snapshot string,
	evidence provider.SnapshotEvidence,
) {
	t.Helper()

	session := freshLease(t)
	name := provider.InstanceName(freshLease(t))

	destroyed := false

	t.Cleanup(func() {
		if destroyed {
			return
		}

		ctx, cancel := teardownContext(t)
		defer cancel()

		if err := settleRealSession(ctx, p, name); err != nil {
			t.Errorf("cleanup the session %s: %v", name, err)
		}
	})

	began := time.Now()

	if _, err := p.LaunchBrowser(t.Context(), provider.Spec{
		Name: name, Image: env.image, VCPU: 2, Memory: 4 * config.GiB, Trust: provider.TrustTrusted,
		Egress: egress.Observe(), Workload: provider.WorkloadBrowser,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: session},
		Browser:   &provider.BrowserSpec{SessionID: session},
	}, snapshot, evidence); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	restored := time.Now()

	res, err := resourcesOf(p.jailFor(name))
	if err != nil || !res.Released || !res.Unique.proved() || res.Workspace == nil {
		t.Fatalf("the session's record says released %t, proved %t, namespace %t (%v)", res.Released,
			res.Unique.proved(), res.Workspace != nil, err)
	}

	chosen := guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1,
	}

	var started guestbrowser.Started

	listening := realEngineCall(t.Context(), t, p, name, session, func(conn net.Conn) error {
		var err error
		started, err = guestbrowser.StartLearning(t.Context(), conn, chosen, nil, 0)

		return err
	})

	ready := time.Now()

	t.Logf("restored and released in %s; the engine listened %s later and its browser answered %s after that "+
		"(%s from the launch to a usable CDP endpoint)", restored.Sub(began).Round(time.Millisecond),
		listening.Sub(restored).Round(time.Millisecond), ready.Sub(listening).Round(time.Millisecond),
		ready.Sub(began).Round(time.Millisecond))

	t.Logf("the guest reported: %s, %d CPUs, %v GiB, renderer %q", started.Product, started.Identity.CPUs,
		started.Identity.DeviceMemory, started.Identity.WebGLRenderer)

	if !strings.Contains(started.Identity.WebGLRenderer, "SwiftShader") || started.Identity.CPUs != 2 {
		t.Errorf("the guest reported %q and %d CPUs, want SwiftShader and its 2 vCPUs",
			started.Identity.WebGLRenderer, started.Identity.CPUs)
	}

	// CDP, OVER THE GUEST'S VSOCK ON THE ENGINE'S PORT, as a node's relay stream reaches it.
	stream, err := p.DialBrowser(t.Context(), name, session, guestbrowser.CDPPort)
	if err != nil {
		t.Fatalf("DialBrowser CDP: %v", err)
	}
	defer stream.Close()

	conn, ok := stream.(net.Conn)
	if !ok {
		t.Fatal("the guest's stream is no net.Conn")
	}

	if err := conn.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	cdp := dialCDP(t, conn)

	var version struct {
		Product string `json:"product"`
	}

	cdp.call(t, "", "Browser.getVersion", nil, &version)

	if version.Product != started.Product {
		t.Errorf("CDP reports %q, and the engine started %q", version.Product, started.Product)
	}

	// A PAGE FROM THE NETWORK, through the session's own namespace and watched egress.
	var target struct {
		TargetID string `json:"targetId"`
	}

	loaded := time.Now()

	cdp.call(t, "", "Target.createTarget", map[string]any{"url": "https://example.com/"}, &target)

	var attached struct {
		SessionID string `json:"sessionId"`
	}

	cdp.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)

	title := ""

	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		var evaluated struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}

		cdp.call(t, attached.SessionID, "Runtime.evaluate", map[string]any{
			"expression": "document.readyState === 'complete' ? document.title : ''", "returnByValue": true,
		}, &evaluated)

		if title = evaluated.Result.Value; title != "" {
			break
		}
	}

	if !strings.Contains(title, "Example") {
		t.Errorf("the page from the network titled itself %q, want example.com's", title)
	}

	t.Logf("a page from the network loaded in %s", time.Since(loaded).Round(time.Millisecond))

	_ = conn.Close()

	// DESTROYED, AND GONE, ITS RULES WITH IT, within its own bound.
	settle, cancelSettle := teardownContext(t)
	defer cancelSettle()

	if err := settleRealSession(settle, p, name); err != nil {
		t.Fatal(err)
	}

	destroyed = true
}

// realEngineCall runs call on a connection to the session's engine on its control port,
// asking again while nothing listens there, within two minutes and within ctx, and
// answers when it first listened.
func realEngineCall(ctx context.Context, t *testing.T, p *Provider, name, session string,
	call func(net.Conn) error,
) time.Time {
	t.Helper()

	port := guestbrowser.ControlPort

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	for {
		stream, err := p.DialBrowser(ctx, name, session, port)
		if err == nil {
			listened := time.Now()

			conn, ok := stream.(net.Conn)
			if !ok {
				t.Fatal("the guest's stream is no net.Conn")
			}

			err := call(conn)
			_ = conn.Close()

			if err != nil {
				t.Fatalf("the engine's control port: %v", err)
			}

			return listened
		}

		if !errors.Is(err, provider.ErrNoGuestListener) || ctx.Err() != nil {
			t.Fatalf("reach the engine on port %d: %v", port, err)
		}

		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// cdpClient is the smallest CDP client over one WebSocket: text frames, masked as a
// client's are, one call at a time, events skipped.
type cdpClient struct {
	conn net.Conn
	r    *bufio.Reader
	next int
}

// dialCDP upgrades conn to the engine's browser endpoint.
func dialCDP(t *testing.T, conn net.Conn) *cdpClient {
	t.Helper()

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	request := "GET /devtools/browser HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\nSec-WebSocket-Version: 13\r\n\r\n"

	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write the handshake: %v", err)
	}

	r := bufio.NewReader(conn)

	status, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("the handshake answered %q, %v", status, err)
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read the handshake's headers: %v", err)
		}

		if line == "\r\n" {
			break
		}
	}

	return &cdpClient{conn: conn, r: r}
}

// call sends one CDP method and decodes its result into out, skipping events.
func (c *cdpClient) call(t *testing.T, session, method string, params, out any) {
	t.Helper()

	c.next++

	msg := map[string]any{"id": c.next, "method": method}
	if params != nil {
		msg["params"] = params
	}

	if session != "" {
		msg["sessionId"] = session
	}

	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.writeFrame(body); err != nil {
		t.Fatalf("send %s: %v", method, err)
	}

	for {
		frame, err := c.readFrame()
		if err != nil {
			t.Fatalf("read the answer to %s: %v", method, err)
		}

		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		if err := json.Unmarshal(frame, &reply); err != nil {
			t.Fatalf("an answer that is not JSON: %v", err)
		}

		if reply.ID != c.next {
			continue
		}

		if reply.Error != nil {
			t.Fatalf("%s answered an error: %s", method, reply.Error.Message)
		}

		if out != nil {
			if err := json.Unmarshal(reply.Result, out); err != nil {
				t.Fatalf("decode the answer to %s: %v", method, err)
			}
		}

		return
	}
}

// writeFrame writes one masked text frame.
func (c *cdpClient) writeFrame(payload []byte) error {
	header := []byte{0x81}

	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xffff:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = binary.BigEndian.AppendUint64(append(header, 0x80|127), uint64(n))
	}

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}

	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}

	_, err := c.conn.Write(append(append(header, mask...), masked...))

	return err
}

// readFrame reads one whole message, joining its continuation frames.
func (c *cdpClient) readFrame() ([]byte, error) {
	var message []byte

	for {
		head := make([]byte, 2)
		if _, err := io.ReadFull(c.r, head); err != nil {
			return nil, err
		}

		n := uint64(head[1] & 0x7f)

		switch n {
		case 126:
			ext := make([]byte, 2)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = uint64(binary.BigEndian.Uint16(ext))
		case 127:
			ext := make([]byte, 8)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = binary.BigEndian.Uint64(ext)
		}

		if n > 64<<20 {
			return nil, fmt.Errorf("a frame of %d bytes", n)
		}

		payload := make([]byte, n)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return nil, err
		}

		message = append(message, payload...)

		if head[0]&0x80 != 0 {
			return message, nil
		}
	}
}

// teardownContext bounds one step of a real test's teardown, outliving the test's own
// context: a step that stalls is said, and the steps after it still run.
func teardownContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()

	return context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
}
