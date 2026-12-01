package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// A BROWSER SESSION'S STREAMS REACH ITS ENGINE'S PORTS AND NOTHING ELSE (#1022): CDP, the
// view and the view with input, each on the port ADR-042 gives it, only for a compute the
// ledger charges here as a browser session; a workspace's, a golden build's and a job's are
// not one, a ledger that cannot say is could-not-tell, and the engine's control port is
// reached by no stream.
func TestABrowserSessionsStreamsReachItsEnginesPortsAndNothingElse(t *testing.T) {
	t.Parallel()

	session := strings.Repeat("a", workspace.IDLength)
	kinds := []nodeapi.StreamKind{nodeapi.StreamBrowserCDP, nodeapi.StreamBrowserView, nodeapi.StreamBrowserInput}

	a, host := newAllocatorWithHost(t)
	p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{session: workspace.KindBrowserSession}},
		host, &fakeJIT{setID: 7}, p, nil)

	for _, kind := range kinds {
		stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: kind, Compute: session})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}

		_ = stream.Close()
	}

	name := provider.InstanceName(session)
	want := []string{
		fmt.Sprintf("guest %s:%d", name, guestbrowser.CDPPort),
		fmt.Sprintf("guest %s:%d", name, guestbrowser.ViewPort),
		fmt.Sprintf("guest %s:%d", name, guestbrowser.InputPort),
	}

	if !slices.Equal(p.dials, want) {
		t.Errorf("the provider was asked %v, want %v", p.dials, want)
	}

	for _, port := range []string{fmt.Sprint(guestbrowser.ControlPort)} {
		for _, d := range p.dials {
			if strings.HasSuffix(d, ":"+port) {
				t.Errorf("a stream reached the engine's control port: %s", d)
			}
		}
	}

	for name, tc := range map[string]struct {
		open map[string]workspace.Kind
		err  error
		want string
	}{
		"a workspace":             {open: map[string]workspace.Kind{session: workspace.KindWorkspace}, want: nodeapi.StreamNotFound},
		"a golden build":          {open: map[string]workspace.Kind{session: workspace.KindGoldenBuild}, want: nodeapi.StreamNotFound},
		"a job's lease":           {open: map[string]workspace.Kind{}, want: nodeapi.StreamNotFound},
		"a ledger that can't say": {err: errors.New("no answer"), want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
			r := New(workspaceLedger{Allocator: a, open: tc.open, err: tc.err}, host, &fakeJIT{setID: 7}, p, nil)

			for _, kind := range kinds {
				_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: kind, Compute: session})
				if got := refusalCode(t, err); got != tc.want {
					t.Errorf("%s: refused %s, want %s", kind, got, tc.want)
				}
			}

			if len(p.dials) != 0 {
				t.Errorf("the guest was dialled anyway: %v", p.dials)
			}
		})
	}
}

// A BROWSER SESSION'S STREAM BEFORE ITS FORK IS PROVED IS NOT A NO (#938): the provider's
// refusal of every port but the hold's until the fork is released is answered as not running
// yet, asked again later, and nothing it said crosses.
func TestABrowserStreamBeforeItsForkIsProvedIsNotRunningYet(t *testing.T) {
	t.Parallel()

	session := strings.Repeat("a", workspace.IDLength)

	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"not proved yet":      {err: fmt.Errorf("/srv/jail: %w", provider.ErrWorkspaceNotRunning), want: nodeapi.StreamNotRunning},
		"no engine listening": {err: fmt.Errorf("/srv/jail: %w", provider.ErrNoGuestListener), want: nodeapi.StreamNoListener},
		"anything else":       {err: errors.New("/srv/jail/vsock.sock: refused"), want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, err: tc.err}
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{session: workspace.KindBrowserSession}},
				host, &fakeJIT{setID: 7}, p, nil)

			_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserCDP, Compute: session})
			if got := refusalCode(t, err); got != tc.want || strings.Contains(err.Error(), "/srv") {
				t.Errorf("refused %s (%v), want %s quoting nothing of the provider's", got, err, tc.want)
			}
		})
	}
}

// fakeEngine is a session's guest engine as a node reaches it: the real control protocol's
// guest half (guestbrowser.ServeControl) over a pipe, driving these Browsers.
type fakeEngine struct {
	mu      sync.Mutex
	report  guestbrowser.Report
	started []guestbrowser.Identity
	learns  []bool
	stopped []string
	// startErr refuses every start.
	startErr error
}

func (e *fakeEngine) Start(_ context.Context, id guestbrowser.Identity, learn bool, _ io.Reader) (
	guestbrowser.Started, error,
) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.started = append(e.started, id)
	e.learns = append(e.learns, learn)

	if e.startErr != nil {
		return guestbrowser.Started{}, e.startErr
	}

	// THE GUEST'S OWN FIELDS, as a page would read them.
	if learn {
		guest := aWholeIdentity()
		id.Chrome, id.UserAgent, id.CPUs, id.DeviceMemory, id.WebGLRenderer, id.Fonts =
			guest.Chrome, guest.UserAgent, guest.CPUs, guest.DeviceMemory, guest.WebGLRenderer, guest.Fonts
	}

	launch := strings.Repeat("9", 32)
	e.report = guestbrowser.Report{State: guestbrowser.StateRunning, Launch: launch}

	return guestbrowser.Started{Product: "Chrome/" + id.Chrome, Launch: launch, Identity: id}, nil
}

func (e *fakeEngine) Stop(_ context.Context, launch string, _ bool) (*guestbrowser.Saved, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.stopped = append(e.stopped, launch)
	e.report = guestbrowser.Report{State: guestbrowser.StateIdle}

	return nil, nil
}

func (e *fakeEngine) Status() guestbrowser.Report {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.report.State == "" {
		return guestbrowser.Report{State: guestbrowser.StateIdle}
	}

	return e.report
}

// pipeListener hands ServeControl the guest's ends of the pipes a dial makes.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })

	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "engine", Net: "unix"} }

// browsingHost is a backend that runs browser sessions: it records each launch, and its
// guests' control port is a fakeEngine's, which answers only once listening says so.
type browsingHost struct {
	*fakeProvider

	mu        sync.Mutex
	launched  []provider.Spec
	launchErr error
	ready     error
	listener  *pipeListener
	engine    *fakeEngine
	// silentDials is how many dials of the control port find nothing listening first.
	silentDials int
	dialed      []int
}

func newBrowsingHost(t *testing.T, engine *fakeEngine) *browsingHost {
	t.Helper()

	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	served := make(chan struct{})

	go func() {
		defer close(served)

		_ = guestbrowser.ServeControl(t.Context(), l, engine, slog.New(slog.DiscardHandler)) //nolint:errcheck // it ends with the test, and its answers are what the test reads
	}()

	t.Cleanup(func() {
		_ = l.Close()
		<-served
	})

	return &browsingHost{
		fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
		listener:     l, engine: engine,
	}
}

func (h *browsingHost) BrowserReady(context.Context) error { return h.ready }

func (h *browsingHost) LaunchBrowser(_ context.Context, spec provider.Spec, _ string, _ provider.SnapshotEvidence,
) (*provider.Instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.launched = append(h.launched, spec)

	if h.launchErr != nil {
		return nil, h.launchErr
	}

	inst := &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}
	h.live[spec.Name] = inst

	return inst, nil
}

func (h *browsingHost) DialGuest(ctx context.Context, _ string, port int) (io.ReadWriteCloser, error) {
	h.mu.Lock()
	h.dialed = append(h.dialed, port)

	silent := h.silentDials > 0
	if silent {
		h.silentDials--
	}
	h.mu.Unlock()

	if port != guestbrowser.ControlPort {
		return nil, fmt.Errorf("dialled port %d, which is no control port", port)
	}

	if silent {
		return nil, fmt.Errorf("nothing yet: %w", provider.ErrNoGuestListener)
	}

	node, guest := net.Pipe()

	select {
	case h.listener.conns <- guest:
		return node, nil
	case <-ctx.Done():
		_ = node.Close()
		_ = guest.Close()

		return nil, ctx.Err()
	}
}

// aWholeIdentity is an identity every check passes, as a context would pin it.
func aWholeIdentity() guestbrowser.Identity {
	return guestbrowser.Identity{
		Chrome: "158.0.8127.88", UserAgent: "Mozilla/5.0 (X11; Linux x86_64) Chrome/158.0.0.0 Safari/537.36",
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1, Device: guestbrowser.DeviceDesktop, Mode: guestbrowser.ModeHeadful,
		Rendering: guestbrowser.RenderingSoftware, CPUs: 2, DeviceMemory: 4, WebGLRenderer: "ANGLE (SwiftShader)",
		Fonts: "sha256:" + strings.Repeat("ab", 32),
	}
}

// aBrowserLaunch is a browser session's launch that learns, its egress said open.
func aBrowserLaunch(t *testing.T) nodeapi.WorkspaceCommand {
	t.Helper()

	chosen, err := json.Marshal(aWholeIdentity().Chosen())
	if err != nil {
		t.Fatal(err)
	}

	return nodeapi.WorkspaceCommand{
		Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Image: "golden", VCPU: 2, Memory: config.GiB, Snapshot: "gold-1", Golden: &nodeapi.SnapshotEvidence{},
		Browser: &nodeapi.BrowserStart{Session: strings.Repeat("c", workspace.IDLength), Identity: string(chosen),
			Learn: true, Open: true},
	}
}

func browsingRunner(t *testing.T, host *browsingHost) *Runner {
	t.Helper()

	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)
}

// A BROWSER SESSION IS A RESTORE IN A NAMESPACE OF ITS OWN WITH ITS ENGINE STARTED (#1022):
// the backend is asked for a browser workload naming the session as its namespace, with no
// volume and no preview port and its egress as the command said (open is said, never
// inferred); the engine is reached on its control port once it listens and asked to learn,
// and the answer carries the identity it verified, the guest's fields its own.
func TestABrowserSessionIsARestoreWithItsEngineStarted(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{}
	host := newBrowsingHost(t, engine)
	host.silentDials = 2
	r := browsingRunner(t, host)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
	if !res.OK || res.Workspace.Browser == nil {
		t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
	}

	spec := host.launched[0]
	session := strings.Repeat("c", workspace.IDLength)

	switch {
	case spec.Workload != provider.WorkloadBrowser || spec.Browser == nil || spec.Browser.SessionID != session:
		t.Errorf("the backend was asked for %s of %+v, want a browser session %s", spec.Workload, spec.Browser, session)
	case spec.Workspace == nil || spec.Workspace.WorkspaceID != session || spec.Workspace.Volume != "" ||
		len(spec.Workspace.PreviewPorts) != 0:
		t.Errorf("the session's namespace is %+v, want its own with no volume and no port", spec.Workspace)
	case spec.Egress == nil || spec.Egress.Listed():
		t.Errorf("an open session's egress is not watched: %+v", spec.Egress)
	case spec.Trust != provider.TrustTrusted:
		t.Errorf("the session runs %s, want trusted", spec.Trust)
	}

	if err := provider.CheckBrowser(spec); err != nil {
		t.Errorf("the spec is not a browser session's: %v", err)
	}

	if !slices.Equal(engine.learns, []bool{true}) || engine.started[0].Chrome != "" {
		t.Errorf("the engine was asked %v with %+v, want one start that learns, sent no guest field",
			engine.learns, engine.started)
	}

	if !slices.Equal(host.dialed, []int{guestbrowser.ControlPort, guestbrowser.ControlPort,
		guestbrowser.ControlPort, guestbrowser.ControlPort}) {
		t.Errorf("the engine was dialled on %v, want the control port until it listened, then a status and a start",
			host.dialed)
	}

	got, err := guestbrowser.DecodeIdentity([]byte(res.Workspace.Browser.Identity))
	if err != nil || !guestbrowser.SameChoices(got, aWholeIdentity()) || got.Chrome != aWholeIdentity().Chrome {
		t.Errorf("the session's identity is %+v (%v), want the choices with the guest's fields", got, err)
	}

	if res.Workspace.Browser.Product != "Chrome/158.0.8127.88" || res.Workspace.Browser.Launch == "" {
		t.Errorf("the session started %+v", res.Workspace.Browser)
	}
}

// A LAUNCH ASKED AGAIN STARTS ITS BROWSER AFRESH: one an earlier start left running is ended
// first, so the answer is of one launch the node started and knows the identity of.
func TestABrowserLaunchAskedAgainStartsItsBrowserAfresh(t *testing.T) {
	t.Parallel()

	earlier := strings.Repeat("1", 32)
	engine := &fakeEngine{report: guestbrowser.Report{State: guestbrowser.StateRunning, Launch: earlier}}
	host := newBrowsingHost(t, engine)
	r := browsingRunner(t, host)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
	if !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	if !slices.Equal(engine.stopped, []string{earlier}) || len(engine.started) != 1 {
		t.Errorf("the engine stopped %v and started %d, want the earlier launch ended and one started",
			engine.stopped, len(engine.started))
	}
}

// A START THE ENGINE WILL NEVER TAKE ENDS THE FORK, and says nothing started only once the
// fork is proved gone; one it may take later is asked again, its fork left as it is.
func TestABrowserWhoseEngineWillNeverStartEndsItsFork(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err            error
		ended          bool
		nothingStarted bool
	}{
		"an engine that cannot learn": {err: guestbrowser.ErrRequestInvalid, ended: true, nothingStarted: true},
		"an identity it cannot apply": {err: &guestbrowser.Error{Code: guestbrowser.CodeIdentityMismatch, Field: "cpus"},
			ended: true, nothingStarted: true},
		"no Chrome in the image": {err: guestbrowser.ErrChromeAbsent, ended: true, nothingStarted: true},
		"a busy engine":          {err: guestbrowser.ErrBusy},
		"a failure of its own":   {err: guestbrowser.ErrInternal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := &fakeEngine{startErr: tc.err}
			host := newBrowsingHost(t, engine)
			r := browsingRunner(t, host)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
			if res.OK {
				t.Fatal("a refused start answered OK")
			}

			ended := len(host.destroyed) == 1
			if ended != tc.ended || res.Workspace.NothingStarted != tc.nothingStarted {
				t.Errorf("destroyed %v and answered nothing started %t, want ended %t and %t", host.destroyed,
					res.Workspace.NothingStarted, tc.ended, tc.nothingStarted)
			}
		})
	}
}

// A BROWSER LAUNCH THAT CANNOT BE WHAT IT SAYS STARTS NOTHING: no session, an identity the
// engine would refuse, egress neither a list nor said open, a list with a preview port, or
// no golden; each refused before the backend is asked, and answered nothing started only
// where nothing is there.
func TestABrowserLaunchThatIsNotOneStartsNothing(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*nodeapi.WorkspaceCommand){
		"no session":               func(c *nodeapi.WorkspaceCommand) { c.Browser.Session = "../x" },
		"an identity of no shape":  func(c *nodeapi.WorkspaceCommand) { c.Browser.Identity = "{}" },
		"a pinned identity learns": func(c *nodeapi.WorkspaceCommand) { c.Browser.Learn = false },
		"egress neither": func(c *nodeapi.WorkspaceCommand) {
			c.Browser.Open = false
		},
		"egress both": func(c *nodeapi.WorkspaceCommand) {
			c.Network = &nodeapi.WorkspaceNetwork{Allow: []string{"example.com"}}
		},
		"a preview port": func(c *nodeapi.WorkspaceCommand) {
			c.Browser.Open = false
			c.Network = &nodeapi.WorkspaceNetwork{PreviewPorts: []uint16{3000}}
		},
		"no golden": func(c *nodeapi.WorkspaceCommand) { c.Golden = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := newBrowsingHost(t, &fakeEngine{})
			r := browsingRunner(t, host)

			cmd := aBrowserLaunch(t)
			change(&cmd)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
			if res.OK || len(host.launched) != 0 || !res.Workspace.NothingStarted {
				t.Errorf("answered %+v after %d launches, want a refusal with nothing started", res.Workspace,
					len(host.launched))
			}
		})
	}
}

// A BROWSER SESSION'S LIST IS ITS EGRESS: a command naming one is started with it, listed.
func TestABrowserSessionsListIsItsEgress(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	cmd := aBrowserLaunch(t)
	cmd.Browser.Open = false
	cmd.Network = &nodeapi.WorkspaceNetwork{Allow: []string{"example.com"}}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	egress := host.launched[0].Egress
	if !egress.Listed() || !egress.AllowsName("example.com") || egress.AllowsName("evil.example") {
		t.Errorf("the session's egress is not its list: listed %t", egress.Listed())
	}
}

// A BROWSER START ON ANY OTHER COMMAND is not what it says, and nothing is asked of the
// backend for it.
func TestABrowserStartOnAnotherCommandIsRefused(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	cmd := aBrowserLaunch(t)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceFind, cmd, false)
	if res.OK || !strings.Contains(res.Error, "browser session's start") {
		t.Errorf("a find carrying a browser start answered %+v (%s)", res.Workspace, res.Error)
	}
}

// A DRAINING NODE STARTS NO BROWSER, and says nothing started only where nothing is there.
func TestADrainingNodeStartsNoBrowser(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), true)
	if res.OK || len(host.launched) != 0 || !res.Workspace.NothingStarted || !res.Workspace.NotAttempted {
		t.Errorf("a draining node answered %+v", res.Workspace)
	}
}
