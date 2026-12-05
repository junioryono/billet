package browserctl

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// ErrKeepAliveNotConfigured is a keep-alive asked of a control plane whose
// server.browsers.contexts.keep_alive is absent.
var ErrKeepAliveNotConfigured = errors.New("browserctl: this control plane keeps no browser context alive " +
	"(server.browsers.contexts.keep_alive is not configured)")

// keepAliveSettings is the keep-alive in force, and whether one is configured.
func (r *Requests) keepAliveSettings() (config.KeepAliveSettings, bool) {
	if r.cfg == nil || r.cfg.Contexts == nil || r.cfg.Contexts.KeepAlive == nil {
		return config.KeepAliveSettings{}, false
	}

	return r.cfg.Contexts.KeepAlive.Settings(), true
}

// KeepAliveRequest is a keep-alive as an application asks it (#1032).
type KeepAliveRequest struct {
	ApplicationID, ContextID string
	Every                    time.Duration
	Probe                    browser.KeepAliveProbe
	By                       string
}

// SetKeepAlive records a context's keep-alive: its interval within the configured bounds,
// its probe held to the probe's grammar and to https, and its first slot one interval from
// now, spread across the window so keep-alives set together do not start together.
func (r *Requests) SetKeepAlive(ctx context.Context, req KeepAliveRequest) (browser.KeepAlive, error) {
	set, ok := r.keepAliveSettings()
	if !ok {
		return browser.KeepAlive{}, ErrKeepAliveNotConfigured
	}

	if req.Every < set.MinEvery || req.Every > set.MaxEvery {
		return browser.KeepAlive{}, fmt.Errorf("%w: an interval of %s is outside %s to %s, "+
			"server.browsers.contexts.keep_alive's min_every and max_every", alloc.ErrKeepAliveRefused, req.Every,
			set.MinEvery, set.MaxEvery)
	}

	if err := CheckKeepAliveProbe(req.Probe, set.ProbeTimeout); err != nil {
		return browser.KeepAlive{}, err
	}

	return r.alloc.SetKeepAlive(ctx, alloc.KeepAliveSet{
		ApplicationID: req.ApplicationID, ContextID: req.ContextID, Every: req.Every, Probe: req.Probe,
		NextAt: r.now().Add(req.Every + jitter(set.Window)), By: req.By,
	})
}

// CheckKeepAliveProbe holds an application's probe to the probe's grammar (which the plane,
// the node and the engine hold it to again) and to https alone: the engine's http is for a
// page on its own loopback, never an application's. A refusal names the part refused and
// never quotes it.
func CheckKeepAliveProbe(p browser.KeepAliveProbe, within time.Duration) error {
	if err := guestbrowser.CheckProbe(guestbrowser.Probe{URL: p.URL, SignedIn: p.SignedIn, SignedOut: p.SignedOut,
		Within: within}); err != nil {
		return fmt.Errorf("%w: %w", alloc.ErrKeepAliveRefused, err)
	}

	if u, err := url.Parse(p.URL); err != nil || u.Scheme != "https" {
		return fmt.Errorf("%w: a keep-alive's probe URL is an https one", alloc.ErrKeepAliveRefused)
	}

	return nil
}

// ClearKeepAlive stops keeping an application's context alive.
func (r *Requests) ClearKeepAlive(ctx context.Context, applicationID, contextID string) error {
	return r.alloc.ClearKeepAlive(ctx, applicationID, contextID)
}

// KeepAliveOf is an application's context's keep-alive and its newest run, nil for none.
func (r *Requests) KeepAliveOf(ctx context.Context, applicationID, contextID string) (browser.KeepAlive,
	*browser.KeepAliveRun, error,
) {
	return r.alloc.KeepAliveOf(ctx, applicationID, contextID)
}

// jitter is a duration drawn evenly from [0, window): it spreads slots, and decides
// nothing else.
func jitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}

	return rand.N(window) //nolint:gosec // a slot's spread, never a secret
}

// keepAlivesAPass bounds the slots one pass fires.
const keepAlivesAPass = 16

// fireKeepAlives fires the keep-alives that are due, at most keepAlivesAPass a pass, and
// answers what it could not read or record; a slot left due is asked again next pass.
func (c *Controller) fireKeepAlives(ctx context.Context) error {
	set, ok := c.keepAliveSettings()
	if !ok {
		return nil
	}

	due, err := c.alloc.DueKeepAlives(ctx, c.now(), keepAlivesAPass)
	if err != nil {
		return err
	}

	var errs []error

	for i := range due {
		err := c.fire(ctx, due[i], set)

		// A FULL WINDOW IS FULL FOR EVERY ONE: the rest wait for the next pass.
		if errors.Is(err, alloc.ErrKeepAliveWindowFull) {
			break
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("context %s: %w", due[i].ContextID, err))
		}
	}

	return errors.Join(errs...)
}

// fire fires one keep-alive's slot: a persisting session of its context, chosen as any of
// its sessions is and recorded by FireKeepAlive with its run, inside the deployment's
// window and its cap. A slot nothing can run is skipped, recorded with why, and the next
// counted from it; one a moment's answer kept (the window full, the context or a golden
// moved) is left due for the next pass.
func (c *Controller) fire(ctx context.Context, k browser.KeepAlive, set config.KeepAliveSettings) error {
	// THE NEXT SLOT FROM THIS ONE, or from now for a slot long overdue (a control plane that
	// was down), so one firing never leaves a backlog of slots due at once.
	next := k.NextAt.Add(k.Every + jitter(set.Window))
	if now := c.now(); !next.After(now) {
		next = now.Add(k.Every + jitter(set.Window))
	}

	view, err := c.alloc.BrowserContextOf(ctx, k.ApplicationID, k.ContextID)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		// ITS CONTEXT'S DELETION REMOVES ITS KEEP-ALIVE, in the same transaction.
		return nil
	case err != nil:
		return err
	}

	// A KEEP-ALIVE'S SESSION IS BILLET'S: no key, never interactive, never idle before its
	// probe, and ended by its own lifetime however its run went.
	req := StartRequest{ApplicationID: k.ApplicationID, ContextID: k.ContextID, Persist: true}

	s, err := c.contextStartOnce(ctx, req, view.Context, set.Lifetime, set.Lifetime, c.cfg.Timeouts().Start,
		func(ctx context.Context, base alloc.BrowserSessionRequest) (browser.Session, error) {
			s, _, err := c.alloc.FireKeepAlive(ctx, alloc.KeepAliveFire{ContextID: k.ContextID, Epoch: k.Epoch,
				Slot: k.NextAt, Session: base, Window: set.Window, Cap: set.MaxPerWindow, Next: next})

			return s, err
		})
	if err == nil {
		c.log.Info("a browser context's keep-alive started its session", "context", k.ContextID, "session", s.ID)

		return nil
	}

	// A MOMENT'S ANSWER IS ASKED AGAIN NEXT PASS, before any reason to skip is read: a golden
	// retired under the firing is joined to no capacity, and is no reason to lose a slot.
	switch {
	case errors.Is(err, alloc.ErrKeepAliveMoved):
		return nil
	case errors.Is(err, alloc.ErrKeepAliveWindowFull):
		return err
	case errors.Is(err, alloc.ErrFenced), errors.Is(err, alloc.ErrGoldenRetired), errors.Is(err, alloc.ErrAdmissionSealed):
		// A DEPLOYMENT THAT ADMITS NOTHING NOW (sealed for a drain or a retirement) is no
		// reason to lose the slot either.
		c.log.Debug("a browser context's keep-alive waits for its next pass", "context", k.ContextID, "error", err)

		return nil
	}

	reason := skipReason(err)

	switch reason {
	case browser.RunNoCapacity, browser.RunQuota:
		// ROOM OR A QUOTA COMES BACK SOONER THAN AN INTERVAL: the slot is tried again after
		// the keep-alive's back-off, so a context near the end of its sign-in is not left a
		// whole interval for a moment's crowding.
		retry := browser.RetryAfter(k.Attempts, k.Every)
		next = c.now().Add(min(retry+jitter(min(set.Window, retry)/4), k.Every))
	case "":
		// ANY OTHER ANSWER is not run this slot, and tried again after the keep-alive's own
		// back-off rather than next pass, so a context that cannot start never holds the head
		// of the due list from every other keep-alive.
		c.log.Warn("a browser context's keep-alive could not start its session; it tries again later",
			"context", k.ContextID, "error", err)

		reason, next = browser.RunNotRun, c.now().Add(browser.RetryAfter(k.Attempts, k.Every))
	}

	c.log.Info("a browser context's keep-alive skipped its slot", "context", k.ContextID, "reason", reason)

	if err := c.alloc.SkipKeepAliveSlot(ctx, k.ContextID, k.Epoch, k.NextAt, reason, next); err != nil &&
		!errors.Is(err, alloc.ErrKeepAliveMoved) {
		return err
	}

	return nil
}

// skipReason is the reason a slot is skipped for an answer no asking again this slot
// changes, or empty for one a later pass may find otherwise.
func skipReason(err error) browser.RunReason {
	if skip, ok := errors.AsType[*alloc.KeepAliveSkip](err); ok && skip != nil {
		return skip.Reason
	}

	switch {
	case errors.Is(err, alloc.ErrContextLocked), errors.Is(err, alloc.ErrContextNotReady):
		return browser.RunLocked
	case errors.Is(err, alloc.ErrNoCapacity), errors.Is(err, ErrNoGolden):
		return browser.RunNoCapacity
	}

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok && exceeded != nil {
		return browser.RunQuota
	}

	return ""
}

// probeSlack is how long past a probe's bound its asking waits for the node's answer, and
// probeDispatch how long past it a node may still take it: the plane runs a probe with what
// is left of its bound when taken, and refuses one left with less than the engine's least.
const (
	probeSlack    = 30 * time.Second
	probeDispatch = 30 * time.Second
)

// keepAliveStep carries a running keep-alive session one step: its probe asked once and its
// answer recorded, then its release. A probe that cannot be asked is asked again until twice
// its bound has passed since the session started, after which the session is released and
// its run ends unknown (not_run).
func (c *Controller) keepAliveStep(ctx context.Context, s browser.Session, cmp workspace.Compute) error {
	run, err := c.alloc.KeepAliveRun(ctx, s.KeepAliveRun)
	if err != nil {
		return err
	}

	if run.Answer == "" {
		if set, ok := c.keepAliveSettings(); ok {
			if err := c.probe(ctx, s, cmp, run, set); err != nil {
				if c.now().Before(s.StartedAt.Add(2 * set.ProbeTimeout)) {
					return err
				}

				c.log.Warn("a keep-alive session's probe could not be asked within its bound; it is released",
					"session", s.ID, "context", s.ContextID, "error", err)
			}
		}
	}

	if err := c.alloc.RequestBrowserRelease(ctx, s.ID, browser.ReleaseKeepAlive, controllerName); err != nil {
		return err
	}

	c.wake()

	return nil
}

// probe asks a keep-alive session's engine whether its context is signed in, within the
// configured bound, and records the answer; a keep-alive cleared meanwhile is probed for
// nothing.
func (c *Controller) probe(ctx context.Context, s browser.Session, cmp workspace.Compute, run browser.KeepAliveRun,
	set config.KeepAliveSettings,
) error {
	k, _, err := c.alloc.KeepAliveOf(ctx, s.ApplicationID, s.ContextID)

	switch {
	case errors.Is(err, alloc.ErrKeepAliveNotFound), errors.Is(err, alloc.ErrBrowserContextNotFound):
		return nil
	case err != nil:
		return err
	case k.Settings != run.Settings:
		// SET AGAIN SINCE THIS RUN FIRED: its probe would be the new settings' on a session
		// the old ones started, and its answer would count for neither. It is released
		// unasked and saves nothing; the new settings' first slot asks.
		return nil
	}

	bounded, cancel := context.WithTimeout(ctx, set.ProbeTimeout+probeDispatch+probeSlack)
	defer cancel()

	res, _, err := c.computes.Ask(bounded, cmp.Node, nodeapi.CommandBrowserProbe,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Browser: &nodeapi.BrowserStart{
			Session: s.ID, Launch: s.Launch, Probe: &nodeapi.BrowserProbe{URL: k.Probe.URL, SignedIn: k.Probe.SignedIn,
				SignedOut: k.Probe.SignedOut, Within: set.ProbeTimeout.Milliseconds()},
		}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserProbe,
			ProbeBy: c.now().Add(set.ProbeTimeout + probeDispatch)})
	if err != nil || !res.OK {
		return workspacectl.ResultErr(res, err)
	}

	answer, reason, err := probedOf(res.Workspace)
	if err != nil {
		return fmt.Errorf("the probe of session %s: %w", s.ID, err)
	}

	raised, err := c.alloc.RecordKeepAliveProbe(ctx, run.ID, answer, reason)
	if err != nil {
		return err
	}

	c.log.Info("a keep-alive session's probe answered", "session", s.ID, "context", s.ContextID, "answer", answer,
		"reason", reason, "needs_sign_in", raised)

	return nil
}

// probedOf reads a probe's answer strictly: signed_in or signed_out with no reason, or
// unknown with one of the probe's own reasons. Anything else is no answer.
func probedOf(res *nodeapi.WorkspaceResult) (browser.SignIn, browser.RunReason, error) {
	if res == nil || res.Probed == nil {
		return "", "", errors.New("it answered no probe")
	}

	answer, reason := browser.SignIn(res.Probed.Answer), browser.RunReason(res.Probed.Reason)

	switch answer {
	case browser.SignInSignedIn, browser.SignInSignedOut:
		if reason == "" {
			return answer, "", nil
		}
	case browser.SignInUnknown:
		switch reason {
		case browser.RunNeither, browser.RunBoth, browser.RunNotLoaded, browser.RunNavigationFailed,
			browser.RunInvalidSelector, browser.RunNotOffered:
			return answer, reason, nil
		}
	}

	return "", "", errors.New("its answer is not one a probe gives")
}

// keepAliveSaves answers whether a keep-alive session saves its profile: only once its probe
// proved it signed in (#1032). Anything else (signed out, unknown, never answered) keeps the
// READY version it started from, which a save of a signed-out profile would replace.
func (c *Controller) keepAliveSaves(ctx context.Context, s browser.Session) (bool, error) {
	run, err := c.alloc.KeepAliveRun(ctx, s.KeepAliveRun)
	if err != nil {
		return false, err
	}

	return run.Answer == browser.SignInSignedIn, nil
}
