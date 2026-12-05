package alloc

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

const browserImage = "browser-image"

// newBrowserAllocator is newWorkspaceAllocator's host registered at the browser
// sessions' wire, saying it runs them, under the clock now.
func newBrowserAllocator(t *testing.T, now func() time.Time) (*Allocator, int64) {
	t.Helper()

	opts := []Option{}
	if now != nil {
		opts = append(opts, WithClock(now))
	}

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, opts...)

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = BrowserPublicWireVersion, BrowserPublicWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.RunsBrowsers = true, true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, epoch
}

// publishedBrowserGolden builds, captures and publishes a browser golden of 2 vCPU and
// 4 GiB through every step the controller takes, and records the host's fingerprint.
func publishedBrowserGolden(t *testing.T, a *Allocator, nodeEpoch int64) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Kind: workspace.GoldenBrowser, Image: browserImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if g.Scope != workspace.BrowserScope(browserImage) || g.RepositoryID != 0 {
		t.Fatalf("a browser golden was recorded with scope %q and repository %d", g.Scope, g.RepositoryID)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, evidenceFor(g, b.ID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, nodeEpoch, browserImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	return goldenOf(t, a, g.ID)
}

// aSessionRequest asks for a session of app from g.
func aSessionRequest(app Application, g workspace.Golden) BrowserSessionRequest {
	return BrowserSessionRequest{ApplicationID: app.ID, GoldenID: g.ID, Asked: `{"locale":"en-US"}`, Learn: true,
		IdleTimeout: 5 * time.Minute, Lifetime: time.Hour, StartWithin: 2 * time.Minute}
}

func sessionOf(t *testing.T, a *Allocator, id string) browser.Session {
	t.Helper()

	s, err := a.BrowserSession(t.Context(), id)
	if err != nil {
		t.Fatalf("BrowserSession: %v", err)
	}

	return s
}

// startedSession creates a session and records its compute running and its start, as
// the controller does.
func startedSession(t *testing.T, a *Allocator, app Application, g workspace.Golden) (browser.Session,
	workspace.Compute,
) {
	t.Helper()

	ctx := t.Context()

	s, c, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	epoch := launchedAndRunning(t, a, c.ID, c.Epoch)

	if err := a.MarkBrowserStarted(ctx, s.ID, s.Epoch, BrowserStarted{Launch: "l1", Product: "Chrome/1",
		Identity: `{"locale":"en-US"}`, RestoreMillis: 3000, StartMillis: 4000}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	c.Epoch = epoch

	return sessionOf(t, a, s.ID), c
}

// A SESSION IS CHARGED TO ITS HOST'S ROOM FROM THE MOMENT IT IS CREATED, its release
// asked frees nothing, and only its compute's proof ends it and gives the room back.
func TestABrowserSessionEndsOnlyOnItsComputesProof(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	if got := headroom(t, a, "small"); got != 4 {
		t.Fatalf("before a session the tier has room for %d, want 4", got)
	}

	s, c := startedSession(t, a, app, g)
	if s.State != browser.StateRunning || s.Launch != "l1" || s.Identity == "" || s.StartMillis != 4000 {
		t.Fatalf("a started session reads %+v", s)
	}

	if got := headroom(t, a, "small"); got != 3 {
		t.Fatalf("with a session the tier has room for %d, want 3", got)
	}

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application "+app.ID); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	// ASKED IS NOT ENDED: the room stays charged, and the session counts.
	if got := sessionOf(t, a, s.ID); got.State != browser.StateReleasing || got.Reason != browser.ReleaseExplicit {
		t.Fatalf("a session asked to release reads %s for %q, want releasing for explicit", got.State, got.Reason)
	}

	if got := headroom(t, a, "small"); got != 3 {
		t.Fatalf("a release asked gave the room back: the tier has room for %d, want 3", got)
	}

	stopping, err := a.MarkComputeStopping(t.Context(), c.ID, c.Epoch)
	if err != nil {
		t.Fatalf("MarkComputeStopping: %v", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, stopping, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.State != browser.StateReleased || got.EndedAt.IsZero() {
		t.Errorf("a session whose compute was proved gone reads %s ended %v, want released", got.State, got.EndedAt)
	}

	if got := headroom(t, a, "small"); got != 4 {
		t.Errorf("after the proof the tier has room for %d, want 4", got)
	}
}

// A SESSION WHOSE START PROVED NOTHING STARTED FAILED, and one whose compute ended
// before its start was recorded failed too: neither ran for its application.
func TestASessionThatNeverRanFailed(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, c, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.MarkComputeRefused(t.Context(), c.ID, c.Epoch, "no golden here", true); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	got := sessionOf(t, a, s.ID)
	if got.State != browser.StateFailed || !strings.Contains(got.Detail, "no golden here") {
		t.Errorf("a session whose start was refused reads %s (%q), want failed with why", got.State, got.Detail)
	}

	// THE HOST THAT LOST THE GOLDEN IS RECORDED SO, as a workspace's start records it.
	copies, err := a.GoldenCopies(t.Context(), g.ID)
	if err != nil {
		t.Fatalf("GoldenCopies: %v", err)
	}

	if copies[wsHost] != workspace.CopyRemoved {
		t.Errorf("a browser start refused for its golden left the host's copy %q, want removed", copies[wsHost])
	}
}

// A RELEASE ASKED WHILE THE SESSION STARTED IS CARRIED OUT AT ONCE: the start is
// recorded, and the session goes to releasing, never running.
func TestAReleaseAskedWhileStartingIsCarriedOut(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, c, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseOperator, "operator"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.State != browser.StateStarting || got.Request != browser.RequestRelease {
		t.Fatalf("a starting session asked to release reads %s with request %q", got.State, got.Request)
	}

	launchedAndRunning(t, a, c.ID, c.Epoch)

	if err := a.MarkBrowserStarted(t.Context(), s.ID, sessionOf(t, a, s.ID).Epoch,
		BrowserStarted{Launch: "l1"}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.State != browser.StateReleasing || got.Reason != browser.ReleaseOperator {
		t.Errorf("a session started after its release was asked reads %s for %q, want releasing for operator",
			got.State, got.Reason)
	}

	// ASKED AGAIN, THE FIRST REASON STANDS.
	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease again: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.Reason != browser.ReleaseOperator {
		t.Errorf("a release asked again changed its reason to %q", got.Reason)
	}
}

// CONCURRENT STARTS NEVER EXCEED THE APPLICATION'S CONCURRENCY QUOTA: the count and
// the insert are one transaction, as escrow's headroom and insert are.
func TestConcurrentSessionsNeverExceedTheQuota(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	three := 3
	if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{ConcurrentSessions: &three},
		appCeilings, "operator ops"); err != nil {
		t.Fatalf("SetApplicationQuotas: %v", err)
	}

	const attempts = 16

	var (
		wg               sync.WaitGroup
		granted, refused atomic.Int32
	)

	for range attempts {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))

			var exceeded *application.Exceeded

			switch {
			case err == nil:
				granted.Add(1)
			case errors.As(err, &exceeded) && exceeded.Which == application.QuotaConcurrentSessions:
				refused.Add(1)
			default:
				t.Errorf("CreateBrowserSession: %v", err)
			}
		}()
	}

	wg.Wait()

	// THE HOST HAS ROOM FOR FOUR, so the quota is what stops the fourth.
	if granted.Load() != 3 || refused.Load() != attempts-3 {
		t.Errorf("granted %d and refused %d of %d, want exactly 3 granted", granted.Load(), refused.Load(),
			attempts)
	}
}

// THE RATE QUOTA COUNTS THE LAST MINUTE: a start past it is refused with how long
// until one leaves, and admitted once it has.
func TestTheRateQuotaCountsTheLastMinute(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newBrowserAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	two := 2
	if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{SessionsPerMinute: &two},
		appCeilings, "operator ops"); err != nil {
		t.Fatalf("SetApplicationQuotas: %v", err)
	}

	for range 2 {
		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil {
			t.Fatalf("CreateBrowserSession: %v", err)
		}

		now = now.Add(10 * time.Second)
	}

	_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))

	var exceeded *application.Exceeded
	if !errors.As(err, &exceeded) || exceeded.Which != application.QuotaSessionsPerMinute ||
		exceeded.RetryAfter != 40*time.Second {
		t.Fatalf("a third start in the minute = %v, want the rate quota with 40s to wait", err)
	}

	// THE WHOLE MINUTE: at 59s the oldest is still in it.
	now = now.Add(39 * time.Second)

	if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.As(err, &exceeded) {
		t.Fatalf("a third start 59s after the first = %v, want the rate quota", err)
	}

	// AT EXACTLY THE MINUTE IT ADVERTISED, the oldest has left it.
	now = now.Add(time.Second)

	if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil {
		t.Errorf("a start a minute after the oldest = %v, want it admitted", err)
	}
}

// A SESSION IS PLACED ONLY WHERE IT CAN RUN, FROM A BROWSER GOLDEN ONLY, AND A BROWSER
// GOLDEN STARTS NO WORKSPACE: a host that did not say it runs sessions, or said it
// below their wire, is placed none, and the golden kinds never cross.
func TestASessionIsPlacedOnlyWhereItCanRun(t *testing.T) {
	t.Run("a host that does not run sessions", func(t *testing.T) {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserPublicWireVersion, BrowserPublicWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.Is(err,
			ErrNoCapacity) {
			t.Errorf("a session on a host that runs none = %v, want ErrNoCapacity", err)
		}
	})

	t.Run("a host that runs sessions and no workspace", func(t *testing.T) {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserPublicWireVersion, BrowserPublicWireVersion
		reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, wsStore, true

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		// A SESSION TAKES NO CHECKOUT, so a host that runs no workspace may run one.
		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil {
			t.Errorf("a session on a host that runs sessions and no workspace = %v, want it placed", err)
		}
	})

	// A HOST THAT RUNS SESSIONS BUT WOULD NOT REFUSE ONE WHAT A WORKSPACE IS (#1469) is placed
	// none: below its wire a node refuses the start's network, or runs one said open.
	t.Run("a host below the wire that refuses a session what a workspace is", func(t *testing.T) {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserPublicWireVersion-1, BrowserPublicWireVersion-1
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.Is(err,
			ErrNoCapacity) {
			t.Errorf("a session on a host at wire %d = %v, want ErrNoCapacity", BrowserPublicWireVersion-1, err)
		}
	})

	t.Run("a host saying it below the wire", func(t *testing.T) {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserWireVersion-1, BrowserWireVersion-1
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.Is(err,
			ErrNoCapacity) {
			t.Errorf("a session on a host below the wire = %v, want ErrNoCapacity", err)
		}

		// WHAT IT SAID IS RECORDED AS NOTHING: a claim from below the wire runs no session.
		nodes, err := a.WorkspaceNodes(t.Context())
		if err != nil {
			t.Fatalf("WorkspaceNodes: %v", err)
		}

		for _, n := range nodes {
			if n.Name == wsHost && n.Browsers {
				t.Error("a host registered below the wire is recorded as running browser sessions")
			}
		}
	})

	t.Run("the kinds never cross", func(t *testing.T) {
		a, epoch := newBrowserAllocator(t, nil)
		app := newApp(t, a)
		browserGolden := publishedBrowserGolden(t, a, epoch)
		repoGolden := publishedGolden(t, a, epoch)

		if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, repoGolden)); !errors.Is(err,
			ErrBrowserRefused) {
			t.Errorf("a session from a repository's golden = %v, want ErrBrowserRefused", err)
		}

		_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: "crossed", GoldenID: browserGolden.ID, CreatedBy: "test",
		})
		if !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "repository's") {
			t.Errorf("a workspace from a browser golden = %v, want ErrWorkspaceRefused for its kind", err)
		}
	})
}

// A SESSION IS ASKED ONLY OF WHAT BILLET OFFERS: an application that stands, a fresh
// profile, an identity and bounds it keeps.
func TestOnlyASessionBilletOffersIsRecorded(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	for name, edit := range map[string]func(*BrowserSessionRequest){
		"a context by name":    func(r *BrowserSessionRequest) { r.ContextID = "user-1" },
		"a persist of nothing": func(r *BrowserSessionRequest) { r.Persist, r.SaveTimeout = true, time.Minute },
		"an unbounded save": func(r *BrowserSessionRequest) {
			r.ContextID, r.Persist = strings.Repeat("c", 32), true
		},
		"no identity":         func(r *BrowserSessionRequest) { r.Asked = "" },
		"no idle timeout":     func(r *BrowserSessionRequest) { r.IdleTimeout = 0 },
		"no start bound":      func(r *BrowserSessionRequest) { r.StartWithin = 0 },
		"an application name": func(r *BrowserSessionRequest) { r.ApplicationID = "backend" },
	} {
		req := aSessionRequest(app, g)
		edit(&req)

		if _, _, err := a.CreateBrowserSession(t.Context(), req); !errors.Is(err, ErrBrowserRefused) {
			t.Errorf("a session with %s = %v, want ErrBrowserRefused", name, err)
		}
	}

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.Is(err,
		ErrApplicationRemoved) {
		t.Errorf("a session of a removed application = %v, want ErrApplicationRemoved", err)
	}

	if got := usedOf(t, a); got.VCPU != 0 {
		t.Errorf("refused sessions charged %d vCPU", got.VCPU)
	}
}

// A BROWSER GOLDEN IS NOT REMOVED UNDER AN OPEN SESSION: retired, its removal waits
// until the session's compute is proved gone.
func TestABrowserGoldenIsNotRemovedUnderASession(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	_, c := startedSession(t, a, app, g)

	if err := a.RetireGolden(t.Context(), g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(t.Context(), g.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("removal under an open session = %v, want ErrWorkspaceRefused", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.BeginGoldenRemoval(t.Context(), g.ID); err != nil {
		t.Errorf("removal once the session's compute is gone = %v, want it begun", err)
	}
}

// A NODE BELOW THE BROWSER SESSIONS' WIRE IS REFUSED ON A HOST HOLDING A SESSION'S VMM
// it was asked to start, which it would neither recover nor dial; one never asked of
// the host holds it to nothing.
func TestANodeThatDoesNotKnowSessionsIsRefusedWhereOneRuns(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	older := testRegistration(wsHost, config.ProviderFirecracker)
	older.VCPU, older.Memory = 8, 16*config.GiB
	older.WireMax, older.WireVersion = BrowserWireVersion-1, BrowserWireVersion-1
	older.RunsWorkspaces, older.BuildsGoldens, older.GoldenStore = true, true, wsStore

	_, c, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if _, err := a.RegisterNode(t.Context(), older); err != nil {
		t.Fatalf("a node below the wire, over a session's compute only placed, = %v, want it registered", err)
	}

	if _, err := a.MarkComputeLaunching(t.Context(), c.ID, c.Epoch, wsHolder); err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	_, err = a.RegisterNode(t.Context(), older)
	if !errors.Is(err, ErrWorkspacesHeld) || !strings.Contains(err.Error(), "below 66") {
		t.Errorf("a node below the wire over a session's VMM = %v, want ErrWorkspacesHeld below 66", err)
	}
}

// A TIMEOUT ASKS ONLY WHILE IT IS DUE: a release asked for idleness of a session used
// since the caller read it records nothing.
func TestATimeoutNoLongerDueAsksNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newBrowserAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, _ := startedSession(t, a, app, g)

	now = now.Add(4 * time.Minute)

	if err := a.RecordBrowserActivity(t.Context(), s.ID, now); err != nil {
		t.Fatalf("RecordBrowserActivity: %v", err)
	}

	now = now.Add(2 * time.Minute)

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseIdleTimeout, "controller"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.Request != browser.RequestNone {
		t.Errorf("an idle release of a session used two minutes ago was recorded: %q", got.Reason)
	}

	// AN APPLICATION'S RELEASE IS NEVER JUDGED BY TIME.
	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.Reason != browser.ReleaseExplicit {
		t.Errorf("an application's release reads %q", got.Reason)
	}
}

// A BROWSER GOLDEN'S IMAGE IS ONE ITS SCOPE CAN BE RECORDED FOR.
func TestABrowserGoldensImageFitsItsScope(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)

	_, _, err := a.RequestGoldenBuild(t.Context(), GoldenBuildRequest{Kind: workspace.GoldenBrowser,
		Image: strings.Repeat("i", config.MaxBrowserImage+1), VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
	if !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a browser golden of an image too long for its scope = %v, want ErrWorkspaceRefused", err)
	}
}

// THE TIMEOUT RECORDED IS THE ONE DUE WHEN IT IS RECORDED: a release asked for one that
// has since given way to another records the other, and never nothing.
func TestTheTimeoutRecordedIsTheOneDueNow(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newBrowserAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	req := aSessionRequest(app, g)
	req.Lifetime, req.StartWithin = 30*time.Second, 31*time.Second

	s, _, err := a.CreateBrowserSession(t.Context(), req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	// ASKED FOR ITS LIFETIME AT 30.5s, RECORDED AT 31s, when its start bound is due first.
	now = now.Add(31 * time.Second)

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseAbsoluteTimeout, "controller"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.Request != browser.RequestRelease || got.Reason != browser.ReleaseFailedStart {
		t.Errorf("a release asked as one timeout gave way to another reads %q for %q, want release for failed_start",
			got.Request, got.Reason)
	}
}

// A GOLDEN RETIRED SINCE A START CHOSE IT HAS NO ROOM FOR A SESSION, which the start asks
// of its next golden: never a refusal of what the request asked.
func TestARetiredGoldenHasNoRoomForASession(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	if err := a.RetireGolden(t.Context(), g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrBrowserRefused) {
		t.Errorf("a session of a retired golden = %v, want ErrNoCapacity", err)
	}
}

// A BROWSER GOLDEN IS BUILT ONLY AT A SITE ITS SESSIONS RUN AT (server.browsers.sites): one built
// elsewhere would be kept in a store no session there restores from. A repository's golden is
// built anywhere, as before.
func TestABrowserGoldenIsBuiltOnlyAtASiteSessionsRunAt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		site   string
		kind   workspace.GoldenKind
		placed bool
	}{
		"a browser golden at a site sessions run at":    {"aws", workspace.GoldenBrowser, true},
		"a browser golden at another site":              {"home", workspace.GoldenBrowser, false},
		"a repository's golden at a site sessions skip": {"home", workspace.GoldenRepository, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
				[]config.Tier{tier("small", 2, 4*config.GiB)}, WithBrowserSites([]string{"aws"}))

			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory, reg.Site = 8, 16*config.GiB, c.site
			reg.WireMax, reg.WireVersion = BrowserWireVersion, BrowserWireVersion
			reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

			if _, err := a.RegisterNode(t.Context(), reg); err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			req := GoldenBuildRequest{Kind: c.kind, Image: browserImage, VCPU: 2, Memory: 4 * config.GiB,
				RequestedBy: "operator"}
			if c.kind == workspace.GoldenRepository {
				req.Scope, req.RepositoryID = "acme/test", 1
			}

			_, _, err := a.RequestGoldenBuild(t.Context(), req)

			switch {
			case c.placed && err != nil:
				t.Errorf("a %s golden's build on a host at %q = %v, want it placed", c.kind, c.site, err)
			case !c.placed && (!errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "server.browsers.sites")):
				t.Errorf("a %s golden's build on a host at %q = %v, want no capacity naming server.browsers.sites",
					c.kind, c.site, err)
			}
		})
	}
}

// A SESSION IS PLACED ONLY AT A SITE server.browsers.sites NAMES: every site when it names none,
// and otherwise its host's registered site must be one of them, a host that names no site
// among the refused; a refusal says which key refused it.
func TestASessionIsPlacedOnlyAtTheSitesItRunsAt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		sites  []string
		site   string
		placed bool
	}{
		"every site":              {nil, "home", true},
		"a site it names":         {[]string{"aws"}, "aws", true},
		"a site it does not name": {[]string{"aws"}, "home", false},
		"a host naming no site":   {[]string{"aws"}, "", false},
		// A LIST NAMING NO SITE, which validation refuses, still offers no unsited host.
		"no site, a list naming none": {[]string{"aws", ""}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
				[]config.Tier{tier("small", 2, 4*config.GiB)}, WithBrowserSites(c.sites))

			// ITS GOLDEN IS BUILT WHERE SESSIONS RUN, as a browser golden is held to; the host then
			// registers at the site under test, nothing charged to it by then.
			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory, reg.Site = 8, 16*config.GiB, "aws"
			reg.WireMax, reg.WireVersion = BrowserPublicWireVersion, BrowserPublicWireVersion
			reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
			reg.SuspendsWorkspaces, reg.RunsBrowsers = true, true

			epoch, err := a.RegisterNode(t.Context(), reg)
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			g := publishedBrowserGolden(t, a, epoch)
			app := newApp(t, a)

			reg.Site = c.site
			if epoch, err = a.RegisterNode(t.Context(), reg); err == nil {
				err = a.RecordNodeFingerprint(t.Context(), wsHost, epoch, browserImage, wsFingerprint)
			}

			if err != nil {
				t.Fatalf("register at %q: %v", c.site, err)
			}

			_, _, err = a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))

			switch {
			case c.placed && err != nil:
				t.Errorf("a session on a host at %q = %v, want it placed", c.site, err)
			case !c.placed && (!errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "server.browsers.sites")):
				t.Errorf("a session on a host at %q = %v, want no capacity naming server.browsers.sites", c.site, err)
			}
		})
	}
}
