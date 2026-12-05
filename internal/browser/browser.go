// Package browser is the vocabulary an application's browser session is described in
// (#1022): its states, the one request that ends it, why it was released, and the
// session as the ledger holds it.
//
// THE WORDS, NOT THE RULES, as internal/workspace is for a workspace: the state machine,
// placement, the quotas and every write stay in internal/alloc, and the controller that
// carries a session out is internal/browserctl. A session's VMM is a workspace compute
// of kind workspace.KindBrowserSession, so its phases and proofs are that package's. It
// imports nothing of billet's.
package browser

import (
	"strings"
	"time"
)

// State is where a session is in its life. It runs one way: a session is never
// suspended or resumed. The vocabulary is closed in Go, for the reason migration 35
// gives.
type State string

const (
	// StateStarting means its compute is placed and charged, and its browser has not
	// been proved started.
	StateStarting State = "starting"
	// StateRunning means its browser runs and its CDP endpoint may be reached.
	StateRunning State = "running"
	// StateReleasing means its release was asked, and its compute has not been proved
	// gone.
	StateReleasing State = "releasing"
	// StateReleased and StateFailed are terminal, written only with its compute's
	// proof. Failed is a session whose browser never ran.
	StateReleased State = "released"
	StateFailed   State = "failed"
)

// Valid reports whether s is one of the closed vocabulary.
func (s State) Valid() bool {
	switch s {
	case StateStarting, StateRunning, StateReleasing, StateReleased, StateFailed:
		return true
	default:
		return false
	}
}

// Terminal reports whether s has no successor.
func (s State) Terminal() bool { return s == StateReleased || s == StateFailed }

// Request is the one explicit request that names a session; the empty value is none.
type Request string

const (
	RequestNone    Request = ""
	RequestRelease Request = "release"
)

// Valid reports whether r is one of the closed vocabulary.
func (r Request) Valid() bool { return r == RequestNone || r == RequestRelease }

// ReleaseReason is why a session's release was asked. A timeout and an application's
// removal ask, as the application does; none of them ends the session, which only its
// compute's proof does.
type ReleaseReason string

const (
	// ReleaseExplicit is the application asking.
	ReleaseExplicit ReleaseReason = "explicit"
	// ReleaseIdleTimeout is no activity for the session's idle timeout.
	ReleaseIdleTimeout ReleaseReason = "idle_timeout"
	// ReleaseAbsoluteTimeout is the session's deadline passing.
	ReleaseAbsoluteTimeout ReleaseReason = "absolute_timeout"
	// ReleaseApplicationRemoved is its application removed.
	ReleaseApplicationRemoved ReleaseReason = "application_removed"
	// ReleaseFailedStart is a start not proved by its start_by, or one that can never
	// succeed.
	ReleaseFailedStart ReleaseReason = "failed_start"
	// ReleaseOperator is an operator asking, through billet's own command line.
	ReleaseOperator ReleaseReason = "operator"
	// ReleaseContextDeleted is a session whose context was deleted before its start could
	// restore it (#1023): no asking again ever can.
	ReleaseContextDeleted ReleaseReason = "context_deleted"
	// ReleaseContextUnavailable is a session that starts from a version kept in a store this
	// control plane is not configured with (#1023): none of its asking again restores it.
	ReleaseContextUnavailable ReleaseReason = "context_unavailable"
	// ReleaseSiteNotOffered is a session not yet recorded running, at a site
	// server.browsers.sites no longer names.
	ReleaseSiteNotOffered ReleaseReason = "site_not_offered"
	// ReleaseKeepAlive is a keep-alive session whose probe has answered, or could not
	// (#1032): its run is over, and it saves only on a proved sign-in.
	ReleaseKeepAlive ReleaseReason = "keep_alive"
)

// Valid reports whether r is one of the closed vocabulary.
func (r ReleaseReason) Valid() bool {
	switch r {
	case ReleaseExplicit, ReleaseIdleTimeout, ReleaseAbsoluteTimeout, ReleaseApplicationRemoved,
		ReleaseFailedStart, ReleaseOperator, ReleaseContextDeleted, ReleaseContextUnavailable,
		ReleaseSiteNotOffered, ReleaseKeepAlive:
		return true
	default:
		return false
	}
}

// Session is a browser session as the ledger holds it.
type Session struct {
	ID            string
	ApplicationID string
	// KeyID is the application key that started it, which a stream to it is held to.
	KeyID string
	// ContextID is the context it was started from (#1023), empty for a fresh profile.
	ContextID string
	// Persist is a session that saves its context when it is released, its context's
	// one writer while it is open; FromVersion is the READY version it started from,
	// empty for a context with none.
	Persist     bool
	FromVersion string
	// KeepAliveRun is the keep-alive run a session was started for (#1032): billet's own,
	// which its application may read and not drive, and which saves only on a proved
	// sign-in. Empty for an application's session.
	KeepAliveRun string
	Interactive  bool
	GoldenID     string
	State        State
	Epoch        int64
	ComputeID    string
	// Asked is the identity its start sends its engine, as one JSON object, and Learn
	// whether the engine learns the guest's own fields: written once, and sent byte for
	// byte by every start of it.
	Asked string
	Learn bool
	// Identity is what its engine verified, as one JSON object; a learned identity's
	// guest fields are the guest's report.
	Identity string
	Launch   string
	Product  string
	// IdleTimeout and Deadline end it: the first after no activity since LastActivity,
	// the second absolutely. StartBy bounds its start.
	IdleTimeout  time.Duration
	Deadline     time.Time
	StartBy      time.Time
	LastActivity time.Time
	Request      Request
	Reason       ReleaseReason
	RequestedBy  string
	RequestedAt  time.Time
	// RestoreMillis and StartMillis are its start's measured times.
	RestoreMillis int64
	StartMillis   int64
	CreatedAt     time.Time
	StartedAt     time.Time
	EndedAt       time.Time
	Detail        string
}

// SaveLostDetail begins the detail of a persisting session released without its save, which
// ends its persisting (#1023).
const SaveLostDetail = "released without its save: "

// SaveLost reports whether the session was released without the save it was to make.
func (s *Session) SaveLost() bool { return strings.HasPrefix(s.Detail, SaveLostDetail) }

// Open reports whether the session still counts: not yet ended, which it is only once
// its compute is proved gone.
func (s *Session) Open() bool { return !s.State.Terminal() }

// IdleSince is when its idle timeout runs from: its last activity, or its creation.
func (s *Session) IdleSince() time.Time {
	if s.LastActivity.IsZero() {
		return s.CreatedAt
	}

	return s.LastActivity
}

// Due says which timeout, if any, asks for its release at now: its start not proved by
// StartBy, its deadline passed, or no activity for its idle timeout. A session already
// asked to release, or ended, is due none.
func (s *Session) Due(now time.Time) (ReleaseReason, bool) {
	switch {
	case s.Request == RequestRelease || s.State.Terminal() || s.State == StateReleasing:
		return "", false
	case s.State == StateStarting && !s.StartBy.IsZero() && !now.Before(s.StartBy):
		return ReleaseFailedStart, true
	case !s.Deadline.IsZero() && !now.Before(s.Deadline):
		return ReleaseAbsoluteTimeout, true
	case s.State == StateRunning && s.IdleTimeout > 0 && !now.Before(s.IdleSince().Add(s.IdleTimeout)):
		return ReleaseIdleTimeout, true
	}

	return "", false
}
