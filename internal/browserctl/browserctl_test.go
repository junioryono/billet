package browserctl

import (
	"context"
	"encoding/json"
	"errors"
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
	answer  map[nodeapi.CommandKind]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult
	offline bool
}

func (w *fakeWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.offline || name != host {
		return nodeplane.WorkspaceTarget{}, false
	}

	return nodeplane.WorkspaceTarget{Node: host, Incarnation: holder, Wire: nodeapi.Version,
		Provider: config.ProviderFirecracker}, true
}

func (w *fakeWire) WorkspaceCommand(_ context.Context, _ string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, _ nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.asked = append(w.asked, kind)
	w.bodies = append(w.bodies, body)

	if answer, ok := w.answer[kind]; ok {
		return answer(body), holder, nil
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}, holder, nil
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
	a    *alloc.Allocator
	wire *fakeWire
	c    *Controller
	app  alloc.Application
	now  time.Time
	mu   sync.Mutex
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

// newHarness is a ledger with one host that runs browser sessions, a published browser
// golden it holds the fingerprint of, an application, and a controller over a fake wire
// under a clock the test moves.
func newHarness(t *testing.T) *harness {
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

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil, alloc.WithClock(h.clock))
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

	c, err := New(a, h.wire, cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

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

func (h *harness) pass(t *testing.T) {
	t.Helper()

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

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

	// THE START CARRIED THE SESSION AND ITS IDENTITY, LEARNING, AND OPEN EGRESS.
	h.wire.mu.Lock()
	body := h.wire.bodies[len(h.wire.bodies)-1]
	h.wire.mu.Unlock()

	if body.Browser == nil || body.Browser.Session != s.ID || !body.Browser.Learn || !body.Browser.Open ||
		body.Browser.Identity != got.Asked || body.Network != nil {
		t.Errorf("the start carried %+v", body.Browser)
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
	}{
		"idle":          {true, config.DefaultBrowserIdleTimeout + time.Second, browser.ReleaseIdleTimeout},
		"past its life": {true, config.DefaultBrowserLifetime + time.Second, browser.ReleaseAbsoluteTimeout},
		"never started": {false, config.DefaultBrowserStartTimeout + time.Second, browser.ReleaseFailedStart},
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
			if err := h.c.Pass(t.Context()); (err != nil) == tc.started {
				t.Fatalf("the first pass answered %v, for a start that answered %t", err, tc.started)
			}

			if tc.started {
				// KEPT ACTIVE until the idle case's own wait, so only the timeout under test is due.
				if err := h.a.RecordBrowserActivity(t.Context(), s.ID, h.clock()); err != nil {
					t.Fatalf("RecordBrowserActivity: %v", err)
				}
			}

			h.advance(tc.wait)

			if tc.want == browser.ReleaseAbsoluteTimeout {
				// ACTIVE TO THE END, so the deadline is what asks.
				if err := h.a.RecordBrowserActivity(t.Context(), s.ID, h.clock().Add(-time.Second)); err != nil {
					t.Fatalf("RecordBrowserActivity: %v", err)
				}
			}

			h.pass(t)

			got := h.session(t, s.ID)
			if got.Reason != tc.want || got.RequestedBy != controllerName {
				t.Fatalf("after %s the session's release reads %q by %q, want %q by the controller", tc.wait,
					got.Reason, got.RequestedBy, tc.want)
			}

			if !got.State.Terminal() || h.wire.count(nodeapi.CommandWorkspaceDestroy) == 0 {
				t.Errorf("the timed-out session reads %s after %d destroys; want it stopped and ended on the "+
					"host's proof", got.State, h.wire.count(nodeapi.CommandWorkspaceDestroy))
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

	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	if len(h.wire.bodies) == 0 || h.wire.bodies[len(h.wire.bodies)-1].Browser.Identity != s.Asked {
		t.Error("the start asked again did not send the session's own identity")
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
		alloc.ErrBrowserRefused) {
		t.Errorf("a start naming a guest's field = %v, want ErrBrowserRefused", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 48 * time.Hour}); !errors.Is(
		err, alloc.ErrBrowserRefused) {
		t.Errorf("a start past the idle ceiling = %v, want ErrBrowserRefused", err)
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
