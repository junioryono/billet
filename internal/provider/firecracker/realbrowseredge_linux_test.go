//go:build linux

package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

// A BROWSER SESSION IN A REAL FIRECRACKER GUEST, REACHED THROUGH THE EDGE AS AN
// APPLICATION AND ITS END USER REACH IT (#1022). Playwright connects over the edge's CDP
// route with an application's key, loads a page from the network and focuses a form's
// field, which a person fills through the edge's live view, opened with an input token in
// its subprotocols; the view is held open for several minutes while it streams the
// session's screencast, and the session is destroyed and found gone.
//
// The edge is billet's own (edge.New, its CDP and live-view routes), in front of the
// provider's dial of the guest's vsock, which is where a node's relay stream reaches the
// engine. The control plane, the node wire and the relay channel between them are not in
// this test: internal/e2e drives those over the simulated backend. It runs nothing of a
// node's own (no recovery, no sweep and no egress reconciliation, which on a host a
// production node shares would take that node's guests' rules for its own) and touches
// only its own guests.
//
// It skips as TestRealFirecrackerRunsABrowserSession does, and without
// BILLET_TEST_PLAYWRIGHT, a directory whose node_modules holds playwright-core, beside
// which testdata/drive.mjs is run. BILLET_TEST_VIEW_HOLD is how long the view is held
// (default 3m), and the test refuses to begin unless its deadline leaves the hold and
// fifty minutes beside it (the golden's build and capture, the restore and its proof, the
// drive and the teardown, each at its own bound), so no timeout's panic skips its cleanup.
func TestRealFirecrackerBrowserSessionThroughTheEdge(t *testing.T) {
	env, pool, ok := requireRealBrowserHost(t)
	if !ok {
		return
	}

	modules := os.Getenv("BILLET_TEST_PLAYWRIGHT")
	if modules == "" {
		t.Skip("set BILLET_TEST_PLAYWRIGHT to a directory whose node_modules holds playwright-core to run this")
	}

	hold := 3 * time.Minute
	if raw := os.Getenv("BILLET_TEST_VIEW_HOLD"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > 30*time.Minute {
			t.Fatalf("BILLET_TEST_VIEW_HOLD=%q is not a duration from 1s to 30m", raw)
		}

		hold = d
	}

	// THE WHOLE RUN WITHIN THE TEST'S DEADLINE, its cleanup included, before the host is
	// touched: a test binary's timeout panics past every cleanup.
	deadline, bounded := t.Deadline()
	if !bounded || time.Until(deadline) < hold+50*time.Minute {
		t.Fatalf("the test's deadline leaves %s (bounded %t), and a hold of %s needs %s: set -test.timeout",
			time.Until(deadline).Round(time.Second), bounded, hold, hold+50*time.Minute)
	}

	// AND ALL ITS WORK ENDS TWENTY MINUTES BEFORE IT, the golden's build and the restore
	// included, for the teardown, whose steps outlive the work, each within its own three
	// minutes: the session settled and settled again, the builder, the golden's disk, the
	// edge's join and the tables put back.
	driveBy := deadline.Add(-20 * time.Minute)

	work, stopWork := context.WithDeadline(t.Context(), driveBy)
	t.Cleanup(stopWork)

	driver := playwrightDriver(t, modules)

	p, snapshot, evidence := newRealBrowserGolden(work, t, env, pool, "selftest-edge-")

	began := time.Now()
	sess := restoreRealSession(work, t, p, env, snapshot, evidence)

	chosen := guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1,
	}

	var started guestbrowser.Started

	realEngineCall(work, t, p, sess.name, sess.session, func(conn net.Conn) error {
		var err error
		started, err = guestbrowser.StartLearning(work, conn, chosen, nil, 0)

		return err
	})

	ready := time.Now()

	t.Logf("the session's browser %s answered %s after its launch began", started.Product,
		ready.Sub(began).Round(time.Millisecond))

	// THE EDGE, BILLET'S OWN, in front of the guest's vsock, with a key and a token drawn
	// for this run alone.
	key, err := webauth.NewToken(webauth.ApplicationKeyPrefix)
	if err != nil {
		t.Fatal(err)
	}

	token, err := webauth.NewToken(webauth.LiveViewTokenPrefix)
	if err != nil {
		t.Fatal(err)
	}

	life, end := context.WithCancel(t.Context())
	t.Cleanup(end)

	src := &realStreams{t: t, p: p, name: sess.name, session: sess.session, life: life, tokenHash: token.Hash()}

	srv, err := edge.New(t.Context(), edge.Options{Origin: "http://127.0.0.1", Lifetime: time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: noSessions{},
		GitHub: noGitHub{}, API: http.NotFoundHandler(), Schema: []byte(`{}`), Now: time.Now,
		Log: slog.Default(), Applications: &edge.ApplicationOptions{Store: oneKey{hash: key.Hash()}},
		Browsers: src, Views: src, ViewBandwidth: 4 << 20})
	if err != nil {
		t.Fatalf("edge.New: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())

	// THE EDGE'S STREAMS ARE JOINED BEFORE THE SESSION IS DESTROYED, on every way out: a
	// hijacked connection is no request the server's Close waits for, and a join that ran
	// out of time is said.
	var viewers []func()

	closeEdge := sync.OnceValue(func() error {
		for _, closeViewer := range viewers {
			closeViewer()
		}

		end()

		joined, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		// THE SERVER'S CLOSE WAITS FOR ITS OPEN REQUESTS, within the join's minute.
		closed := make(chan struct{})

		go func() {
			defer close(closed)

			ts.Close()
		}()

		select {
		case <-closed:
		case <-joined.Done():
		}

		srv.WaitAttaches(joined)

		if joined.Err() != nil {
			return errors.New("the edge's server and streams were not let go of within a minute")
		}

		return nil
	})

	t.Cleanup(func() {
		if err := closeEdge(); err != nil {
			t.Error(err)
		}
	})

	route := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser/sessions/" + sess.session

	// PLAYWRIGHT, as an application drives a session: its steps read as they print.
	typed := "a person signing in, " + sess.session[:8]

	// ONE DEADLINE FOR THE WHOLE DRIVE, early enough for the teardown after it.
	by := time.Now().Add(hold + 5*time.Minute)
	if by.After(driveBy) {
		by = driveBy
	}

	driving, stopDriving := context.WithDeadline(work, by)
	t.Cleanup(stopDriving)

	cmd := exec.CommandContext(driving, "node", driver.script, route+"/cdp", typed,
		strconv.FormatInt(hold.Milliseconds(), 10))
	cmd.Dir = filepath.Dir(driver.script)
	// THE KEY IN AN ENVIRONMENT BUILT FROM NOTHING, never argv, beside no setting of the
	// test's own that could have Node report its environment.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + driver.home, "TMPDIR=" + driver.home,
		"BILLET_APPLICATION_KEY=" + key.Reveal()}
	// AS AN ACCOUNT OF NO PRIVILEGE, never as the root the test runs as: what it imports
	// is an installation outside billet's tree. It is killed when the drive ends, by the
	// process handle Go holds, never by a number another process could have taken since,
	// and its pipes are let go of soon after, so nothing it started holds the test.
	//
	// AND AS THE FIRST PROCESS OF A PID NAMESPACE OF ITS OWN (#1257): when it ends, the
	// kernel ends every process in the namespace, so a helper Playwright starts cannot
	// outlive it; and it ends with the test's own process if that goes first.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: driver.uid, Gid: driver.gid},
		Cloneflags: syscall.CLONE_NEWPID,
		Pdeathsig:  syscall.SIGKILL,
	}
	cmd.WaitDelay = 10 * time.Second

	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stderr = stderr

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	// THE DRIVER WAITS AT THE HOLD'S END until this says go on.
	goOn, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	steps := make(chan driveStep, 8)

	var (
		readers sync.WaitGroup
		scanErr error
	)

	readers.Go(func() {
		defer close(steps)

		sc := bufio.NewScanner(out)

		defer func() { scanErr = sc.Err() }()

		for sc.Scan() {
			var s driveStep
			if json.Unmarshal(sc.Bytes(), &s) != nil {
				continue
			}

			select {
			case steps <- s:
			case <-driving.Done():
				return
			}
		}
	})

	since := time.Now()

	if err := cmd.Start(); err != nil {
		t.Fatalf("start Playwright: %v", err)
	}

	// REAPED EXACTLY ONCE, on every way out: a failure ends the drive, and its stdout's
	// reader is joined before the session is destroyed.
	var (
		waitOnce sync.Once
		waited   error
	)

	// REAPED ONCE: Wait ends with the driver, or its context's end kills it, and then the
	// reader is joined.
	reap := func() {
		waitOnce.Do(func() {
			waited = cmd.Wait()
			readers.Wait()
		})
	}

	t.Cleanup(func() {
		stopDriving()
		reap()
	})

	step := func(want string) driveStep {
		t.Helper()

		select {
		case s, ok := <-steps:
			if !ok || s.Step != want {
				stopDriving()
				reap()

				t.Fatalf("Playwright's next step is %q (%t), want %s; it said: %s",
					childSaid(s.Step+" "+s.detail(), key.Reveal(), token.Reveal()), ok, want,
					childSaid(stderr.String(), key.Reveal(), token.Reveal()))
			}

			t.Logf("Playwright %s at %s: %s", s.Step, time.Since(since).Round(time.Millisecond),
				childSaid(s.detail(), key.Reveal(), token.Reveal()))

			return s
		case <-driving.Done():
			t.Fatalf("Playwright never reached %s", want)
		}

		return driveStep{}
	}

	connected := step("connected")
	connectedAt := time.Now()

	if loaded := step("loaded"); !strings.Contains(loaded.Title, "Example") {
		t.Errorf("the page from the network titled itself %q", childSaid(loaded.Title, key.Reveal(), token.Reveal()))
	}

	step("focused")

	// THE VIEWER, as an end user's page opens it: the token in its subprotocols alone.
	viewer, resp, err := websocket.DialOffering(driving, route+"/view",
		[]string{api.LiveViewSubprotocol, api.LiveViewTokenProtocol + token.Reveal()}, api.LiveViewSubprotocol, nil, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("open the live view: %v", err)
	}
	watch := newRealViewer(viewer)

	// THE VIEW ENDS WITH THE DRIVE, so nothing read from it outlasts the drive's deadline.
	stopViewing := context.AfterFunc(driving, func() { _ = viewer.Close() })
	t.Cleanup(func() { stopViewing() })

	viewers = append(viewers, func() {
		_ = viewer.Close()
		<-watch.stopped
	})

	// THE TEXT TYPED INTO THE FIELD THE PAGE FOCUSED, on the document a frame showed.
	meta := watch.awaitFrame(t)

	text, err := json.Marshal(map[string]any{"page": meta.Page, "doc": meta.Doc, "text": typed})
	if err != nil {
		t.Fatal(err)
	}

	written := time.Now()

	if _, err := viewer.Write(liveFrame('x', text)); err != nil {
		t.Fatalf("type through the view: %v", err)
	}

	step("typed")

	t.Logf("the text written through the view was in the page's field %s later",
		time.Since(written).Round(time.Millisecond))

	heldFrom := time.Now()
	framesBefore, bytesBefore := watch.counts()

	step("held")

	frames, bytesSeen := watch.counts()
	held := time.Since(heldFrom)

	t.Logf("the view streamed %d frames, %d KiB, over %s held (%.1f frames a second)", frames-framesBefore,
		(bytesSeen-bytesBefore)>>10, held.Round(time.Second), float64(frames-framesBefore)/held.Seconds())

	if held < hold-time.Second {
		t.Errorf("the view was held %s by this test's clock, short of %s", held.Round(time.Second), hold)
	}

	if frames == framesBefore {
		t.Errorf("the view held %s streamed no frame", hold)
	}

	// AT THE HOLD'S END THE PAGE IS A NEW DOCUMENT, red, and a frame of it must come
	// through the same viewer, showing it. The documents seen are taken before the driver
	// is told to go on, so none of the next is among them; a frame names its document, so
	// one of a page before, however late it is read, is not it.
	seen := watch.docsSeen()

	if _, err := io.WriteString(goOn, "go\n"); err != nil {
		t.Fatalf("tell the driver to go on: %v", err)
	}

	step("changed")

	if err := watch.awaitRedDocBeside(seen, time.Minute); err != nil {
		t.Errorf("no frame of the page's next document showed it through the view held %s: %v (it ended: %v)",
			hold, err, watch.ended())
	}

	// THE DRIVER ENDS BY ITSELF within the drive's deadline: what it wrote is read to its
	// end before it is reaped, so a step past its last is seen, and its own exit status is
	// the one read.
	select {
	case s, more := <-steps:
		if more {
			t.Errorf("the driver went on past its last step: %s",
				childSaid(s.Step+" "+s.detail(), key.Reveal(), token.Reveal()))
		}
	case <-driving.Done():
		t.Error("the driver did not end within its drive")
	}

	reap()

	if scanErr != nil {
		t.Errorf("read what the driver wrote: %v", scanErr)
	}

	if err := waited; err != nil {
		t.Errorf("Playwright ended: %v; it said: %s", err, childSaid(stderr.String(), key.Reveal(), token.Reveal()))
	}

	t.Logf("from the launch to Playwright connected over the edge: %s (its own connection %s)",
		connectedAt.Sub(began).Round(time.Millisecond), time.Duration(connected.MS)*time.Millisecond)

	// THE EDGE LETS GO BEFORE THE SESSION IS DESTROYED, so no handler is ended by the guest
	// going.
	if err := closeEdge(); err != nil {
		t.Error(err)
	}

	// DESTROYED, AND GONE.
	sess.destroy(t, p)
}

// cappedBuffer keeps the first limit bytes written to it, and takes the rest without
// keeping them.
type cappedBuffer struct {
	mu    sync.Mutex
	b     []byte
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if room := c.limit - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return string(c.b)
}

// childSaid is at most 2 KiB of what a child process wrote, with every secret in it cut.
func childSaid(said string, secrets ...string) string {
	for _, secret := range secrets {
		said = strings.ReplaceAll(said, secret, "[redacted]")
	}

	if len(said) > 2048 {
		said = said[:2048] + "…"
	}

	return said
}

// nobody is the account the driver runs as: no privilege, and no file of its own.
const nobody = 65534

// playwrightRun is where the driver runs: its script, beside a link to the installation's
// node_modules, in a directory the driver's account reads and cannot write, and a home of
// its own the account writes, both removed at the test's end.
type playwrightRun struct {
	script, home string
	uid, gid     uint32
}

// playwrightDriver is testdata/drive.mjs written beside a link to modules' node_modules,
// so Node resolves playwright-core from there: checked before the host is touched.
func playwrightDriver(t *testing.T, modules string) playwrightRun {
	t.Helper()

	script, err := os.ReadFile(filepath.Join("testdata", "drive.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	abs, err := filepath.Abs(modules)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(abs, "node_modules", "playwright-core", "package.json")); err != nil {
		t.Fatalf("BILLET_TEST_PLAYWRIGHT=%s holds no node_modules/playwright-core: %v", modules, err)
	}

	dir, err := os.MkdirTemp("", "billet-drive-") //nolint:usetesting // t.TempDir's parent is the test's alone, which the driver's account could not pass
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	home := filepath.Join(dir, "home")

	for _, step := range []error{
		os.Chmod(dir, 0o755),
		os.Symlink(filepath.Join(abs, "node_modules"), filepath.Join(dir, "node_modules")),
		os.WriteFile(filepath.Join(dir, "drive.mjs"), script, 0o644),
		os.Chmod(filepath.Join(dir, "drive.mjs"), 0o644),
		os.Mkdir(home, 0o700),
		os.Chown(home, nobody, nobody),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}

	// AS THE DRIVER'S ACCOUNT, BEFORE THE HOST IS TOUCHED, within a minute: Node reads the
	// script's directory and imports playwright-core through it, as the drive will.
	checking, stopChecking := context.WithTimeout(t.Context(), time.Minute)
	defer stopChecking()

	check := exec.CommandContext(checking, "node", "--input-type=module", "-e", `await import("playwright-core")`)
	check.Dir = dir
	check.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home}
	check.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody}}
	check.WaitDelay = 5 * time.Second

	said := &cappedBuffer{limit: 16 << 10}
	check.Stdout, check.Stderr = said, said

	if err := check.Run(); err != nil {
		t.Fatalf("the driver's account cannot import playwright-core from %s: %v: %s", dir, err,
			childSaid(said.String()))
	}

	return playwrightRun{script: filepath.Join(dir, "drive.mjs"), home: home, uid: nobody, gid: nobody}
}

// driveStep is one line Playwright's script prints.
type driveStep struct {
	Step    string `json:"step"`
	MS      int64  `json:"ms"`
	Title   string `json:"title"`
	Version string `json:"version"`
	Seconds int    `json:"seconds"`
}

func (s driveStep) detail() string {
	parts := []string{}
	if s.MS != 0 {
		parts = append(parts, (time.Duration(s.MS) * time.Millisecond).String())
	}

	if s.Title != "" {
		parts = append(parts, "title "+s.Title)
	}

	if s.Version != "" {
		parts = append(parts, s.Version)
	}

	return strings.Join(parts, ", ")
}

// realStreams is the edge's source of one real session's streams: its CDP and its live
// view, each the provider's dial of the guest's vsock on the engine's port, and one input
// token, which stands.
type realStreams struct {
	t             *testing.T
	p             *Provider
	name, session string
	life          context.Context
	tokenHash     string
}

func (r *realStreams) OpenCDP(ctx context.Context, _ *webauth.Grant, id string) (*edge.CDPStream, *api.Refusal) {
	stream, refused := r.dial(ctx, id, guestbrowser.CDPPort)
	if refused != nil {
		return nil, refused
	}

	return &edge.CDPStream{Stream: stream, Life: r.life, End: func() {}, Abort: func() { _ = stream.Close() }}, nil
}

func (r *realStreams) ResolveView(_ context.Context, id, hash string) (edge.ViewRef, *api.Refusal) {
	if id != r.session || hash != r.tokenHash {
		return edge.ViewRef{}, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
			Message: "no such live view"}
	}

	return edge.ViewRef{SessionID: r.session, ApplicationID: "a1", KeyID: "k1", ViewID: "v1", Input: true,
		OpensUntil: time.Now().Add(time.Hour)}, nil
}

func (r *realStreams) OpenView(ctx context.Context, ref edge.ViewRef) (*edge.ViewStream, *api.Refusal) {
	stream, refused := r.dial(ctx, ref.SessionID, guestbrowser.InputPort)
	if refused != nil {
		return nil, refused
	}

	return &edge.ViewStream{Stream: stream, Life: r.life, End: func() {}, Abort: func() { _ = stream.Close() }}, nil
}

func (r *realStreams) Now() time.Time { return time.Now() }

// EmbedOrigins frames the one session's viewer page nowhere: this test opens its view
// directly.
func (r *realStreams) EmbedOrigins(context.Context, string) ([]string, error) {
	return []string{}, nil
}

func (r *realStreams) dial(ctx context.Context, id string, port int) (io.ReadWriteCloser, *api.Refusal) {
	if id != r.session {
		return nil, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound, Message: "no such session"}
	}

	stream, err := r.p.DialBrowser(ctx, r.name, r.session, port)
	if err != nil {
		r.t.Logf("dial the guest's port %d: %v", port, err)

		return nil, &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
			Message: "the guest did not answer"}
	}

	return stream, nil
}

func (r *realStreams) ViewsRevokedSince(context.Context, time.Time, string, int) ([]edge.EndedSession, error) {
	return nil, nil
}

func (r *realStreams) ViewsStanding(_ context.Context, ids []string, _ time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}

	return out, nil
}

// oneKey is an application's one key, carrying browser:sessions, which stands.
type oneKey struct{ hash string }

func (k oneKey) ByHash(_ context.Context, hash string) (edge.ApplicationKey, error) {
	if hash != k.hash {
		return edge.ApplicationKey{}, edge.ErrNoApplicationKey
	}

	return edge.ApplicationKey{ID: "k1", ApplicationID: "a1", ApplicationName: "real", CreatedAt: time.Unix(1, 0),
		Scopes: []string{webauth.ScopeBrowserSessions}}, nil
}

func (k oneKey) ByIDs(ctx context.Context, _ []string) ([]edge.ApplicationKey, error) {
	key, err := k.ByHash(ctx, k.hash)

	return []edge.ApplicationKey{key}, err
}

func (oneKey) EndedSince(context.Context, time.Time, string, int) ([]edge.EndedSession, error) {
	return nil, nil
}

func (oneKey) Touch(context.Context, string, time.Time) error { return nil }

// noSessions and noGitHub are an edge's sign-in, which the test never reaches: a method
// called on either panics, which says so.
type noSessions struct{ edge.SessionStore }

type noGitHub struct{ edge.GitHub }

// realViewer reads a live view's frames, counting the screencast's, and keeps the latest
// frame's metadata.
type realViewer struct {
	mu     sync.Mutex
	frames int
	bytes  int
	meta   *frameMeta
	got    chan struct{}
	// more is closed and replaced at each frame counted, and docs is every document a
	// frame named; err is why the reading ended, and stopped is closed then.
	more    chan struct{}
	docs    map[uint64]bool
	latest  []byte
	done    bool
	err     error
	stopped chan struct{}
}

// frameMeta is what a screencast frame says of the document it shows.
type frameMeta struct {
	Page string `json:"page"`
	Doc  uint64 `json:"doc"`
}

func newRealViewer(r io.Reader) *realViewer {
	v := &realViewer{got: make(chan struct{}), more: make(chan struct{}), docs: map[uint64]bool{},
		stopped: make(chan struct{})}

	go func() {
		defer close(v.stopped)

		err := v.read(r)

		v.mu.Lock()
		v.done, v.err = true, err
		v.mu.Unlock()
	}()

	return v
}

// read counts the screencast's frames until the view ends: each one holding its metadata
// and a JPEG, which begins with its SOI marker.
func (v *realViewer) read(r io.Reader) error {
	for {
		var head [5]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return err
		}

		body := make([]byte, binary.BigEndian.Uint32(head[1:]))
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}

		if head[0] != 'f' || len(body) < 4 {
			continue
		}

		n := binary.BigEndian.Uint32(body[:4])
		if int64(n) > int64(len(body)-4) {
			continue
		}

		var m frameMeta
		if json.Unmarshal(body[4:4+n], &m) != nil {
			continue
		}

		picture := body[4+n:]
		if len(picture) < 3 || picture[0] != 0xff || picture[1] != 0xd8 {
			continue
		}

		v.mu.Lock()
		first := v.meta == nil
		v.frames++
		v.bytes += len(body)
		v.meta = &m
		v.docs[m.Doc] = true
		v.latest = picture
		close(v.more)
		v.more = make(chan struct{})
		v.mu.Unlock()

		if first {
			close(v.got)
		}
	}
}

// docsSeen is every document a frame named so far.
func (v *realViewer) docsSeen() map[uint64]bool {
	v.mu.Lock()
	defer v.mu.Unlock()

	seen := make(map[uint64]bool, len(v.docs))
	for doc := range v.docs {
		seen[doc] = true
	}

	return seen
}

// awaitRedDocBeside waits, within d, for the latest frame to be of a document not in seen
// and to show red, asking again at each frame, so a paint of the document before its red
// one does not decide it.
func (v *realViewer) awaitRedDocBeside(seen map[uint64]bool, d time.Duration) error {
	deadline := time.After(d)
	last := errors.New("no frame of a new document came")

	for {
		v.mu.Lock()
		doc, picture, more := v.meta.Doc, v.latest, v.more
		v.mu.Unlock()

		if !seen[doc] {
			if last = showsRed(picture); last == nil {
				return nil
			}
		}

		select {
		case <-more:
		case <-deadline:
			return last
		}
	}
}

// showsRed decodes a frame's JPEG and says whether the middle of its lower half is the
// red the driver's last page is painted, as a decoder of JPEG reads it.
func showsRed(picture []byte) error {
	// NO LARGER THAN THE ENGINE CASTS, read before a pixel is decoded.
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(picture))
	if err != nil {
		return fmt.Errorf("read the frame's size: %w", err)
	}

	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 {
		return fmt.Errorf("the frame is %dx%d", cfg.Width, cfg.Height)
	}

	img, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		return fmt.Errorf("decode the frame: %w", err)
	}

	b := img.Bounds()

	r, g, bl, _ := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()*3/4).RGBA()
	if r>>8 < 150 || g>>8 > 80 || bl>>8 > 80 {
		return fmt.Errorf("its pixel is %d,%d,%d", r>>8, g>>8, bl>>8)
	}

	return nil
}

// ended is why the view's reading ended, or nil while it reads.
func (v *realViewer) ended() error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if !v.done {
		return nil
	}

	return v.err
}

func (v *realViewer) awaitFrame(t *testing.T) frameMeta {
	t.Helper()

	select {
	case <-v.got:
	case <-time.After(time.Minute):
		t.Fatal("the view streamed no frame in a minute")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	return *v.meta
}

func (v *realViewer) counts() (frames, size int) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.frames, v.bytes
}

// liveFrame is one live-view frame of kind and payload.
func liveFrame(kind byte, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], uint32(len(payload)))
	copy(b[5:], payload)

	return b
}
