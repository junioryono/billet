package browser

import "time"

// A CONTEXT KEPT SIGNED IN (#1032). An application asks billet to keep one of its
// contexts alive: on a schedule billet starts a short persisting session from the
// context, asks its browser's engine whether the profile is still signed in to the
// application's site, saves the refreshed profile only when the probe proved a sign-in,
// and on a proved sign-out raises context.needs_sign_in once. The words here; the
// schedule's rows and writes are internal/alloc's, its runs internal/browserctl's.

// SignIn is what a probe found of a context's sign-in: signed in or signed out, each a
// positive reading of the application's selectors, or unknown. The empty value is a
// context never probed.
type SignIn string

const (
	SignInSignedIn  SignIn = "signed_in"
	SignInSignedOut SignIn = "signed_out"
	SignInUnknown   SignIn = "unknown"
)

// Valid reports whether s is one of the closed vocabulary, never-probed included.
func (s SignIn) Valid() bool {
	return s == "" || s == SignInSignedIn || s == SignInSignedOut || s == SignInUnknown
}

// RunReason is why a keep-alive run answered unknown, or was skipped: the engine's
// reasons, which the node carries as the engine gave them, and billet's own. The empty
// value is a definite answer's.
type RunReason string

const (
	// The engine's: neither selector matched, both did, the page never loaded, Chrome
	// could not load it, or the page refused a selector.
	RunNeither          RunReason = "neither"
	RunBoth             RunReason = "both"
	RunNotLoaded        RunReason = "not_loaded"
	RunNavigationFailed RunReason = "navigation_failed"
	RunInvalidSelector  RunReason = "invalid_selector"
	// RunNotOffered is the node's: a browser whose engine does not know the probe.
	RunNotOffered RunReason = "not_offered"
	// RunNotRun is billet's: the run's session ended, or its probe could not be asked,
	// before an answer came.
	RunNotRun RunReason = "not_run"
	// The skips, billet's: a slot whose context a persisting session held (that session
	// keeps it alive itself), one with no READY version to keep, one waiting for a sign-in
	// after a sign-out, and one its application's quota or the deployment's capacity
	// refused.
	RunLocked        RunReason = "locked"
	RunEmpty         RunReason = "empty"
	RunSignedOutWait RunReason = "awaiting_sign_in"
	RunQuota         RunReason = "quota"
	RunNoCapacity    RunReason = "no_capacity"
)

// Valid reports whether r is one of the closed vocabulary, the empty reason included.
func (r RunReason) Valid() bool {
	switch r {
	case "", RunNeither, RunBoth, RunNotLoaded, RunNavigationFailed, RunInvalidSelector, RunNotOffered, RunNotRun,
		RunLocked, RunEmpty, RunSignedOutWait, RunQuota, RunNoCapacity:
		return true
	default:
		return false
	}
}

// Pauses reports whether an unknown for r pauses its schedule: no asking again changes
// it (an engine older than the probe, a selector the page refuses), so a session is not
// spent on every slot. The application sets its keep-alive again to resume it, and for an
// engine too old, an operator moves the context to a newer browser golden (ADR-046).
func (r RunReason) Pauses() bool { return r == RunNotOffered || r == RunInvalidSelector }

// KeepAliveProbe is a keep-alive's signed-in probe as its application registered it: the
// page to open and its two selectors.
type KeepAliveProbe struct {
	URL       string
	SignedIn  string
	SignedOut string
}

// KeepAlive is a context's keep-alive as the ledger holds it.
type KeepAlive struct {
	ContextID     string
	ApplicationID string
	Every         time.Duration
	Probe         KeepAliveProbe
	// NextAt is when its next slot fires; Attempts the runs since its last definite
	// answer, which an unknown's back-off grows from.
	NextAt   time.Time
	Attempts int
	// Paused is the reason a paused keep-alive fires nothing, empty while it runs.
	Paused RunReason
	// SignIn is its last answer and ProbedAt when; SignOutVersion the READY version a
	// sign-out was seen on, which the schedule waits past; NeedsSignInAt when
	// context.needs_sign_in was raised for that sign-out, zero once a sign-in is proved.
	SignIn         SignIn
	ProbedAt       time.Time
	SignOutVersion string
	NeedsSignInAt  time.Time
	Epoch          int64
	// Generation counts its settings: one when set, one more each time it is set again. A
	// run records the generation it was fired under, and an answer of an older one changes
	// nothing of a keep-alive set since.
	Generation int64
	CreatedAt  time.Time
	CreatedBy  string
	UpdatedAt  time.Time
}

// KeepAliveRun is one firing of a keep-alive's slot: the session it started, or none for a
// slot skipped, and what its probe answered.
type KeepAliveRun struct {
	ID            string
	ContextID     string
	ApplicationID string
	Slot          time.Time
	SessionID     string
	Answer        SignIn
	Reason        RunReason
	CreatedAt     time.Time
	EndedAt       time.Time
	// Generation is its keep-alive's generation when it fired.
	Generation int64
}

// The back-off after an unknown: the first retry this long after it, doubling, never
// past the keep-alive's own interval.
const keepAliveRetry = 10 * time.Minute

// RetryAfter is how long after an unknown a keep-alive tries again: keepAliveRetry, doubled
// for each run since its last definite answer, at most every.
func RetryAfter(attempts int, every time.Duration) time.Duration {
	d := keepAliveRetry

	for range min(max(attempts, 0), 16) {
		if d >= every {
			break
		}

		d *= 2
	}

	return min(d, every)
}
