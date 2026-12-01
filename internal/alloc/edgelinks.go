package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// The answers a link gives that are not could-not-tell.
var (
	// ErrNoGitHubLink is a subject of an issuer that has linked no GitHub account.
	ErrNoGitHubLink = errors.New("no GitHub account is linked")
	// ErrGitHubLinkedElsewhere is a GitHub account another subject of the same
	// issuer has linked: one GitHub person is one identity at an issuer.
	ErrGitHubLinkedElsewhere = errors.New("that GitHub account is linked to another identity at this issuer")
	// ErrLinkTooLate is a link reaching the ledger at or after the moment its
	// request stopped being vouched for: the proxy's token it came through expired.
	ErrLinkTooLate = errors.New("alloc: the request asking for this link is no longer vouched for")
)

// EdgeGitHubLink is the GitHub account one subject of one issuer linked
// (migration 93, ADR-036): written only after GitHub proved the id in the same
// flow, from the session named here.
type EdgeGitHubLink struct {
	Issuer        string
	Subject       string
	GitHubID      int64
	GitHubLogin   string
	LinkedAt      time.Time
	LinkedSession string
}

// NewGitHubLink is a link to write: the subject of an issuer, the GitHub account
// GitHub proved is theirs, and the standing session the proof was begun from.
type NewGitHubLink struct {
	Issuer      string
	Subject     string
	GitHubID    int64
	GitHubLogin string
	SessionID   string
	// NotAfter, when set, is when the request asking for the link stops being
	// vouched for; the link is refused, ErrLinkTooLate, if the transaction that
	// would write it runs then or later.
	NotAfter time.Time
}

// GitHubLink is the GitHub account one subject of one issuer linked.
// ErrNoGitHubLink is none; any other error is could-not-tell, which never reads
// as either.
func (a *Allocator) GitHubLink(ctx context.Context, issuer, subject string) (EdgeGitHubLink, error) {
	if issuer == "" || subject == "" {
		return EdgeGitHubLink{}, errors.New("alloc: a link is looked up by its issuer and its subject")
	}

	var out EdgeGitHubLink

	err := a.db.View(ctx, func(q querier) error {
		link, err := readGitHubLink(ctx, state.ReadQueries(q), issuer, subject)
		out = link

		return err
	})

	return out, err
}

// readGitHubLink reads one subject's link through q.
func readGitHubLink(ctx context.Context, q state.ReadOps, issuer, subject string) (EdgeGitHubLink, error) {
	row, err := q.ReadEdgeGitHubLink(ctx, ledgerdb.ReadEdgeGitHubLinkParams{Issuer: issuer, Subject: subject})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return EdgeGitHubLink{}, ErrNoGitHubLink
	case err != nil:
		return EdgeGitHubLink{}, fmt.Errorf("alloc: read the GitHub link of %s: %w", subject, err)
	}

	return EdgeGitHubLink{Issuer: issuer, Subject: subject, GitHubID: row.GithubID, GitHubLogin: row.GithubLogin,
		LinkedAt: parseStamp(row.LinkedAt), LinkedSession: row.LinkedSession}, nil
}

// CreateLinkedEdgeSession writes a session an issuer signed in, carrying the
// GitHub account its subject linked, if any, which it answers.
//
// THE LINK IS READ IN THE TRANSACTION THAT WRITES THE SESSION: a link removed
// between a read before it and the write would otherwise leave a new session
// counting as a GitHub person its subject no longer is, which the removal, having
// ended every session standing when it committed, would not end.
func (a *Allocator) CreateLinkedEdgeSession(ctx context.Context, s NewEdgeSession) (EdgeGitHubLink, bool, error) {
	if s.Kind != EdgeSessionOIDC {
		return EdgeGitHubLink{}, false, errors.New("alloc: only a session an issuer signed in carries a linked " +
			"GitHub account")
	}
	if err := checkNewEdgeSession(&s); err != nil {
		return EdgeGitHubLink{}, false, err
	}

	var (
		link  EdgeGitHubLink
		found bool
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		at := a.now()
		if !s.ExpiresAt.After(at) {
			return ErrEdgeSessionExpired
		}

		got, err := readGitHubLink(ctx, state.ReadQueries(tx), s.Issuer, s.Subject)
		switch {
		case errors.Is(err, ErrNoGitHubLink):
		case err != nil:
			return err
		default:
			link, found = got, true
		}

		return createEdgeSession(ctx, tx, s, link, at)
	})
	if err != nil {
		return EdgeGitHubLink{}, false, err
	}

	return link, found, nil
}

// LinkGitHub links a subject of an issuer to the GitHub account GitHub just
// proved is theirs, from the standing session that began the proof, and answers
// how many of the subject's other sessions it ended.
//
// ONE TRANSACTION decides and writes it all:
//   - a GitHub account another subject of the issuer linked is refused,
//     ErrGitHubLinkedElsewhere, and nothing is written;
//   - the session must still stand and be the subject's, an issuer's, or the
//     link is not written, ErrEdgeSessionNotFound: an end that landed while
//     GitHub was being asked decides;
//   - the link replaces the one before, and every other standing session of the
//     subject that does not carry the new id ends as superseded, since it counts
//     as somebody the subject no longer is, or as nobody at GitHub.
func (a *Allocator) LinkGitHub(ctx context.Context, l NewGitHubLink) (int64, error) {
	switch {
	case strings.ContainsRune(l.Issuer, 0) || strings.ContainsRune(l.Subject, 0):
		// A LINK OUTLIVES ITS SESSION, so one for a subject no sign-in can make again
		// and no command line can name to remove would hold the account for good.
		return 0, errors.New("alloc: a link's issuer and subject hold no NUL")
	case l.Issuer == "" || l.Subject == "":
		return 0, errors.New("alloc: a link names its issuer and its subject")
	case l.GitHubID <= 0 || strings.TrimSpace(l.GitHubLogin) == "":
		return 0, errors.New("alloc: a link names GitHub's id and login for the account")
	case !edgeSessionID.MatchString(l.SessionID):
		return 0, errors.New("alloc: a link names the session it was proved from")
	}

	var superseded int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		// A DEADLINE ALREADY PAST WHEN THE WRITER IS REACHED refuses before anything is
		// read, so a late request learns nothing, not even whether another identity
		// holds the account; it is judged again, last, before the commit.
		at := a.now()
		if !l.NotAfter.IsZero() && !at.Before(l.NotAfter) {
			return ErrLinkTooLate
		}

		// THE SESSION STANDS BEFORE ANYTHING ELSE IS READ: one revoked while GitHub
		// answered learns nothing either.
		expires, err := standingUntil(ctx, tx, l.SessionID, l.Issuer, l.Subject, at)
		if err != nil {
			return err
		}

		holder, err := state.ReadQueries(tx).ReadEdgeGitHubLinkSubject(ctx, ledgerdb.ReadEdgeGitHubLinkSubjectParams{
			Issuer: l.Issuer, GithubID: l.GitHubID,
		})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("alloc: read who has linked GitHub account %d: %w", l.GitHubID, err)
		case holder != l.Subject:
			// EVEN A CONFLICT IS ANSWERED ONLY TO A REQUEST STILL VOUCHED FOR.
			if err := stillVouched(a.now(), l.NotAfter, expires); err != nil {
				return err
			}

			return ErrGitHubLinkedElsewhere
		}

		now := ts(at)
		w := state.WriteQueries(tx)

		set, err := w.SetEdgeSessionLink(ctx, ledgerdb.SetEdgeSessionLinkParams{
			LinkedID: l.GitHubID, LinkedLogin: l.GitHubLogin, SessionID: l.SessionID, Issuer: l.Issuer,
			Subject: l.Subject, Now: now,
		})
		switch {
		case err != nil:
			return fmt.Errorf("alloc: put the link on session %s: %w", l.SessionID, err)
		case set == 0:
			return ErrEdgeSessionNotFound
		}

		if err := w.UpsertEdgeGitHubLink(ctx, ledgerdb.UpsertEdgeGitHubLinkParams{
			Issuer: l.Issuer, Subject: l.Subject, GithubID: l.GitHubID, GithubLogin: l.GitHubLogin, LinkedAt: now,
			LinkedSession: l.SessionID,
		}); err != nil {
			return fmt.Errorf("alloc: write the GitHub link of %s: %w", l.Subject, err)
		}

		// THE SAME ACCOUNT UNDER A NEW LOGIN goes on every standing session carrying
		// its id: a rename keeps the id, and no session names the person by a login
		// GitHub has since given up.
		if _, err := w.RenameEdgeSessionsLinkedTo(ctx, ledgerdb.RenameEdgeSessionsLinkedToParams{
			LinkedLogin: l.GitHubLogin, Issuer: l.Issuer, Subject: l.Subject, LinkedID: l.GitHubID, Now: now,
		}); err != nil {
			return fmt.Errorf("alloc: put the current login on the sessions of %s: %w", l.Subject, err)
		}

		superseded, err = w.EndEdgeSessionsNotLinkedTo(ctx, ledgerdb.EndEdgeSessionsNotLinkedToParams{
			EndedAt: now, EndedReason: string(EdgeSuperseded), EndedBy: l.Subject, Issuer: l.Issuer,
			Subject: l.Subject, ExceptSession: l.SessionID, LinkedID: l.GitHubID,
		})
		if err != nil {
			return fmt.Errorf("alloc: end the sessions of %s the link superseded: %w", l.Subject, err)
		}

		return stillVouched(a.now(), l.NotAfter, expires)
	})
	if err != nil {
		return 0, err
	}

	return superseded, nil
}

// UnlinkGitHub removes a subject's link and ends every session of the subject
// still standing, in one transaction, answering whether there was a link and how
// many sessions it ended. A subject with no link is left alone. It is the
// operator's, and needs no session.
func (a *Allocator) UnlinkGitHub(ctx context.Context, issuer, subject, by string) (bool, int64, error) {
	return a.unlinkGitHub(ctx, issuer, subject, "", by, time.Time{}, 0)
}

// standingUntil is when session id expires, read in tx while it stands at at and
// is the subject's, signed in by an issuer; ErrEdgeSessionNotFound otherwise.
func standingUntil(ctx context.Context, tx *sql.Tx, id, issuer, subject string, at time.Time) (time.Time, error) {
	raw, err := state.ReadQueries(tx).ReadStandingIssuerSession(ctx, ledgerdb.ReadStandingIssuerSessionParams{
		SessionID: id, Issuer: issuer, Subject: subject, Now: ts(at),
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return time.Time{}, ErrEdgeSessionNotFound
	case err != nil:
		return time.Time{}, fmt.Errorf("alloc: read session %s: %w", id, err)
	}

	expires, err := time.Parse(timestampFormat, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("alloc: session %s's expiry %q: %w", id, raw, err)
	}

	return expires, nil
}

// stillVouched is the last judgement of a browser's link or unlink, made after
// every read and write of its transaction by a clock read then: the request's
// proxy token, when it came through one, and its session must both still hold,
// or the transaction rolls back.
func stillVouched(last, notAfter, expires time.Time) error {
	switch {
	case !notAfter.IsZero() && !last.Before(notAfter):
		return ErrLinkTooLate
	case !last.Before(expires):
		return ErrEdgeSessionNotFound
	}

	return nil
}

// UnlinkGitHubFrom is UnlinkGitHub asked from a person's own session: refused,
// ErrEdgeSessionNotFound with nothing removed, unless that session still stands
// and is the subject's, an issuer's, when the transaction runs. A browser whose
// session was revoked, or ended by a relink from another, must not remove the
// link that relink made.
//
// notAfter, when set, is when the request stops being vouched for, judged as a
// link's is: on entry and last, ErrLinkTooLate.
//
// expect is the GitHub id the person was shown linked: a link that has since
// become another account's is refused, ErrGitHubLinkChanged, with nothing removed
// and no session ended, so an old page never removes a newer link.
func (a *Allocator) UnlinkGitHubFrom(ctx context.Context, issuer, subject, sessionID string,
	notAfter time.Time, expect int64,
) (bool, int64, error) {
	if !edgeSessionID.MatchString(sessionID) {
		return false, 0, ErrEdgeSessionNotFound
	}
	if expect <= 0 {
		return false, 0, errors.New("alloc: a person's unlink names the account they were shown linked")
	}

	return a.unlinkGitHub(ctx, issuer, subject, sessionID, subject, notAfter, expect)
}

// ErrGitHubLinkChanged is a person's unlink of an account no longer the one
// linked: the link was replaced since they were shown it.
var ErrGitHubLinkChanged = errors.New("alloc: the linked GitHub account is not the one the request names")

func (a *Allocator) unlinkGitHub(ctx context.Context, issuer, subject, sessionID, by string,
	notAfter time.Time, expect int64,
) (bool, int64, error) {
	if issuer == "" || subject == "" {
		return false, 0, errors.New("alloc: unlinking names the issuer and the subject")
	}

	var (
		removed bool
		ended   int64
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		at := a.now()
		now := ts(at)

		var expires time.Time
		if sessionID != "" {
			if !notAfter.IsZero() && !at.Before(notAfter) {
				return ErrLinkTooLate
			}

			var err error
			if expires, err = standingUntil(ctx, tx, sessionID, issuer, subject, at); err != nil {
				return err
			}
		}

		// THE ACCOUNT THE PERSON WAS SHOWN, read in the transaction that removes it.
		if expect > 0 {
			current, err := readGitHubLink(ctx, state.ReadQueries(tx), issuer, subject)
			switch {
			case errors.Is(err, ErrNoGitHubLink):
			case err != nil:
				return err
			case current.GitHubID != expect:
				// ANSWERED ONLY TO A REQUEST STILL VOUCHED FOR, as every other answer.
				if err := stillVouched(a.now(), notAfter, expires); err != nil {
					return err
				}

				return ErrGitHubLinkChanged
			}
		}

		w := state.WriteQueries(tx)

		n, err := w.DeleteEdgeGitHubLink(ctx, ledgerdb.DeleteEdgeGitHubLinkParams{Issuer: issuer, Subject: subject})
		switch {
		case err != nil:
			return fmt.Errorf("alloc: remove the GitHub link of %s: %w", subject, err)
		case n == 0:
			// NOTHING TO REMOVE is answered only to a request still vouched for.
			if sessionID != "" {
				return stillVouched(a.now(), notAfter, expires)
			}

			return nil
		}
		removed = true

		ended, err = w.EndStandingEdgeSessionsOf(ctx, ledgerdb.EndStandingEdgeSessionsOfParams{
			EndedAt: now, EndedReason: string(EdgeUnlinked), EndedBy: by, Issuer: issuer, Subject: subject,
		})
		if err != nil {
			return fmt.Errorf("alloc: end the sessions of %s: %w", subject, err)
		}

		if sessionID != "" {
			return stillVouched(a.now(), notAfter, expires)
		}

		return nil
	})
	if err != nil {
		return false, 0, err
	}

	return removed, ended, nil
}

// GitHubLinks is a page of the links, by issuer and subject, after the link of
// afterIssuer and afterSubject (both empty for the first page), at most limit.
func (a *Allocator) GitHubLinks(ctx context.Context, afterIssuer, afterSubject string, limit int,
) ([]EdgeGitHubLink, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of links holds at least one")
	}

	var out []EdgeGitHubLink

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListEdgeGitHubLinks(ctx, ledgerdb.ListEdgeGitHubLinksParams{
			AfterIssuer: afterIssuer, AfterSubject: afterSubject, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the GitHub links: %w", err)
		}

		out = make([]EdgeGitHubLink, 0, len(rows))
		for _, r := range rows {
			out = append(out, EdgeGitHubLink{Issuer: r.Issuer, Subject: r.Subject, GitHubID: r.GithubID,
				GitHubLogin: r.GithubLogin, LinkedAt: parseStamp(r.LinkedAt), LinkedSession: r.LinkedSession})
		}

		return nil
	})

	return out, err
}
