package browserctl

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
)

// keepAliveProbe is the probe the tests' keep-alives ask.
var keepAliveProbe = browser.KeepAliveProbe{URL: "https://app.example/account", SignedIn: "#account",
	SignedOut: "form#login"}

// probedAs answers a probe with answer and reason.
func probedAs(answer browser.SignIn, reason browser.RunReason) func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
			Probed: &nodeapi.BrowserProbed{Answer: string(answer), Reason: string(reason)}}}
	}
}

// newKeepAliveHarness is the context harness keeping its contexts alive, its context READY
// from a person's persisting session, and its keep-alive set.
func newKeepAliveHarness(t *testing.T) *contextHarness {
	t.Helper()

	h := newContextHarness(t)

	cfg := &config.BrowsersConfig{GoldenImages: []string{image}, Contexts: &config.BrowserContextsConfig{
		Store: config.BrowserContextStore{Directory: "/unused"}, SaveTimeout: "2m",
		KeepAlive: &config.BrowserKeepAliveConfig{}}}

	c, err := New(h.a, h.wire, cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithProfiles(h.profiles))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if v := h.view(t); v.Status != browser.StatusReady {
		t.Fatalf("the context reads %s before its keep-alive, want READY", v.Status)
	}

	if _, err := h.c.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: 6 * time.Hour, Probe: keepAliveProbe, By: "application test"}); err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}

	return h
}

// keepAlive is the harness's context's keep-alive and its newest run.
func (h *contextHarness) keepAlive(t *testing.T) (browser.KeepAlive, *browser.KeepAliveRun) {
	t.Helper()

	k, run, err := h.c.KeepAliveOf(t.Context(), h.app.ID, h.context.ID)
	if err != nil {
		t.Fatalf("KeepAliveOf: %v", err)
	}

	return k, run
}

// runSlot moves the clock to the keep-alive's slot and passes until its run's session has
// ended, answering the session its run started.
func (h *contextHarness) runSlot(t *testing.T) browser.Session {
	t.Helper()

	k, _ := h.keepAlive(t)
	if d := k.NextAt.Sub(h.clock()); d > 0 {
		h.advance(d)
	}

	h.pass(t)

	_, run := h.keepAlive(t)
	if run == nil || run.SessionID == "" {
		t.Fatalf("the slot started no session: %+v", run)
	}

	for range 6 {
		if s := h.session(t, run.SessionID); !s.Open() {
			return s
		}

		h.pass(t)
	}

	t.Fatalf("the keep-alive session %s did not end", run.SessionID)

	return browser.Session{}
}

// needsSignIn is how many context.needs_sign_in the application's log holds.
func (h *contextHarness) needsSignIn(t *testing.T) int {
	t.Helper()

	return h.eventsOfType(t, appevent.ContextNeedsSignIn)
}

// eventsOfType is how many events of kind the application's log holds.
func (h *contextHarness) eventsOfType(t *testing.T, kind appevent.Type) int {
	t.Helper()

	logged, err := h.a.ApplicationEventsAfter(t.Context(), h.app.ID, 0, 1000)
	if err != nil {
		t.Fatalf("ApplicationEventsAfter: %v", err)
	}

	n := 0

	for _, e := range logged {
		if e.Type == kind {
			n++
		}
	}

	return n
}

// A KEEP-ALIVE SAVES ONLY A PROVED SIGN-IN (#1032): its session is billet's (no key),
// started and probed only on a node that probes, within the probe's bound; a sign-in is
// saved as a new READY version and the session released for the keep-alive.
func TestAKeepAliveSavesAProvedSignIn(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedIn, "")

	before := h.view(t).Ready.ID
	s := h.runSlot(t)

	if s.KeyID != "" || s.KeepAliveRun == "" || s.Reason != browser.ReleaseKeepAlive || !s.Persist {
		t.Errorf("the keep-alive's session reads key %q, run %q, released for %q, persisting %t", s.KeyID,
			s.KeepAliveRun, s.Reason, s.Persist)
	}

	_, launchFence, _ := h.wire.lastOf(nodeapi.CommandBrowserLaunch)

	probe, fence, asked := h.wire.lastOf(nodeapi.CommandBrowserProbe)
	if !asked || probe.Browser == nil || probe.Browser.Probe == nil || probe.Browser.Session != s.ID ||
		*probe.Browser.Probe != (nodeapi.BrowserProbe{URL: keepAliveProbe.URL, SignedIn: keepAliveProbe.SignedIn,
			SignedOut: keepAliveProbe.SignedOut, Within: config.DefaultKeepAliveProbeTimeout.Milliseconds()}) ||
		fence.MinWire != nodeapi.VersionBrowserProbe ||
		fence.ProbeBy.Sub(h.clock()) != time.Duration(probe.Browser.Probe.Within)*time.Millisecond+30*time.Second ||
		launchFence.MinWire != nodeapi.VersionBrowserProbe {
		t.Fatalf("the probe asked %+v at %+v, its launch at wire %d", probe.Browser, fence, launchFence.MinWire)
	}

	if v := h.view(t); v.Ready == nil || v.Ready.ID == before || v.Ready.SessionID != s.ID {
		t.Errorf("a proved sign-in saved %+v, want a new READY version of the keep-alive's session", v.Ready)
	}

	if k, run := h.keepAlive(t); k.SignIn != browser.SignInSignedIn || run.Answer != browser.SignInSignedIn ||
		run.EndedAt.IsZero() || h.needsSignIn(t) != 0 {
		t.Errorf("after a sign-in the keep-alive reads %+v, its run %+v", k, run)
	}
}

// A SIGN-OUT IS NEVER SAVED, AND SAID ONCE: the READY version its end user signed in to is
// kept, context.needs_sign_in is raised, and the next slot waits for a newer version
// rather than starting a session that would find the same.
func TestAKeepAliveNeverSavesASignOutAndSaysItOnce(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedOut, "")

	before := h.view(t).Ready.ID
	saves := h.wire.count(nodeapi.CommandBrowserSave)
	s := h.runSlot(t)

	if h.wire.count(nodeapi.CommandBrowserSave) != saves || h.view(t).Ready.ID != before ||
		!strings.Contains(s.Detail, "proved no sign-in") {
		t.Errorf("a sign-out asked %d saves and left READY %s (was %s); the session says %q",
			h.wire.count(nodeapi.CommandBrowserSave)-saves, h.view(t).Ready.ID, before, s.Detail)
	}

	if n := h.needsSignIn(t); n != 1 {
		t.Fatalf("a sign-out told context.needs_sign_in %d times, want once", n)
	}

	// A SAVE DECLINED IS NO SAVE LOST: the session does not say it lost one, and nothing
	// is told failed.
	if s.SaveLost() || h.eventsOfType(t, appevent.ContextSaveFailed) != 0 {
		t.Errorf("a declined save reads lost (%t), or was told failed %d times", s.SaveLost(),
			h.eventsOfType(t, appevent.ContextSaveFailed))
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	if k, run := h.keepAlive(t); run.SessionID != "" || run.Reason != browser.RunSignedOutWait ||
		!k.NextAt.After(h.clock()) || h.needsSignIn(t) != 1 {
		t.Errorf("the slot after a sign-out ran %+v, the keep-alive %+v", run, k)
	}
}

// AN UNKNOWN NEITHER SAVES NOR ASKS THE END USER: it backs off and tries again; a reason
// no asking again changes (an engine that does not probe) pauses the keep-alive.
func TestAKeepAlivesUnknownBacksOffAndNotOfferedPauses(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInUnknown, browser.RunNeither)

	before := h.view(t).Ready.ID
	h.runSlot(t)

	k, run := h.keepAlive(t)
	if run.Answer != browser.SignInUnknown || run.Reason != browser.RunNeither || k.Attempts != 1 ||
		k.Paused != "" || k.NextAt.After(h.clock().Add(browser.RetryAfter(0, k.Every))) ||
		h.view(t).Ready.ID != before || h.needsSignIn(t) != 0 {
		t.Fatalf("after an unknown the keep-alive reads %+v, its run %+v", k, run)
	}

	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInUnknown, browser.RunNotOffered)
	h.runSlot(t)

	if k, _ := h.keepAlive(t); k.Paused != browser.RunNotOffered || h.needsSignIn(t) != 0 {
		t.Fatalf("after not_offered the keep-alive reads %+v", k)
	}

	// PAUSED, NOTHING FIRES.
	h.advance(30 * 24 * time.Hour)

	launches := h.wire.count(nodeapi.CommandBrowserLaunch)
	h.pass(t)

	if h.wire.count(nodeapi.CommandBrowserLaunch) != launches {
		t.Error("a paused keep-alive started a session")
	}
}

// AN ANSWER THAT IS NOT A PROBE'S IS NO ANSWER: asked again within its bound, then the
// session released and its run ended unknown, never signed in, and nothing saved.
func TestAKeepAliveProbeThatNeverAnswersEndsUnknown(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs("maybe", "")

	before := h.view(t).Ready.ID

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)
	h.pass(t)

	// WITHIN ITS BOUND, ASKED AGAIN AND NOT RELEASED.
	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "not one a probe gives") {
		t.Fatalf("a probe answered with no answer: %v", err)
	}

	_, run := h.keepAlive(t)
	if s := h.session(t, run.SessionID); s.Request == browser.RequestRelease {
		t.Fatal("a keep-alive session was released while its probe was still within its bound")
	}

	h.advance(2 * config.DefaultKeepAliveProbeTimeout)

	// EACH PASS MAY ANSWER THE PROBE'S REFUSAL until the session is released.
	for range 4 {
		if err := h.passed(t); err != nil {
			t.Logf("a pass past the probe's bound: %v", err)
		}
	}

	_, run = h.keepAlive(t)
	if s := h.session(t, run.SessionID); s.Open() || run.Answer != browser.SignInUnknown ||
		run.Reason != browser.RunNotRun || h.view(t).Ready.ID != before {
		t.Errorf("a probe that never answered left its session %s and its run %+v", s.State, run)
	}
}

// A SLOT WHOSE CONTEXT IS HELD BY ITS WRITER IS SKIPPED, recorded with why, and the next is
// counted from it; nothing is started beside the writer.
func TestAKeepAliveSkipsASlotItsContextsWriterHolds(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	if run == nil || run.SessionID != "" || run.Reason != browser.RunLocked || !after.NextAt.After(k.NextAt) {
		t.Errorf("a slot under its context's writer ran %+v, the keep-alive %+v", run, after)
	}
}

// A KEEP-ALIVE IS SET ONLY WITHIN THE CONFIGURATION, OF A PROBE OVER HTTPS, and not at all
// where none is configured.
func TestAKeepAliveIsSetOnlyAsConfigured(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	for _, req := range []KeepAliveRequest{
		{Every: time.Hour, Probe: keepAliveProbe},
		{Every: 31 * 24 * time.Hour, Probe: keepAliveProbe},
		{Every: 6 * time.Hour, Probe: browser.KeepAliveProbe{URL: "http://app.example/", SignedIn: "a", SignedOut: "b"}},
		{Every: 6 * time.Hour, Probe: browser.KeepAliveProbe{URL: "https://app.example/", SignedIn: "a", SignedOut: "a"}},
	} {
		req.ApplicationID, req.ContextID, req.By = h.app.ID, h.context.ID, "application test"

		if _, err := h.c.SetKeepAlive(t.Context(), req); !errors.Is(err, alloc.ErrKeepAliveRefused) {
			t.Errorf("SetKeepAlive(%s, %s) = %v, want refused", req.Every, req.Probe.URL, err)
		}
	}

	bare, err := New(h.a, h.wire, &config.BrowsersConfig{GoldenImages: []string{image}}, nil, WithClock(h.clock))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := bare.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: 6 * time.Hour, Probe: keepAliveProbe, By: "application test"}); !errors.Is(err,
		ErrKeepAliveNotConfigured) {
		t.Errorf("a keep-alive with none configured = %v", err)
	}
}

// THE CONFIGURATION'S BOUND ON A PROBE IS THE ENGINE'S: a probe_timeout the configuration
// takes is one every node and engine runs.
func TestTheProbeTimeoutsBoundIsTheEngines(t *testing.T) {
	t.Parallel()

	if config.MaxBrowserProbeTimeout != guestbrowser.MaxProbeWithin ||
		config.MinBrowserProbeTimeout != guestbrowser.MinProbeWithin ||
		config.DefaultKeepAliveProbeTimeout < guestbrowser.MinProbeWithin {
		t.Errorf("the configuration bounds a probe at %s (default %s), the engine at %s to %s",
			config.MaxBrowserProbeTimeout, config.DefaultKeepAliveProbeTimeout, guestbrowser.MinProbeWithin,
			guestbrowser.MaxProbeWithin)
	}
}

// A SLOT A QUOTA REFUSED IS TRIED AGAIN AFTER THE BACK-OFF, not a whole interval later, and
// counts toward it: the application's concurrent sessions taken, its keep-alive's slot is
// skipped for the quota, its next slot ten minutes on and a jitter's quarter of it at most.
func TestAKeepAliveSlotAQuotaRefusedIsTriedAgainSoon(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	for range 3 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	retry := browser.RetryAfter(0, k.Every)

	if run == nil || run.SessionID != "" || run.Reason != browser.RunQuota || after.Attempts != 1 ||
		after.NextAt.Before(h.clock().Add(retry)) || after.NextAt.After(h.clock().Add(retry+retry/4)) {
		t.Errorf("a slot the quota refused ran %+v; the keep-alive is %+v, want its next slot %s on", run, after,
			retry)
	}
}
