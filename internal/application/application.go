// Package application is the words an application is described in (#1025,
// ADR-044): a program an operator registers to call billet's API with keys of its
// own, never a person. Its quotas, the one rule that admits a browser session or
// a context against them, and the refusal that says which quota refused.
//
// It is a leaf of the standard library: the ledger's rows and every write are
// internal/alloc's, the key's shape and scopes internal/webauth's, and counting
// what an application holds is the caller's, in the transaction that writes what
// it admits (#1022's sessions, #1023's contexts).
package application

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Quotas are what one application may hold at once, and start in a minute. Each
// is at least one: an application allowed nothing is one removed.
type Quotas struct {
	// Contexts is how many browser contexts (#1023) it may keep.
	Contexts int
	// ConcurrentSessions is how many browser sessions (#1022) it may hold at once,
	// counted until each one's compute is proved gone.
	ConcurrentSessions int
	// SessionsPerMinute is how many sessions it may start in any minute.
	SessionsPerMinute int
}

// The quotas by name, as a refusal names the one that refused.
const (
	QuotaContexts           = "contexts"
	QuotaConcurrentSessions = "concurrent_sessions"
	QuotaSessionsPerMinute  = "sessions_per_minute"
	// QuotaEmbedOriginChanges is the changes an application's own keys may make to its
	// embed origins in a minute (#1026), EmbedOriginChangesPerMinute: not an operator's
	// quota but a fixed bound, since each change is an event the ledger keeps.
	QuotaEmbedOriginChanges = "embed_origin_changes"
)

// EmbedOriginChangesPerMinute bounds the changes an application's keys make to its
// embed origins in a minute; an operator's are not counted.
const EmbedOriginChangesPerMinute = 6

// Validate says the quotas are each at least one and within ceiling.
func (q Quotas) Validate(ceiling Quotas) error {
	for _, c := range []struct {
		name       string
		got, limit int
	}{
		{QuotaContexts, q.Contexts, ceiling.Contexts},
		{QuotaConcurrentSessions, q.ConcurrentSessions, ceiling.ConcurrentSessions},
		{QuotaSessionsPerMinute, q.SessionsPerMinute, ceiling.SessionsPerMinute},
	} {
		switch {
		case c.got < 1:
			return fmt.Errorf("application: the %s quota is %d; it is at least 1", c.name, c.got)
		case c.got > c.limit:
			return fmt.Errorf("application: the %s quota is %d, past the operator's ceiling of %d", c.name, c.got,
				c.limit)
		}
	}

	return nil
}

// Exceeded is a request an application's quota refused: which quota, its limit,
// and for a rate how long until the request would be admitted. The API answers
// it with 429 naming Which.
type Exceeded struct {
	Which string
	Limit int
	// RetryAfter is zero for a quota that frees only when something the
	// application holds ends.
	RetryAfter time.Duration
}

func (e *Exceeded) Error() string {
	switch e.Which {
	case QuotaContexts:
		return "the application holds " + strconv.Itoa(e.Limit) + " browser contexts, its quota; delete one first"
	case QuotaConcurrentSessions:
		return "the application holds " + strconv.Itoa(e.Limit) + " browser sessions at once, its quota; " +
			"release one first"
	case QuotaSessionsPerMinute:
		return "the application started " + strconv.Itoa(e.Limit) + " browser sessions in the last minute, its " +
			"quota; try again after Retry-After"
	case QuotaEmbedOriginChanges:
		return "the application changed its embed origins " + strconv.Itoa(e.Limit) + " times in the last minute; " +
			"try again after Retry-After"
	}

	return "the application's " + e.Which + " quota refused the request"
}

// window is the span SessionsPerMinute counts over.
const window = time.Minute

// AdmitSession is the one rule a new browser session is admitted by: open is how
// many of the application's sessions still count (not yet proved gone), and
// starts when each session it started in the minute up to now started, in any
// order. Nil admits; an *Exceeded refuses, the concurrency quota asked first.
// Its caller is #1022's session start, in the transaction that records it.
func (q Quotas) AdmitSession(open int, starts []time.Time, now time.Time) error {
	if open >= q.ConcurrentSessions {
		return &Exceeded{Which: QuotaConcurrentSessions, Limit: q.ConcurrentSessions}
	}

	// A RATE OF NONE ADMITS NONE, never indexes past the starts: quotas are at least
	// one where billet writes them, and a caller that built its own is refused.
	if q.SessionsPerMinute < 1 {
		return &Exceeded{Which: QuotaSessionsPerMinute, Limit: q.SessionsPerMinute}
	}
	if len(starts) < q.SessionsPerMinute {
		return nil
	}

	// THE START WHOSE LEAVING THE MINUTE ADMITS ONE MORE, which is the oldest only
	// while the quota is what it was: after an operator lowers it, more starts than
	// it allows are in the minute, and as many of the oldest must leave first.
	sorted := slices.Clone(starts)
	slices.SortFunc(sorted, func(a, b time.Time) int { return a.Compare(b) })
	freeing := sorted[len(sorted)-q.SessionsPerMinute]

	// NEVER LESS THAN A SECOND, since Retry-After counts whole seconds and a start
	// read a moment ago can leave between the count and the answer; and UNROUNDED,
	// since the answer rounds it up once, so a client that waits as told is never
	// early.
	wait := max(freeing.Add(window).Sub(now), time.Second)

	return &Exceeded{Which: QuotaSessionsPerMinute, Limit: q.SessionsPerMinute, RetryAfter: wait}
}

// AdmitContext is the rule a new browser context is admitted by: held is how many
// the application keeps now. Its caller is #1023's context creation, in the
// transaction that records it.
func (q Quotas) AdmitContext(held int) error {
	if held >= q.Contexts {
		return &Exceeded{Which: QuotaContexts, Limit: q.Contexts}
	}

	return nil
}

// MaxStandingKeys bounds the keys one application holds standing at once, so an
// application rotating keys without revoking the old ones is told so.
const MaxStandingKeys = 20

// maxNameBytes bounds an application's name.
const maxNameBytes = 64

// CheckName says an application's or a key's label is one billet keeps: printable,
// at most 64 bytes, with no space at either end. Required says an empty one is
// refused.
func CheckName(name string, required bool) error {
	switch {
	case name == "" && required:
		return errors.New("application: a name is required")
	case len(name) > maxNameBytes:
		return fmt.Errorf("application: a name is at most %d bytes", maxNameBytes)
	case !utf8.ValidString(name):
		return errors.New("application: a name is UTF-8")
	case strings.TrimSpace(name) != name:
		return errors.New("application: a name has no space at either end")
	}

	for _, r := range name {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("application: a name holds only printable characters, not %U", r)
		}
	}

	return nil
}

// What the ledger records happening to an application, in the transaction that
// did it (application_events). A key's use is #1029's audit, not one of these.
const (
	EventCreated       = "application_created"
	EventRemoved       = "application_removed"
	EventQuotasChanged = "quotas_changed"
	EventKeyCreated    = "key_created"
	EventKeyRevoked    = "key_revoked"
	// EventEmbedOrigins is its embed origins set (#1026), by its operator or itself.
	EventEmbedOrigins = "embed_origins"
	// EventWebhookSet, EventWebhookSecretRotated, EventWebhookRemoved and
	// EventWebhookTested are its operator setting, rotating the secret of, removing and
	// testing its webhook (#1028). Never the webhook's address or a secret.
	EventWebhookSet           = "webhook_set"
	EventWebhookSecretRotated = "webhook_secret_rotated"
	EventWebhookRemoved       = "webhook_removed"
	EventWebhookTested        = "webhook_tested"
)
