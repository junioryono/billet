package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// aSession is the browser session a stream names.
var aSession = strings.Repeat("f", workspace.IDLength)

// browserReaching is a reachingProvider that runs browser sessions: its browser dial is
// recorded beside its other dials and answers as theirs does.
type browserReaching struct {
	*reachingProvider
}

func (p browserReaching) BrowserReady(context.Context) error { return nil }

func (p browserReaching) LaunchBrowser(context.Context, provider.Spec, string, provider.SnapshotEvidence) (
	*provider.Instance, error,
) {
	return nil, errUnused
}

func (p browserReaching) DialBrowser(_ context.Context, instance, session string, port int) (io.ReadWriteCloser,
	error,
) {
	p.dials = append(p.dials, fmt.Sprintf("browser %s %s:%d", session, instance, port))

	return p.answer()
}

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
		host, &fakeJIT{setID: 7}, browserReaching{p}, nil)

	for _, kind := range kinds {
		stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: kind, Compute: session, Session: aSession})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}

		_ = stream.Close()
	}

	name := provider.InstanceName(session)
	want := []string{
		fmt.Sprintf("browser %s %s:%d", aSession, name, guestbrowser.CDPPort),
		fmt.Sprintf("browser %s %s:%d", aSession, name, guestbrowser.ViewPort),
		fmt.Sprintf("browser %s %s:%d", aSession, name, guestbrowser.InputPort),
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
			r := New(workspaceLedger{Allocator: a, open: tc.open, err: tc.err}, host, &fakeJIT{setID: 7},
				browserReaching{p}, nil)

			for _, kind := range kinds {
				_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: kind, Compute: session, Session: aSession})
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
		"no browser session":  {err: fmt.Errorf("/srv/jail: %w", provider.ErrNotWorkspace), want: nodeapi.StreamNotFound},
		"anything else":       {err: errors.New("/srv/jail/vsock.sock: refused"), want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, err: tc.err}
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{session: workspace.KindBrowserSession}},
				host, &fakeJIT{setID: 7}, browserReaching{p}, nil)

			_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserCDP, Compute: session, Session: aSession})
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
	// pack is what a save packs, and stopErr what a stop answers in its place; restored is
	// every pack a start restored, nil for a fresh one.
	pack     []byte
	stopErr  error
	restored [][]byte
	// stopHold, when set, holds every stop until it is closed, and stopEntered, when set, is
	// sent to as a stop reaches it.
	stopHold    chan struct{}
	stopEntered chan struct{}
	// probes are the probes asked and of which launches; probed is what a probe answers,
	// and probeErr its refusal.
	probes   []guestbrowser.Probe
	probedOf []string
	probed   guestbrowser.ProbeAnswer
	probeErr error
}

func (e *fakeEngine) Probe(_ context.Context, launch string, p guestbrowser.Probe) (guestbrowser.ProbeAnswer, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.probes = append(e.probes, p)
	e.probedOf = append(e.probedOf, launch)

	if e.probeErr != nil {
		return guestbrowser.ProbeAnswer{}, e.probeErr
	}

	return e.probed, nil
}

func (e *fakeEngine) Start(_ context.Context, id guestbrowser.Identity, learn bool, pack io.Reader) (
	guestbrowser.Started, error,
) {
	var restored []byte

	if pack != nil {
		var err error
		if restored, err = io.ReadAll(pack); err != nil {
			return guestbrowser.Started{}, err
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.restored = append(e.restored, restored)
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

func (e *fakeEngine) Stop(_ context.Context, launch string, save bool) (*guestbrowser.Saved, error) {
	if e.stopHold != nil {
		if e.stopEntered != nil {
			select {
			case e.stopEntered <- struct{}{}:
			default:
			}
		}

		<-e.stopHold
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.stopped = append(e.stopped, launch)

	if e.stopErr != nil {
		return nil, e.stopErr
	}

	e.report = guestbrowser.Report{State: guestbrowser.StateIdle}

	if save && e.pack != nil {
		return &guestbrowser.Saved{Size: int64(len(e.pack)), Body: io.NopCloser(bytes.NewReader(e.pack))}, nil
	}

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
	// firstLaunchTakes is how long the first launch takes.
	firstLaunchTakes time.Duration
	ready            error
	listener         *pipeListener
	engine           *fakeEngine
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

	if len(h.launched) == 1 && h.firstLaunchTakes > 0 {
		time.Sleep(h.firstLaunchTakes)
	}

	inst := &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}
	h.live[spec.Name] = inst

	return inst, nil
}

func (h *browsingHost) DialBrowser(ctx context.Context, _, _ string, port int) (io.ReadWriteCloser, error) {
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

// aBrowserLaunch is a browser session's launch that learns, its egress a full workspace's
// refusing a deny list (#1469).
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
			Learn: true},
		Network: &nodeapi.WorkspaceNetwork{Public: true, Deny: []string{"198.51.100.0/24"}},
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
	case !spec.Egress.IsPublic() ||
		!slices.Equal(spec.Egress.Deny(), []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}):
		t.Errorf("the session's egress is %+v, want a full workspace's refusing its deny list", spec.Egress)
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

// A LAUNCH ASKED AGAIN IS ANSWERED, NOT MADE AGAIN: the start this process answered for the
// session is answered again while its browser runs, so a browser a client may drive is
// never ended for a replay; one this process holds no answer for (a process since
// replaced) is ended before another starts; and a different start for a browser this
// process started is refused, the browser left running.
func TestABrowserLaunchAskedAgainIsAnswered(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{}
	host := newBrowsingHost(t, engine)
	r := browsingRunner(t, host)

	first := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
	if !first.OK {
		t.Fatalf("the launch failed: %s", first.Error)
	}

	again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
	if !again.OK || again.Workspace.Browser == nil || again.Workspace.Browser.Launch != first.Workspace.Browser.Launch ||
		again.Workspace.Browser.Identity != first.Workspace.Browser.Identity {
		t.Fatalf("the launch asked again answered %+v (%s), want the first start's answer", again.Workspace, again.Error)
	}

	if len(engine.started) != 1 || len(engine.stopped) != 0 {
		t.Errorf("asked again, the engine started %d and stopped %v, want the one start and no stop",
			len(engine.started), engine.stopped)
	}

	// ANOTHER START FOR THE SAME COMPUTE is not this browser's, and ends nothing.
	other := aBrowserLaunch(t)
	other.Browser.Session = strings.Repeat("d", workspace.IDLength)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, other, false); res.OK ||
		len(engine.stopped) != 0 || len(engine.started) != 1 {
		t.Errorf("a different start answered %+v (%s), stopped %v and started %d; want it refused and the "+
			"browser left running", res.Workspace, res.Error, engine.stopped, len(engine.started))
	}

	// A PROCESS THAT HOLDS NO ANSWER (a replacement) ends the running launch and starts anew.
	earlier := strings.Repeat("1", 32)
	fresh := &fakeEngine{report: guestbrowser.Report{State: guestbrowser.StateRunning, Launch: earlier}}
	r2 := browsingRunner(t, newBrowsingHost(t, fresh))

	if res := r2.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false); !res.OK {
		t.Fatalf("the launch on a replacement process failed: %s", res.Error)
	}

	if !slices.Equal(fresh.stopped, []string{earlier}) || len(fresh.started) != 1 {
		t.Errorf("a replacement stopped %v and started %d, want the earlier launch ended and one started",
			fresh.stopped, len(fresh.started))
	}
}

// AN ID THAT NAMES NO INSTANCE PROVES NOTHING: a launch whose compute is no compute's is
// refused, answering neither started nor absent, since no instance could be asked about.
func TestABrowserLaunchOfNoComputeProvesNothing(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	cmd := aBrowserLaunch(t)
	cmd.Compute = "../x"

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
	if res.OK || res.Workspace.NothingStarted || res.Workspace.NotAttempted || len(host.launched) != 0 {
		t.Errorf("a launch of no compute answered %+v", res.Workspace)
	}
}

// A START THE ENGINE WILL NEVER TAKE ENDS THE FORK, and says nothing started only once the
// fork is proved gone; one it may take later is asked again, its fork left as it is.
func TestABrowserWhoseEngineWillNeverStartEndsItsFork(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err            error
		destroyErr     error
		ended          bool
		nothingStarted bool
	}{
		// AN END THAT FAILED PROVES NOTHING: the fork may run, so nothing started is not said.
		"no Chrome, and an end that fails": {err: guestbrowser.ErrChromeAbsent, destroyErr: errors.New("busy"),
			ended: true},
		"a fork the engine finds not unique": {err: guestbrowser.ErrNotUnique, ended: true, nothingStarted: true},
		"an engine that cannot learn":        {err: guestbrowser.ErrRequestInvalid, ended: true, nothingStarted: true},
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
			host.destroyErr = tc.destroyErr
			r := browsingRunner(t, host)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
			if res.OK {
				t.Fatal("a refused start answered OK")
			}

			// EXACTLY ONE END, OF THIS FORK, OR NONE.
			var want []string
			if tc.ended {
				want = []string{provider.InstanceName(strings.Repeat("b", workspace.IDLength))}
			}

			if !slices.Equal(host.destroyAttempts, want) || res.Workspace.NothingStarted != tc.nothingStarted {
				t.Errorf("tried to end %v and answered nothing started %t, want %v and %t", host.destroyAttempts,
					res.Workspace.NothingStarted, want, tc.nothingStarted)
			}

			if tc.destroyErr != nil && len(host.live) != 1 {
				t.Errorf("a fork whose end failed is gone from the backend: %v", host.live)
			}
		})
	}
}

// A START AN OLDER PLANE SAID OPEN RUNS AS A FULL WORKSPACE'S EGRESS (#1469), never open: its
// own chain refuses what a workspace's does, with no deny list, which that plane never sent.
func TestAnOlderPlanesOpenStartIsRefusedWhatAWorkspaceIs(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	cmd := aBrowserLaunch(t)
	cmd.Network, cmd.Browser.Open = nil, true

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
	if !res.OK || len(host.launched) != 1 {
		t.Fatalf("the launch answered %+v (%s) after %d launches", res.Workspace, res.Error, len(host.launched))
	}

	if egress := host.launched[0].Egress; !egress.IsPublic() || len(egress.Deny()) != 0 {
		t.Errorf("an open start's egress is %+v, want a full workspace's with no deny list", egress)
	}
}

// A START WHOSE NETWORK NAMES NO DENY LIST RUNS AS A FULL WORKSPACE'S EGRESS REFUSING NONE
// (#1469): the configuration's default, which is no reason to start nothing.
func TestAStartNamingNoDenyListIsAFullWorkspaceRefusingNone(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r := browsingRunner(t, host)

	cmd := aBrowserLaunch(t)
	cmd.Network.Deny = nil

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
	if !res.OK || len(host.launched) != 1 {
		t.Fatalf("the launch answered %+v (%s) after %d launches", res.Workspace, res.Error, len(host.launched))
	}

	if egress := host.launched[0].Egress; !egress.IsPublic() || len(egress.Deny()) != 0 {
		t.Errorf("the start's egress is %+v, want a full workspace's with no deny list", egress)
	}
}

// A BROWSER LAUNCH THAT CANNOT BE WHAT IT SAYS STARTS NOTHING: no session, an identity the
// engine would refuse, egress said open beside a network or neither, a network that is a
// list or names a preview port, a deny list that does not read, or no golden; each refused
// before the backend is asked, and answered nothing started only where nothing is there.
func TestABrowserLaunchThatIsNotOneStartsNothing(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*nodeapi.WorkspaceCommand){
		"no session":               func(c *nodeapi.WorkspaceCommand) { c.Browser.Session = "../x" },
		"an identity of no shape":  func(c *nodeapi.WorkspaceCommand) { c.Browser.Identity = "{}" },
		"a pinned identity learns": func(c *nodeapi.WorkspaceCommand) { c.Browser.Learn = false },
		"egress neither":           func(c *nodeapi.WorkspaceCommand) { c.Network = nil },
		"egress both":              func(c *nodeapi.WorkspaceCommand) { c.Browser.Open = true },
		// A LIST IS NOT OFFERED: the one a workspace takes adds GitHub's runner endpoints.
		"a list": func(c *nodeapi.WorkspaceCommand) {
			c.Network = &nodeapi.WorkspaceNetwork{Allow: []string{"example.com"}}
		},
		"a list beside every public destination": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Allow = []string{"example.com"}
		},
		"not every public destination": func(c *nodeapi.WorkspaceCommand) { c.Network.Public = false },
		"a preview port":               func(c *nodeapi.WorkspaceCommand) { c.Network.PreviewPorts = []uint16{3000} },
		"a preview's address": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Previews = []nodeapi.PreviewURL{{Port: 3000, URL: "https://p.example"}}
		},
		"a deny list that is no network": func(c *nodeapi.WorkspaceCommand) { c.Network.Deny = []string{"nowhere"} },
		"a deny list naming a host's bits": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Deny = []string{"198.51.100.7/24"}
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

// A HOST THAT CANNOT RUN A SESSION NOW STARTS NONE, and says nothing was attempted; a golden
// it does not hold is said so, with nothing started where nothing is there.
func TestABrowserLaunchThatCannotStartSaysWhy(t *testing.T) {
	t.Parallel()

	t.Run("a host not ready", func(t *testing.T) {
		t.Parallel()

		host := newBrowsingHost(t, &fakeEngine{})
		host.ready = provider.ErrWorkspaceNotReady
		r := browsingRunner(t, host)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
		if res.OK || len(host.launched) != 0 || !res.Workspace.NothingStarted || !res.Workspace.NotAttempted {
			t.Errorf("a host not ready answered %+v after %d launches", res.Workspace, len(host.launched))
		}
	})

	// A NODE STILL LEARNING ITS OWN ADDRESS (#1511): its egress would refuse the session, so it is
	// asked of nothing and answered not attempted, to be asked again once one is learned.
	t.Run("a host still learning its own address", func(t *testing.T) {
		t.Parallel()

		host := newBrowsingHost(t, &fakeEngine{})
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningBrowsingHost{host}, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
		if res.OK || len(host.launched) != 0 || !res.Workspace.NothingStarted || !res.Workspace.NotAttempted ||
			!strings.Contains(res.Error, "has learned none yet") {
			t.Errorf("a host still learning its address answered %+v (%s) after %d launches", res.Workspace,
				res.Error, len(host.launched))
		}
	})

	// A FAILED START OF A FORK FOUND RUNNING, ITS INSTANCE GONE (#1511): the backend may have ended
	// a fork an earlier process left and had its restore refused, so it says nothing started only
	// on a node that had learned its address before the backend was asked, not on one that learned
	// it while the restore unwound.
	for name, learns := range map[string]struct{ before, during bool }{
		"a failed start on a host still learning":          {false, false},
		"a failed start on a host that learns meanwhile":   {false, true},
		"a failed start on a host that had learned before": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := newBrowsingHost(t, &fakeEngine{})
			cmd := aBrowserLaunch(t)
			instance := provider.InstanceName(cmd.Compute)
			host.live[instance] = &provider.Instance{ID: instance, Name: instance, Running: true}
			host.launchErr = errors.New("restored afresh and refused")
			a, node := newAllocatorWithHost(t)

			ending := endingBrowsingHost{browsingHost: host, learned: &atomic.Bool{}, learns: learns.during}
			ending.learned.Store(learns.before)
			r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, ending, nil)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
			if res.OK || res.Workspace == nil || res.Workspace.NotAttempted || len(host.launched) != 1 ||
				!strings.Contains(res.Error, "restored afresh and refused") || res.Workspace.NothingStarted != learns.before {
				t.Errorf("answered %+v (%s) after %d launches, want nothing started %v", res.Workspace, res.Error,
					len(host.launched), learns.before)
			}
		})
	}

	// A FORK THERE AND NOT RUNNING ON A NODE STILL LEARNING (#1511): could-not-tell, the backend
	// asked nothing.
	t.Run("a stopped fork on a host still learning", func(t *testing.T) {
		t.Parallel()

		host := newBrowsingHost(t, &fakeEngine{})
		cmd := aBrowserLaunch(t)
		instance := provider.InstanceName(cmd.Compute)
		host.live[instance] = &provider.Instance{ID: instance, Name: instance}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningBrowsingHost{host}, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
		if res.OK || res.Workspace == nil || res.Workspace.NothingStarted || res.Workspace.NotAttempted ||
			len(host.launched) != 0 || !strings.Contains(res.Error, "has learned none yet") {
			t.Errorf("a stopped fork on a host still learning answered %+v (%s) after %d launches", res.Workspace,
				res.Error, len(host.launched))
		}
	})

	t.Run("a golden the host does not hold", func(t *testing.T) {
		t.Parallel()

		host := newBrowsingHost(t, &fakeEngine{})
		host.launchErr = fmt.Errorf("gold-1: %w", provider.ErrGoldenAbsent)
		r := browsingRunner(t, host)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
		if res.OK || !res.Workspace.Absent || !res.Workspace.NothingStarted || res.Workspace.NotAttempted {
			t.Errorf("an absent golden answered %+v", res.Workspace)
		}
	})
}

// A BROWSER STREAM NAMES ITS SESSION, and the backend is asked for that one: an open naming
// none reaches nothing.
func TestABrowserStreamNamesItsSession(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)
	a, host := newAllocatorWithHost(t)
	p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindBrowserSession}},
		host, &fakeJIT{setID: 7}, browserReaching{p}, nil)

	_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserCDP, Compute: compute})
	if got := refusalCode(t, err); got != nodeapi.StreamNotFound || len(p.dials) != 0 {
		t.Errorf("an open naming no session was refused %s after dials %v, want not_found and none", got, p.dials)
	}
}

// A REPLAY IS MATCHED BY WHAT IT ASKS, NOT HOW IT IS SPELLED, and answered with the first
// answer's own timings: an identity encoded another way is the same start.
func TestAReplayIsMatchedByWhatItAsks(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{}
	host := newBrowsingHost(t, engine)
	// THE FIRST RESTORE TAKES A WHILE, so its answer's timings are its own and a replay's
	// would differ.
	host.firstLaunchTakes = 30 * time.Millisecond
	r := browsingRunner(t, host)

	first := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
	if !first.OK || first.Workspace.Browser.RestoreMillis < 30 {
		t.Fatalf("the launch answered %+v (%s), want a restore of at least 30 ms", first.Workspace.Browser,
			first.Error)
	}

	// THE SAME IDENTITY, SPELLED OTHERWISE: its defaults left for the engine to fill, its
	// members reordered and indented.
	var fields map[string]any
	if err := json.Unmarshal([]byte(aBrowserLaunch(t).Browser.Identity), &fields); err != nil {
		t.Fatal(err)
	}

	delete(fields, "mode")
	delete(fields, "device")
	delete(fields, "rendering")

	respelled, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	cmd := aBrowserLaunch(t)
	cmd.Browser.Identity = string(respelled)

	again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false)
	if !again.OK || again.Workspace.Browser == nil || *again.Workspace.Browser != *first.Workspace.Browser {
		t.Errorf("a replay spelled otherwise answered %+v (%s), want the first answer %+v", again.Workspace.Browser,
			again.Error, first.Workspace.Browser)
	}

	if len(engine.started) != 1 {
		t.Errorf("the engine was started %d times, want once", len(engine.started))
	}

	// A CHOSEN FIELD CHANGED IS ANOTHER START, refused with the browser left running.
	fields["timezone"] = "Europe/Paris"

	changed, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}

	other := aBrowserLaunch(t)
	other.Browser.Identity = string(changed)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, other, false); res.OK ||
		!strings.Contains(res.Error, "not this one") || len(engine.started) != 1 || len(engine.stopped) != 0 {
		t.Errorf("a start with another timezone answered ok %t (%s), started %d and stopped %v; want it refused "+
			"as another start, one start and no stop", res.OK, res.Error, len(engine.started), engine.stopped)
	}

	// THE FIRST START IS STILL ANSWERED, unchanged by the refusal.
	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false); !res.OK ||
		res.Workspace.Browser == nil || *res.Workspace.Browser != *first.Workspace.Browser {
		t.Errorf("the first start asked again answered %+v (%s), want %+v", res.Workspace.Browser, res.Error,
			first.Workspace.Browser)
	}
}

// learningBrowsingHost is a browsingHost on a node that learns its own address and has learned
// none.
type learningBrowsingHost struct{ *browsingHost }

func (learningBrowsingHost) OwnAddress() (bool, bool) { return true, false }

// endingBrowsingHost is a browsingHost on a node that learns its own address, whose launch ends
// the instance it found before it fails, as the firecracker provider does with a session's fork
// it restores afresh; learned is whether it holds one, and learns has it learn one during the
// launch.
type endingBrowsingHost struct {
	*browsingHost

	learned *atomic.Bool
	learns  bool
}

func (h endingBrowsingHost) OwnAddress() (bool, bool) { return true, h.learned.Load() }

func (h endingBrowsingHost) LaunchBrowser(ctx context.Context, spec provider.Spec, snapshot string,
	golden provider.SnapshotEvidence,
) (*provider.Instance, error) {
	h.mu.Lock()
	delete(h.live, spec.Name)
	h.mu.Unlock()

	if h.learns {
		h.learned.Store(true)
	}

	return h.browsingHost.LaunchBrowser(ctx, spec, snapshot, golden)
}

// flippingBrowsingHost is a browsingHost on a node that learns its own address between its first
// read and every later one.
type flippingBrowsingHost struct {
	*browsingHost

	reads *atomic.Int32
}

func (h flippingBrowsingHost) OwnAddress() (bool, bool) { return true, h.reads.Add(1) > 1 }

// A STOPPED SESSION FORK ON A NODE THAT LEARNS ITS ADDRESS WHILE ITS START IS JUDGED IS NEVER
// ANSWERED DONE (#1511): the start is could-not-tell by the read already made, the backend asked
// nothing, and the profile pushed for it is kept for the start asked again.
func TestAStoppedSessionForkIsAnsweredByTheReadAlreadyMade(t *testing.T) {
	t.Parallel()

	pack := []byte("a signed-in profile")
	host := newBrowsingHost(t, &fakeEngine{})
	launch := aBrowserLaunch(t)
	launch.Browser.Profile = &nodeapi.BrowserProfile{}
	*launch.Browser.Profile = profileOfBytes(pack)

	instance := provider.InstanceName(launch.Compute)
	host.live[instance] = &provider.Instance{ID: instance, Name: instance}

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{launch.Compute: workspace.KindBrowserSession}},
		node, &fakeJIT{setID: 7}, flippingBrowsingHost{browsingHost: host, reads: &atomic.Int32{}}, nil,
		WithBrowserProfiles(filepath.Join(t.TempDir(), "browser-profiles")))

	load, err := openProfile(t, r, launch, nodeapi.ProfileLoad, profileOfBytes(pack))
	if err != nil {
		t.Fatalf("open a load: %v", err)
	}

	if verdict := loadOver(t, load, pack); verdict != nodeapi.ProfileLoaded {
		t.Fatalf("the pack was answered %q", verdict)
	}

	path, err := r.profilePath(launch.Compute, launch.Browser.Session, profileLoaded)
	if err != nil {
		t.Fatal(err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if res.OK || res.Workspace == nil || res.Workspace.NothingStarted || res.Workspace.NotAttempted ||
		len(host.launched) != 0 || !strings.Contains(res.Error, "has learned none yet") {
		t.Errorf("a stopped fork on a node that learned meanwhile answered OK %v, %+v (%s) after %d launches", res.OK,
			res.Workspace, res.Error, len(host.launched))
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("the profile pushed for a start asked again is gone: %v", err)
	}
}
