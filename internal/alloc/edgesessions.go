package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ErrEdgeSessionNotFound says no session was handed out for a token, or it was
// forgotten past retention: either way the token names nobody.
var ErrEdgeSessionNotFound = errors.New("no such session")

// EdgeSessionKind is how a session's person was signed in.
type EdgeSessionKind string

// The ways a person signs in (ADR-036).
const (
	EdgeSessionGitHub EdgeSessionKind = "github"
	EdgeSessionOIDC   EdgeSessionKind = "oidc"
)

// EdgeSessionEnd is why a session ended before it expired.
type EdgeSessionEnd string

// The ways a session ends early. Expiry writes nothing: a session past its
// expires_at is over whatever its row says.
const (
	EdgeSignedOut EdgeSessionEnd = "signed_out"
	EdgeRevoked   EdgeSessionEnd = "revoked"
	// EdgeSuperseded is a session whose subject linked a GitHub account other
	// than the one it carries, or carries none of, after it began.
	EdgeSuperseded EdgeSessionEnd = "superseded"
	// EdgeUnlinked is a session whose subject's link was removed.
	EdgeUnlinked EdgeSessionEnd = "unlinked"
	// EdgeLinkUnconfirmed is a session whose link write's outcome its edge could
	// not learn.
	EdgeLinkUnconfirmed EdgeSessionEnd = "link_unconfirmed"
)

// edgeSessionHash is what a stored hash and a session id look like: lower-case
// hex, 64 for a SHA-256 and 32 for an id. Anything else is refused before it is
// written, so a token or a hash of the wrong thing never lands in the ledger.
var (
	edgeSessionHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
	edgeSessionID   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// NewEdgeSession is a session to write: its public id, the SHA-256 of the token
// the browser holds and of its CSRF token, who it is for and how long it lasts.
type NewEdgeSession struct {
	ID          string
	TokenHash   string
	CSRFHash    string
	Kind        EdgeSessionKind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	// ByAssertion says an issuer signed the person in from an identity-aware
	// proxy's token, which the edge then holds the session to. An issuer's alone.
	ByAssertion bool
}

// EdgeSession is one session as the ledger holds it. EndedAt is zero while it
// stands; ExpiresAt bounds it either way.
type EdgeSession struct {
	ID          string
	CSRFHash    string
	Kind        EdgeSessionKind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	EndedAt     time.Time
	EndedReason EdgeSessionEnd
	// LinkedID and LinkedLogin are the GitHub account the session counts as, which
	// only a link read from the ledger puts there; zero and empty for none.
	LinkedID    int64
	LinkedLogin string
	ByAssertion bool
	// LinkVersion counts the changes to the session's link, so a reader can tell
	// which of two reads of it is the newer.
	LinkVersion int64
}

// StandsAt says the session authorises requests at now: it has not ended and
// has not expired. A time the ledger could not parse is never standing.
func (s *EdgeSession) StandsAt(now time.Time) bool {
	return s.EndedAt.IsZero() && !s.ExpiresAt.IsZero() && now.Before(s.ExpiresAt)
}

// EndedEdgeSession is a session that ended, and when.
type EndedEdgeSession struct {
	ID      string
	EndedAt time.Time
}

// CreateEdgeSession writes one session, carrying no GitHub link: only
// CreateLinkedEdgeSession, which reads the link from the ledger, writes one. It
// is written only after the person's sign-in and what they may see were proved,
// outside this transaction.
func (a *Allocator) CreateEdgeSession(ctx context.Context, s NewEdgeSession) error {
	if err := checkNewEdgeSession(&s); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		// COUNTED AT THE WRITER'S TIME, not the request's: a slot freed, or an hour
		// passed, while the request waited for the writer is one it may have.
		at := a.now()
		if !s.ExpiresAt.After(at) {
			return ErrEdgeSessionExpired
		}

		return createEdgeSession(ctx, tx, s, EdgeGitHubLink{}, at)
	})
}

// ErrEdgeSessionExpired is a session the writer reached at or after the time it
// would have expired: nothing is written, and no bound is spent on it.
var ErrEdgeSessionExpired = errors.New("alloc: the session would have expired before it was written")

// checkNewEdgeSession refuses a session the ledger should not keep, before
// anything is written.
func checkNewEdgeSession(s *NewEdgeSession) error {
	switch {
	case !edgeSessionID.MatchString(s.ID):
		return errors.New("alloc: a session's id is 32 lower-case hex digits")
	case !edgeSessionHash.MatchString(s.TokenHash) || !edgeSessionHash.MatchString(s.CSRFHash):
		return errors.New("alloc: a session keeps the SHA-256 of its tokens, as 64 lower-case hex digits")
	case s.Kind != EdgeSessionGitHub && s.Kind != EdgeSessionOIDC:
		return fmt.Errorf("alloc: a session is signed in through github or oidc, not %q", s.Kind)
	case s.Issuer == "" || s.Subject == "":
		return errors.New("alloc: a session names its issuer and its subject")
	case strings.ContainsRune(s.Issuer, 0) || strings.ContainsRune(s.Subject, 0):
		return errors.New("alloc: a session's issuer and subject hold no NUL, which PostgreSQL cannot store")
	case s.CreatedAt.IsZero() || !s.ExpiresAt.After(s.CreatedAt):
		return errors.New("alloc: a session expires after it was created")
	case s.ByAssertion && s.Kind != EdgeSessionOIDC:
		return errors.New("alloc: only a session an issuer signed in is made from a proxy's assertion")
	}

	return nil
}

// The bounds on the sessions a proxy's assertion makes for one subject of one
// issuer: such a sign-in costs a request and nothing else. MaxAssertionSessions
// may stand at once, and MaxAssertionSessionsPerHour may be written in an hour,
// standing or not, since every row is kept past its end until retention removes
// it, so a sign-in and sign-out repeated would otherwise fill the ledger.
const (
	MaxAssertionSessions        = 32
	MaxAssertionSessionsPerHour = 120
)

// ErrTooManyEdgeSessions is a subject past either bound.
var ErrTooManyEdgeSessions = errors.New("alloc: this person holds, or has made, as many sessions as one may")

// createEdgeSession writes one session inside tx, stamped with the writer's time
// at, which its bounds are counted at too, carrying link, which is the
// zero link or one this transaction read from the ledger, and nothing a caller
// said. A session a proxy's assertion made is refused, ErrTooManyEdgeSessions,
// once its subject holds MaxAssertionSessions standing or made
// MaxAssertionSessionsPerHour in the hour before it, counted in tx.
func createEdgeSession(ctx context.Context, tx *sql.Tx, s NewEdgeSession, link EdgeGitHubLink, at time.Time,
) error {
	byAssertion := int64(0)
	if s.ByAssertion {
		byAssertion = 1

		q := state.ReadQueries(tx)
		standing, err := q.CountStandingAssertionSessionsOf(ctx, ledgerdb.CountStandingAssertionSessionsOfParams{
			Issuer: s.Issuer, Subject: s.Subject, Now: ts(at),
		})
		if err != nil {
			return fmt.Errorf("alloc: count the standing sessions of %s: %w", s.Subject, err)
		}
		recent, err := q.CountRecentAssertionSessionsOf(ctx, ledgerdb.CountRecentAssertionSessionsOfParams{
			Issuer: s.Issuer, Subject: s.Subject, Since: ts(at.Add(-time.Hour)),
		})
		switch {
		case err != nil:
			return fmt.Errorf("alloc: count the sessions %s made in the last hour: %w", s.Subject, err)
		case standing >= MaxAssertionSessions || recent >= MaxAssertionSessionsPerHour:
			return ErrTooManyEdgeSessions
		}
	}

	if err := state.WriteQueries(tx).CreateEdgeSession(ctx, ledgerdb.CreateEdgeSessionParams{
		SessionID: s.ID, TokenHash: s.TokenHash, CsrfHash: s.CSRFHash, Kind: string(s.Kind),
		Issuer: s.Issuer, Subject: s.Subject, SubjectID: s.SubjectID, DisplayName: s.DisplayName,
		CreatedAt: ts(at), ExpiresAt: ts(s.ExpiresAt), LinkedID: link.GitHubID,
		LinkedLogin: link.GitHubLogin, ByAssertion: byAssertion,
	}); err != nil {
		return fmt.Errorf("alloc: write a session: %w", err)
	}

	return nil
}

// EdgeSession reads the session a token's SHA-256 names. ErrEdgeSessionNotFound
// is no such session; any other error is could-not-tell, which never reads as
// either a session or none.
func (a *Allocator) EdgeSession(ctx context.Context, tokenHash string) (EdgeSession, error) {
	if !edgeSessionHash.MatchString(tokenHash) {
		return EdgeSession{}, ErrEdgeSessionNotFound
	}

	var out EdgeSession

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadEdgeSession(ctx, tokenHash)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrEdgeSessionNotFound
		case err != nil:
			return fmt.Errorf("alloc: read a session: %w", err)
		}

		out = EdgeSession{
			ID: row.SessionID, CSRFHash: row.CsrfHash, Kind: EdgeSessionKind(row.Kind), Issuer: row.Issuer,
			Subject: row.Subject, SubjectID: row.SubjectID, DisplayName: row.DisplayName,
			CreatedAt: parseStamp(row.CreatedAt), ExpiresAt: parseStamp(row.ExpiresAt),
			EndedAt: parseStamp(row.EndedAt), EndedReason: EdgeSessionEnd(row.EndedReason),
			LinkedID: row.LinkedID, LinkedLogin: row.LinkedLogin, ByAssertion: row.ByAssertion == 1,
			LinkVersion: row.LinkVersion,
		}
		// AN END THAT WAS WRITTEN AND DOES NOT PARSE IS STILL AN END: a session
		// whose ended_at is unreadable has ended, at a time nobody can say.
		if row.EndedAt != "" && out.EndedAt.IsZero() {
			out.EndedAt = time.Unix(0, 0).UTC()
		}

		return nil
	})

	return out, err
}

// EndEdgeSession ends one session now, once, saying why and who; it answers
// whether this call ended it, false for one already ended or unknown.
func (a *Allocator) EndEdgeSession(ctx context.Context, id string, why EdgeSessionEnd, by string) (bool, error) {
	if !edgeSessionID.MatchString(id) {
		return false, nil
	}

	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).EndEdgeSession(ctx, ledgerdb.EndEdgeSessionParams{
			EndedAt: ts(a.now()), EndedReason: string(why), EndedBy: by, SessionID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: end session %s: %w", id, err)
		}
		ended = n

		return nil
	})

	return ended > 0, err
}

// EndEdgeSessionsOf ends every standing session of one subject of one issuer,
// and answers how many it ended.
func (a *Allocator) EndEdgeSessionsOf(ctx context.Context, issuer, subject string, why EdgeSessionEnd,
	by string,
) (int64, error) {
	if issuer == "" || subject == "" {
		return 0, errors.New("alloc: ending a subject's sessions names the issuer and the subject")
	}

	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).EndEdgeSessionsOf(ctx, ledgerdb.EndEdgeSessionsOfParams{
			EndedAt: ts(a.now()), EndedReason: string(why), EndedBy: by, Issuer: issuer, Subject: subject,
		})
		if err != nil {
			return fmt.Errorf("alloc: end the sessions of %s: %w", subject, err)
		}
		ended = n

		return nil
	})

	return ended, err
}

// EndAllEdgeSessions ends every standing session, and answers how many.
func (a *Allocator) EndAllEdgeSessions(ctx context.Context, why EdgeSessionEnd, by string) (int64, error) {
	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).EndAllEdgeSessions(ctx, ledgerdb.EndAllEdgeSessionsParams{
			EndedAt: ts(a.now()), EndedReason: string(why), EndedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: end every session: %w", err)
		}
		ended = n

		return nil
	})

	return ended, err
}

// EdgeSessions is the sessions standing at now, newest first, at most limit.
func (a *Allocator) EdgeSessions(ctx context.Context, now time.Time, limit int) ([]EdgeSession, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of sessions holds at least one")
	}

	var out []EdgeSession

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListEdgeSessions(ctx, ledgerdb.ListEdgeSessionsParams{
			Now: ts(now), MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the sessions: %w", err)
		}

		out = make([]EdgeSession, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			out = append(out, EdgeSession{ID: r.SessionID, Kind: EdgeSessionKind(r.Kind), Issuer: r.Issuer,
				Subject: r.Subject, SubjectID: r.SubjectID, DisplayName: r.DisplayName,
				CreatedAt: parseStamp(r.CreatedAt), ExpiresAt: parseStamp(r.ExpiresAt), LinkedID: r.LinkedID,
				LinkedLogin: r.LinkedLogin})
		}

		return nil
	})

	return out, err
}

// EdgeSessionsWithPrefix is the ids of at most two sessions standing at now whose
// id starts with prefix, among every standing session: one is the session the
// prefix names, two say it names more than one.
func (a *Allocator) EdgeSessionsWithPrefix(ctx context.Context, now time.Time, prefix string) ([]string, error) {
	if prefix == "" {
		return nil, errors.New("alloc: an empty prefix names every session")
	}

	var out []string

	err := a.db.View(ctx, func(q querier) error {
		ids, err := state.ReadQueries(q).ListEdgeSessionsWithPrefix(ctx, ledgerdb.ListEdgeSessionsWithPrefixParams{
			Now: ts(now), Prefix: prefix,
		})
		if err != nil {
			return fmt.Errorf("alloc: find the sessions whose id starts with %s: %w", prefix, err)
		}
		out = ids

		return nil
	})

	return out, err
}

// StandingEdgeSessionIDs is the ids of the sessions standing at now after afterID,
// in id order, at most limit; a caller that reads limit reads on from the last.
func (a *Allocator) StandingEdgeSessionIDs(ctx context.Context, now time.Time, afterID string, limit int,
) ([]string, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of standing sessions holds at least one")
	}

	var out []string

	err := a.db.View(ctx, func(q querier) error {
		ids, err := state.ReadQueries(q).ListStandingEdgeSessionIDs(ctx, ledgerdb.ListStandingEdgeSessionIDsParams{
			Now: ts(now), AfterID: afterID, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the standing sessions: %w", err)
		}
		out = ids

		return nil
	})

	return out, err
}

// EdgeSessionsEndedSince is the sessions ended after the cursor (since, afterID),
// oldest first, at most limit; an empty afterID takes every session ended at since.
// A caller that reads limit rows reads on from the last one, its time and its id.
func (a *Allocator) EdgeSessionsEndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]EndedEdgeSession, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of ended sessions holds at least one")
	}

	var out []EndedEdgeSession

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListEdgeSessionsEndedSince(ctx, ledgerdb.ListEdgeSessionsEndedSinceParams{
			Since: ts(since), AfterID: afterID, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the sessions ended since %s: %w", ts(since), err)
		}

		out = make([]EndedEdgeSession, 0, len(rows))
		for _, r := range rows {
			out = append(out, EndedEdgeSession{ID: r.SessionID, EndedAt: parseStamp(r.EndedAt)})
		}

		return nil
	})

	return out, err
}

// ForgetEdgeSessionsBefore deletes the sessions that expired or ended before
// before, and answers how many.
func (a *Allocator) ForgetEdgeSessionsBefore(ctx context.Context, before time.Time) (int64, error) {
	var forgot int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).DeleteEdgeSessionsBefore(ctx, ts(before))
		if err != nil {
			return fmt.Errorf("alloc: forget the sessions that ended before %s: %w", ts(before), err)
		}
		forgot = n

		return nil
	})

	return forgot, err
}
