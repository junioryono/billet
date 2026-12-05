package browserctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	host        = "browser-host"
	store       = "ceph:test-fsid/cache"
	image       = "chrome@verified"
	holder      = "incarnation-one"
	fingerprint = "sha256:fingerprint"
	deployment  = "deployment-under-test"
)

// fakeWire is a node that answers each command by its kind, as scripted, and records
// every command it was asked.
type fakeWire struct {
	mu      sync.Mutex
	asked   []nodeapi.CommandKind
	bodies  []nodeapi.WorkspaceCommand
	fences  []nodeplane.WorkspaceDispatch
	nodes   []string
	answer  map[nodeapi.CommandKind]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult
	offline bool
	// wire, when set, is the wire every host's process speaks; nodeapi.Version otherwise.
	wire int
	// held is the hosts whose commands wait until their channel closes.
	held map[string]chan struct{}
}

func (w *fakeWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.offline || (name != host && !slices.Contains(w.nodes, name)) {
		return nodeplane.WorkspaceTarget{}, false
	}

	wire := nodeapi.Version
	if w.wire != 0 {
		wire = w.wire
	}

	return nodeplane.WorkspaceTarget{Node: name, Incarnation: holder, Wire: wire,
		Provider: config.ProviderFirecracker}, true
}

func (w *fakeWire) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	held := w.held[node]
	w.mu.Unlock()

	// A HELD HOST ANSWERS NOTHING until it is let go, as a host whose loop is busy.
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return nodeapi.CommandResult{}, "", ctx.Err()
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.asked = append(w.asked, kind)
	w.bodies = append(w.bodies, body)
	w.fences = append(w.fences, fence)

	if answer, ok := w.answer[kind]; ok {
		return answer(body), holder, nil
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}, holder, nil
}

// lastOf is the body and fence of the last command of kind.
func (w *fakeWire) lastOf(kind nodeapi.CommandKind) (nodeapi.WorkspaceCommand, nodeplane.WorkspaceDispatch, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for i := len(w.asked) - 1; i >= 0; i-- {
		if w.asked[i] == kind {
			return w.bodies[i], w.fences[i], true
		}
	}

	return nodeapi.WorkspaceCommand{}, nodeplane.WorkspaceDispatch{}, false
}

func (w *fakeWire) count(kind nodeapi.CommandKind) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := 0

	for _, k := range w.asked {
		if k == kind {
			n++
		}
	}

	return n
}

// aStartedBrowser answers a browser launch as started.
func aStartedBrowser(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Browser: &nodeapi.BrowserStarted{
		Launch: "launch-1", Product: "Chrome/157.0.8103.78", Identity: b.Browser.Identity, RestoreMillis: 3900,
		StartMillis: 4600,
	}}}
}

// stoppedNow answers a destroy as stopped.
func stoppedNow(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Stopped: true}}
}

type harness struct {
	// golden is the published browser golden.
	golden string
	a      *alloc.Allocator
	wire   *fakeWire
	c      *Controller
	app    alloc.Application
	now    time.Time
	mu     sync.Mutex
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.now = h.now.Add(d)
}

// newHarness is newHarnessWith the allocator's own placement.
func newHarness(t *testing.T) *harness {
	t.Helper()

	return newHarnessWith(t)
}

// newHarnessWith is a ledger with one host that runs browser sessions, a published browser
// golden it holds the fingerprint of, an application, and a controller over a fake wire
// under a clock the test moves.
func newHarnessWith(t *testing.T, opts ...alloc.Option) *harness {
	t.Helper()

	h := &harness{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), wire: &fakeWire{answer: map[nodeapi.CommandKind]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult{
		nodeapi.CommandBrowserLaunch:    aStartedBrowser,
		nodeapi.CommandWorkspaceDestroy: stoppedNow,
		nodeapi.CommandWorkspaceFind: func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Found: true, Running: true}}
		},
	}}}

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil,
		append([]alloc.Option{alloc.WithClock(h.clock)}, opts...)...)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	h.a = a

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsBrowsers: true, BuildsGoldens: true,
		GoldenStore: store,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	cfg := &config.BrowsersConfig{GoldenImages: []string{image}}

	c, err := New(a, h.wire, cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

	// EVERY WORKER A PASS STARTED IS WAITED FOR before the ledger closes, a test that
	// failed part-way included.
	t.Cleanup(func() {
		if err := h.c.Wait(); err != nil {
			t.Logf("what the workers met: %v", err)
		}
	})

	g, err := c.BuildGolden(t.Context(), image, 2, 4*config.GiB, "test")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := a.WorkspaceCompute(t.Context(), g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = a.PublishGolden(t.Context(), g.ID)
	}

	if err == nil {
		err = a.MarkGoldenCopy(t.Context(), g.ID, host, workspace.CopyPresent)
	}

	if err == nil {
		err = a.RecordNodeFingerprint(t.Context(), host, epoch, image, fingerprint)
	}

	if err != nil {
		t.Fatalf("publish the browser golden: %v", err)
	}

	h.golden = g.ID

	h.app, err = a.CreateApplication(t.Context(), alloc.NewApplication{Name: "app",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return h
}

func (h *harness) session(t *testing.T, id string) browser.Session {
	t.Helper()

	s, err := h.a.BrowserSession(t.Context(), id)
	if err != nil {
		t.Fatalf("BrowserSession: %v", err)
	}

	return s
}

// pass is one pass and every worker it started, answering what any of them met.
func (h *harness) passed(t *testing.T) error {
	t.Helper()

	if err := h.c.Pass(t.Context()); err != nil {
		return err
	}

	return h.c.Wait()
}

func (h *harness) pass(t *testing.T) {
	t.Helper()

	if err := h.passed(t); err != nil {
		t.Fatalf("a pass: %v", err)
	}
}

// harnessDeny is the operator's deny list the harness's controller is given.
var harnessDeny = []string{"198.51.100.0/24", "203.0.113.0/24"}

// A SESSION IS STARTED, RECORDED WITH WHAT ITS ENGINE VERIFIED, RELEASED ON ITS
// APPLICATION'S ASKING, AND ENDED ONLY ON ITS COMPUTE'S PROOF.
func TestASessionRunsAndEndsOnItsComputesProof(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	got := h.session(t, s.ID)
	if got.State != browser.StateRunning || got.Launch != "launch-1" || got.Product != "Chrome/157.0.8103.78" ||
		got.RestoreMillis != 3900 || got.StartMillis != 4600 {
		t.Fatalf("after its start the session reads %+v", got)
	}

	// THE START CARRIED THE SESSION AND ITS IDENTITY, LEARNING, AND A FULL WORKSPACE'S EGRESS
	// WITH THE OPERATOR'S DENY LIST (#1469), only to a process that applies them.
	body, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !ok {
		t.Fatal("no start was sent")
	}

	if body.Browser == nil || body.Browser.Session != s.ID || !body.Browser.Learn || body.Browser.Open ||
		body.Browser.Identity != got.Asked {
		t.Errorf("the start carried %+v", body.Browser)
	}

	if body.Network == nil || !body.Network.Public || len(body.Network.Allow) != 0 ||
		len(body.Network.PreviewPorts) != 0 || !slices.Equal(body.Network.Deny, harnessDeny) {
		t.Errorf("the start's network is %+v, want every public destination refusing %v", body.Network, harnessDeny)
	}

	if fence.MinWire != nodeapi.VersionBrowserPublic {
		t.Errorf("the start went to a process at wire %d or newer, want %d", fence.MinWire,
			nodeapi.VersionBrowserPublic)
	}

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application "+h.app.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateReleased {
		t.Errorf("after its release and its compute's proof the session reads %s, want released", got.State)
	}

	if h.wire.count(nodeapi.CommandWorkspaceDestroy) != 1 {
		t.Errorf("the host was asked to destroy %d times, want once", h.wire.count(nodeapi.CommandWorkspaceDestroy))
	}

	// A SESSION'S VMM IS DESTROYED ONLY BY A PROCESS THAT KNOWS ONE.
	destroy, fence, _ := h.wire.lastOf(nodeapi.CommandWorkspaceDestroy)
	if destroy.Compute != got.ComputeID || fence.MinWire != nodeapi.VersionBrowserSessions {
		t.Errorf("the destroy named %s at wire %d, want %s at %d", destroy.Compute, fence.MinWire, got.ComputeID,
			nodeapi.VersionBrowserSessions)
	}
}

// A RELEASE ASKED IS NOT ENDED: while the host answers neither stopped nor gone, the
// session releases and stays charged.
func TestAReleaseWaitsForItsProof(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.answer[nodeapi.CommandWorkspaceDestroy] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)
	h.pass(t)

	got := h.session(t, s.ID)
	cmp, err := h.a.WorkspaceCompute(t.Context(), got.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.State != browser.StateReleasing || !cmp.Phase.Charged() {
		t.Errorf("a release with no proof left the session %s and its compute %s, want releasing and charged",
			got.State, cmp.Phase)
	}
}

// TIME ASKS AND NEVER DESTROYS: an idle session, one past its deadline and a start
// never proved by its bound each have their release asked, for its reason, and are
// destroyed only by the same stop an application's release takes.
func TestATimeoutAsksForTheRelease(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		started bool
		wait    time.Duration
		want    browser.ReleaseReason
		// ended is the state the session ends in: released when it ran, failed when it
		// never did.
		ended browser.State
	}{
		"idle": {true, config.DefaultBrowserIdleTimeout + time.Second, browser.ReleaseIdleTimeout,
			browser.StateReleased},
		"past its life": {true, config.DefaultBrowserLifetime + time.Second, browser.ReleaseAbsoluteTimeout,
			browser.StateReleased},
		"never started": {false, config.DefaultBrowserStartTimeout + time.Second, browser.ReleaseFailedStart,
			browser.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			if !tc.started {
				// A NODE THAT NEVER ANSWERS WHETHER IT STARTED.
				h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
					return nodeapi.CommandResult{Error: "the guest did not answer", Workspace: &nodeapi.WorkspaceResult{}}
				}
			}

			s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			// A START THAT NEVER ANSWERS IS A PASS THAT SAYS SO; one that started is not.
			if err := h.passed(t); (err != nil) == tc.started {
				t.Fatalf("the first pass answered %v, for a start that answered %t", err, tc.started)
			}

			h.advance(tc.wait)

			h.pass(t)

			got := h.session(t, s.ID)
			if got.Reason != tc.want || got.RequestedBy != controllerName {
				t.Fatalf("after %s the session's release reads %q by %q, want %q by the controller", tc.wait,
					got.Reason, got.RequestedBy, tc.want)
			}

			if got.State != tc.ended || h.wire.count(nodeapi.CommandWorkspaceDestroy) == 0 {
				t.Errorf("the timed-out session reads %s after %d destroys; want %s, stopped and ended on the "+
					"host's proof", got.State, h.wire.count(nodeapi.CommandWorkspaceDestroy), tc.ended)
			}
		})
	}
}

// A SESSION OF A REMOVED APPLICATION HAS ITS RELEASE ASKED.
func TestARemovedApplicationsSessionsAreReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if _, err := h.a.RemoveApplication(t.Context(), h.app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.Reason != browser.ReleaseApplicationRemoved || got.State != browser.StateReleased {
		t.Errorf("a removed application's session reads %s for %q, want released for application_removed",
			got.State, got.Reason)
	}
}

// A START WHOSE NODE PROVED NOTHING STARTED FAILS THE SESSION, its compute refused.
func TestAStartThatProvedNothingFailsTheSession(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{Error: "chrome_absent", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true}}
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateFailed || !strings.Contains(got.Detail, "chrome_absent") {
		t.Errorf("a session whose start proved nothing reads %s (%q), want failed with why", got.State, got.Detail)
	}
}

// A START WHOSE SESSION WAS NOT RECORDED IS ASKED AGAIN OF ITS NODE, which answers with
// its first answer; the same start, the same bytes.
func TestAStartRecordedRunningIsAskedForItsAnswerAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// THE COMPUTE RECORDED RUNNING AND THE SESSION NOT, as a controller that stopped
	// between the two leaves it.
	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateRunning || got.Launch != "launch-1" {
		t.Errorf("a start asked again reads %+v, want running with its launch", got)
	}

	again, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !ok || again.Browser == nil || again.Browser.Identity != s.Asked || again.Compute != s.ComputeID ||
		fence.Provider != config.ProviderFirecracker || fence.MinWire != nodeapi.VersionBrowserPublic {
		t.Errorf("the start asked again sent %+v fenced %+v, want the session's own identity, its compute and "+
			"its backend", again.Browser, fence)
	}
}

// AN IDENTITY IS CHECKED AS ITS ENGINE READS IT, and one that names a guest's own field
// is refused: a session learns those, never takes them.
func TestAnIdentityIsCheckedBeforeAnythingIsRecorded(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	chosen := DefaultIdentity()
	chosen.Locale, chosen.Languages, chosen.Timezone = "de-DE", []string{"de-DE", "de"}, "Europe/Berlin"

	raw, err := json.Marshal(chosen)
	if err != nil {
		t.Fatal(err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Identity: raw})
	if err != nil {
		t.Fatalf("Start with a chosen identity: %v", err)
	}

	asked, err := guestbrowser.DecodeChosenIdentity([]byte(s.Asked))
	if err != nil || asked.Timezone != "Europe/Berlin" {
		t.Errorf("the session asks %q (%v), want the identity chosen", s.Asked, err)
	}

	withGuest := chosen
	withGuest.CPUs = 64

	raw, err = json.Marshal(withGuest)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Identity: raw}); !errors.Is(err,
		alloc.ErrBrowserRefused) || !strings.Contains(err.Error(), "cpus") {
		t.Errorf("a start naming a guest's field = %v, want ErrBrowserRefused naming cpus", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 48 * time.Hour}); !errors.Is(
		err, alloc.ErrBrowserRefused) {
		t.Errorf("a start past the idle ceiling = %v, want ErrBrowserRefused", err)
	}

	// AND BELOW THE CONFIGURATION'S FLOOR, which would end it before its start was proved.
	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Lifetime: 10 * time.Second}); !errors.Is(
		err, alloc.ErrBrowserRefused) {
		t.Errorf("a start of a 10s lifetime = %v, want ErrBrowserRefused", err)
	}

	// NOTHING A REFUSAL ASKED WAS RECORDED: the one session is the one admitted.
	if open, err := h.a.OpenBrowserSessions(t.Context()); err != nil || len(open) != 1 {
		t.Errorf("after the refusals %d sessions are open (%v), want the one admitted", len(open), err)
	}

	unconfigured, err := NewRequests(h.a, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := unconfigured.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err,
		ErrNotConfigured) {
		t.Errorf("a start of an unconfigured plane = %v, want ErrNotConfigured", err)
	}
}

// A HOST WHOSE PROCESS IS BELOW THE START'S WIRE IS ASKED NOTHING FOR IT (#1469): a session
// placed there before the plane's upgrade is fetched no golden (its golden shared through its
// store and its host holding no copy, so one would be fetched) and sent no start, and waits
// charged for its start_timeout.
func TestAHostBelowTheStartsWireIsAskedNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	err := h.a.MarkGoldenShared(t.Context(), h.golden)
	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), h.golden, host, workspace.CopyRemoved)
	}

	if err != nil {
		t.Fatalf("share the golden and remove its host's copy: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.wire.mu.Lock()
	h.wire.wire = nodeapi.VersionBrowserPublic - 1
	h.wire.mu.Unlock()

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("runs node wire %d, and its "+
		"start needs %d", nodeapi.VersionBrowserPublic-1, nodeapi.VersionBrowserPublic)) {
		t.Errorf("a pass over a host below the start's wire = %v, want it said", err)
	}

	h.wire.mu.Lock()
	asked := len(h.wire.bodies)
	h.wire.mu.Unlock()

	if asked != 0 {
		t.Errorf("a host below the start's wire was asked %d commands", asked)
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("its session reads %s, want starting", got.State)
	}

	// NOR ASKED AGAIN FOR A START RECORDED RUNNING whose session was not, on a host rolled below
	// the start's wire since.
	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "runs node wire") {
		t.Errorf("a pass asking a start again of a host below its wire = %v, want it said", err)
	}

	// ITS PRESENCE IS STILL ASKED, which an older process answers; never its start.
	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a host below the start's wire was asked its start again %d times", n)
	}

	if n := h.wire.count(nodeapi.CommandWorkspaceFind); n == 0 {
		t.Error("a running compute's presence was not asked of a host below the start's wire")
	}
}

// A HOST THAT DOES NOT ANSWER HOLDS UP ONLY ITS OWN SESSIONS: nothing is asked of it,
// and its session waits charged.
func TestAnUnreachableHostIsAskedNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.offline = true

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("an unreachable host was asked %d launches", n)
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("a session on an unreachable host reads %s, want starting", got.State)
	}
}

// addHost registers another host on the same store, holding the golden and its
// fingerprint, that the wire reaches.
func (h *harness) addHost(t *testing.T, name string) {
	t.Helper()

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: name, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsBrowsers: true, GoldenStore: store,
	})
	if err == nil {
		err = h.a.RecordNodeFingerprint(t.Context(), name, epoch, image, fingerprint)
	}

	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), h.golden, name, workspace.CopyPresent)
	}

	if err != nil {
		t.Fatalf("add host %s: %v", name, err)
	}

	h.wire.mu.Lock()
	h.wire.nodes = append(h.wire.nodes, name)
	h.wire.mu.Unlock()
}

// A HOST THAT DOES NOT ANSWER HOLDS UP ONLY ITS OWN SESSIONS: another host's session
// starts while it is held, a later pass hands the held host nothing more, and the held
// host's start finishes once it answers.
func TestASlowHostHoldsUpOnlyItsOwnSessions(t *testing.T) {
	t.Parallel()

	h := newHarnessWith(t, alloc.WithPlacement(config.PlacementSpread))

	held := make(chan struct{})

	h.wire.mu.Lock()
	h.wire.held = map[string]chan struct{}{host: held}
	h.wire.mu.Unlock()

	first, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start on the held host: %v", err)
	}

	h.addHost(t, "browser-host-2")

	second, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start on the other host: %v", err)
	}

	if cmp, err := h.a.WorkspaceCompute(t.Context(), second.ComputeID); err != nil || cmp.Node != "browser-host-2" {
		t.Fatalf("the second session was placed on %s (%v), want the other host", cmp.Node, err)
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	// A FAILURE GUARD, never the condition: the other host's start is asked at once.
	deadline := time.Now().Add(10 * time.Second)
	for h.session(t, second.ID).State != browser.StateRunning {
		if time.Now().After(deadline) {
			t.Fatal("the other host's session did not start while the first host was held")
		}

		time.Sleep(10 * time.Millisecond)
	}

	if got := h.session(t, first.ID).State; got != browser.StateStarting {
		t.Fatalf("the held host's session reads %s, want starting", got)
	}

	// A LATER PASS LEAVES THE HELD HOST TO ITS WORKER: it is asked nothing more.
	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	close(held)

	if err := h.c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 2 {
		t.Errorf("%d launches were asked, want one a host: a busy host was handed its session again", n)
	}

	if got := h.session(t, first.ID).State; got != browser.StateRunning {
		t.Errorf("the held host's session reads %s once it answered, want running", got)
	}
}

// A SESSION STARTS FROM THE NEWEST GOLDEN THAT CAN BE PLACED: one published since, whose
// fingerprint no host has, is passed over for the older one a host can restore.
func TestASessionFallsBackToAGoldenThatCanBePlaced(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.advance(time.Minute)

	g, err := h.c.BuildGolden(t.Context(), image, 2, 4*config.GiB, "test")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := h.a.WorkspaceCompute(t.Context(), g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	// A FINGERPRINT NO HOST HAS.
	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g2", Fingerprint: "sha256:other",
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err != nil {
		t.Fatalf("publish the newer golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if s.GoldenID != h.golden {
		t.Errorf("the session starts from golden %s, want the older %s a host can restore", s.GoldenID, h.golden)
	}
}

// ACTIVITY MOVES THE IDLE TIMEOUT: a session used four minutes in is not idle five
// minutes after it started, and is once five minutes pass without use.
func TestActivityMovesTheIdleTimeout(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	h.advance(4 * time.Minute)

	if err := h.a.RecordBrowserActivity(t.Context(), s.ID, h.clock()); err != nil {
		t.Fatalf("RecordBrowserActivity: %v", err)
	}

	h.advance(config.DefaultBrowserIdleTimeout - 4*time.Minute + time.Second)
	h.pass(t)

	if got := h.session(t, s.ID); got.Request != browser.RequestNone {
		t.Fatalf("a session used a minute ago has its release asked for %q", got.Reason)
	}

	h.advance(4 * time.Minute)
	h.pass(t)

	if got := h.session(t, s.ID); got.Reason != browser.ReleaseIdleTimeout {
		t.Errorf("a session unused for its idle timeout reads %q, want idle_timeout", got.Reason)
	}
}

// A HOST THAT RESTARTED UNDER A SESSION, FINDING NO VMM FOR IT TWICE ACROSS THE GRACE,
// PROVES IT GONE: the compute is recorded gone on that absence, and the session ends.
func TestASessionWhoseVMMVanishedEnds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// AN IDLE TIMEOUT PAST THE TEST, so only the absence can end it.
	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 30 * time.Minute})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandWorkspaceFind] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	}
	h.wire.mu.Unlock()

	// ONE ABSENCE PROVES NOTHING, and a second inside the grace proves nothing either.
	h.advance(time.Minute)
	h.pass(t)

	h.advance(time.Minute)
	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateRunning {
		t.Fatalf("after two absences inside the grace the session reads %s, want running", got.State)
	}

	// THE SECOND, ACROSS THE GRACE, IS THE PROOF.
	h.advance(3 * time.Minute)
	h.pass(t)

	got := h.session(t, s.ID)

	cmp, err := h.a.WorkspaceCompute(t.Context(), got.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.State != browser.StateReleased || cmp.GoneProof != workspace.ProofInventoryAbsent {
		t.Errorf("a session whose VMM vanished reads %s with its compute %s (%s), want released on the absence",
			got.State, cmp.Phase, cmp.GoneProof)
	}
}

// A SESSION STARTS ONLY FROM A BROWSER GOLDEN OF AN IMAGE SERVER.BROWSERS NAMES: a
// repository's golden of the same image is never one, and with none published a start
// says so.
func TestASessionStartsOnlyFromAConfiguredBrowserGolden(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A REPOSITORY'S GOLDEN OF THE SAME IMAGE, published after the browser golden.
	h.advance(time.Minute)

	g, b, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 77, Image: image, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@r1", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err != nil {
		t.Fatalf("publish the repository's golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil || s.GoldenID != h.golden {
		t.Errorf("the session starts from golden %s (%v), want the browser golden %s", s.GoldenID, err, h.golden)
	}

	// AN IMAGE NO LONGER NAMED: no golden a session may start from.
	other, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{"other@verified"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err, ErrNoGolden) {
		t.Errorf("a start with no configured image's golden = %v, want ErrNoGolden", err)
	}
}

// THE NEWEST GOLDEN WINS WHERE EVERY ONE CAN BE PLACED.
func TestTheNewestPlaceableGoldenIsChosen(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.advance(time.Minute)

	g, err := h.c.BuildGolden(t.Context(), image, 2, 4*config.GiB, "test")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := h.a.WorkspaceCompute(t.Context(), g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g3", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), g.ID, host, workspace.CopyPresent)
	}

	if err != nil {
		t.Fatalf("publish the newer golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil || s.GoldenID != g.ID {
		t.Errorf("the session starts from golden %s (%v), want the newest %s", s.GoldenID, err, g.ID)
	}
}

// AN ANSWER THAT CARRIES NO OBSERVATION IS NO ABSENCE: a find answered OK with nothing
// in it starts the run of absences again, so two absences around it, across the grace,
// prove nothing.
func TestAFindThatSaysNothingIsNoAbsence(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 30 * time.Minute})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	var answers []nodeapi.CommandResult

	absent := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	answers = append(answers, absent, nodeapi.CommandResult{OK: true}, absent)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandWorkspaceFind] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		next := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}

		return next
	}
	h.wire.mu.Unlock()

	for range 3 {
		h.advance(90 * time.Second)

		_ = h.passed(t) //nolint:errcheck // the find that says nothing is a pass that says so
	}

	if got := h.session(t, s.ID); got.State != browser.StateRunning {
		t.Errorf("absences around a find that said nothing ended the session: %s", got.State)
	}
}

// A START'S ANSWER THAT SAYS NOTHING OF ITS BROWSER IS NO START: the session stays
// starting, charged, and is asked again.
func TestAStartThatSaysNothingOfItsBrowserIsNoStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Browser: &nodeapi.BrowserStarted{}}}
	}
	h.wire.mu.Unlock()

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := h.passed(t); err == nil {
		t.Error("a start that said nothing of its browser was a pass that said nothing")
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("a start that said nothing of its browser left the session %s, want starting", got.State)
	}
}

// A RELEASE ASKED WHILE A START IS IN FLIGHT KEEPS THE START IT PROVED: the session ran,
// so it ends released, with what its engine verified, and never as failed.
func TestAReleaseDuringAStartKeepsTheStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var id string

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		// THE APPLICATION ASKS FOR ITS RELEASE while the node is starting its browser.
		if err := h.a.RequestBrowserRelease(t.Context(), id, browser.ReleaseExplicit, "application"); err != nil {
			t.Errorf("RequestBrowserRelease: %v", err)
		}

		return aStartedBrowser(b)
	}
	h.wire.mu.Unlock()

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	id = s.ID

	h.pass(t)
	h.pass(t)

	got := h.session(t, s.ID)
	if got.State != browser.StateReleased || got.Launch != "launch-1" || got.Reason != browser.ReleaseExplicit {
		t.Errorf("a session released during its start reads %s launch %q for %q, want released with its launch",
			got.State, got.Launch, got.Reason)
	}
}

// A GOLDEN BUILT BEFORE THE SHAPE'S LIMITS WERE LOWERED STARTS NO NEW SESSION.
func TestAGoldenPastTheShapesLimitsStartsNoSession(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	narrower, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{image}, MaxVCPU: 1})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := narrower.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err, ErrNoGolden) {
		t.Errorf("a start under a lowered max_vcpu = %v, want ErrNoGolden", err)
	}
}

// AN INTERACTIVE SESSION'S IDLE TIMEOUT IS ITS OWN: it defaults to the interactive one,
// and may name up to its own ceiling, which another session may not.
func TestAnInteractiveSessionsIdleTimeoutIsItsOwn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if s.IdleTimeout != config.DefaultBrowserInteractiveIdleTimeout {
		t.Errorf("an interactive session idles for %s, want %s", s.IdleTimeout,
			config.DefaultBrowserInteractiveIdleTimeout)
	}

	long := config.DefaultBrowserMaxIdleTimeout + time.Minute

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true,
		IdleTimeout: long}); err != nil {
		t.Errorf("an interactive session of %s idle was refused: %v", long, err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: long}); !errors.Is(err,
		alloc.ErrBrowserRefused) {
		t.Errorf("a session of %s idle that is not interactive = %v, want refused", long, err)
	}

	past := config.DefaultBrowserMaxInteractiveIdleTimeout + time.Minute

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true,
		IdleTimeout: past}); !errors.Is(err, alloc.ErrBrowserRefused) {
		t.Errorf("an interactive session of %s idle = %v, want refused", past, err)
	}
}

// A SESSION NOT YET RECORDED RUNNING AT A SITE server.browsers.sites NO LONGER NAMES IS RELEASED
// (site_not_offered) and sent no start: one only placed ends failed with nothing asked of its
// node, and one whose start its node took (its compute recorded running, the session not) is
// stopped on its node's proof. One recorded running runs on until something else releases it.
func TestASessionAtASiteNoLongerOfferedIsReleasedBeforeItsStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	running, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if got := h.session(t, running.ID); got.State != browser.StateRunning {
		t.Fatalf("the first session reads %s, want running", got.State)
	}

	placed, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	taken, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// ITS START TAKEN: the compute recorded running, the session not, as a controller that
	// stopped between the two leaves it.
	cmp, err := h.a.WorkspaceCompute(t.Context(), taken.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	launches := h.wire.count(nodeapi.CommandBrowserLaunch)
	stops := h.wire.count(nodeapi.CommandWorkspaceDestroy)

	// THE HOST'S SITE ("", it names none) LEAVES THE LIST: the configuration now offers aws alone.
	h.c.cfg.Sites = []string{"aws"}

	h.pass(t)
	h.pass(t)

	for what, id := range map[string]string{"placed": placed.ID, "taken": taken.ID} {
		if got := h.session(t, id); got.Request != browser.RequestRelease ||
			got.Reason != browser.ReleaseSiteNotOffered {
			t.Errorf("the session %s at a site no longer offered reads %s, %q, want released as %s", what,
				got.Request, got.Reason, browser.ReleaseSiteNotOffered)
		}
	}

	if got := h.session(t, placed.ID); got.State != browser.StateFailed {
		t.Errorf("the session only placed reads %s once released, want failed", got.State)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != launches {
		t.Errorf("sessions at a site no longer offered were sent %d starts", n-launches)
	}

	// ONE STOP, the taken start's, on its node; the placed one needed none.
	if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != stops+1 {
		t.Errorf("%d stops were asked, want the taken start's alone", n-stops)
	}

	if got := h.session(t, running.ID); got.Request == browser.RequestRelease || got.State != browser.StateRunning {
		t.Errorf("the session running at a site no longer offered reads %s, %s, want it running on", got.State,
			got.Request)
	}
}
