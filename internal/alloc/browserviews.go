package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ErrBrowserLiveViewNotFound is a live view's token never minted, forgotten, or
// another application's.
var ErrBrowserLiveViewNotFound = errors.New("alloc: no such live view")

// ErrBrowserSessionEnding is a session whose release was asked, or that ended: nothing
// opens its view any more.
var ErrBrowserSessionEnding = errors.New("alloc: the browser session is ending")

// ErrTooManyBrowserLiveViews is a session holding browser.MaxStandingViews tokens that
// may still open a view.
var ErrTooManyBrowserLiveViews = errors.New("alloc: the browser session holds as many live views as it may")

// ErrBrowserLiveViewsHeld is a session holding browser.MaxSessionViews tokens in all,
// revoked ones among them until an hour after their revocation.
var ErrBrowserLiveViewsHeld = errors.New("alloc: the browser session holds as many live view tokens as it may keep")

// ErrBrowserLiveViewOfContext is a live view of a session of a context minted by a key
// that does not carry browser:contexts: the view shows, and takes input into, the
// context's sign-in.
var ErrBrowserLiveViewOfContext = errors.New("alloc: a live view of a context's session needs browser:contexts")

// ErrBrowserKeepAliveSession is a live view of a keep-alive's session (#1032), which is
// billet's and is watched by nobody.
var ErrBrowserKeepAliveSession = errors.New("alloc: a keep-alive's browser session is billet's")

// liveViewsKept is how long a revoked token is kept, so the edge's watch reads its
// revocation, before a mint for its session forgets it.
const liveViewsKept = time.Hour

// NewBrowserLiveView is a live view's token to record: its session, the application
// and key minting it, its mode, the SHA-256 of the token, and how long it may open
// views for.
type NewBrowserLiveView struct {
	SessionID, ApplicationID, KeyID string
	Mode                            browser.ViewMode
	Hash                            string
	TTL                             time.Duration
	// Contexts says the key carries browser:contexts, which a view of a session of a
	// context needs.
	Contexts bool
}

// MintBrowserLiveView records a live view's token for a session of the application,
// minted by a key that stands, while the session has not begun to end, and within the
// session's bound of tokens. A session another application's is one that does not
// exist.
func (a *Allocator) MintBrowserLiveView(ctx context.Context, n NewBrowserLiveView) (browser.LiveView, error) {
	switch {
	case !edgeSessionID.MatchString(n.SessionID):
		return browser.LiveView{}, ErrBrowserSessionNotFound
	case !edgeSessionID.MatchString(n.ApplicationID) || !edgeSessionID.MatchString(n.KeyID):
		return browser.LiveView{}, ErrApplicationNotFound
	case !n.Mode.Valid():
		return browser.LiveView{}, fmt.Errorf("%w: a live view's mode is view or input", ErrBrowserRefused)
	case !edgeSessionHash.MatchString(n.Hash):
		return browser.LiveView{}, errors.New("alloc: a live view's token is kept as its SHA-256, 64 lower-case hex digits")
	case n.TTL < browser.MinViewTTL || n.TTL > browser.MaxViewTTL:
		return browser.LiveView{}, fmt.Errorf("%w: a live view opens for %s to %s", ErrBrowserRefused,
			browser.MinViewTTL, browser.MaxViewTTL)
	}

	id, err := newLeaseID()
	if err != nil {
		return browser.LiveView{}, err
	}

	var out browser.LiveView

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := a.now()

		// THE KEY MINTING IT STANDS NOW, in this transaction and before anything is read for
		// it: a key revoked since the edge read it learns nothing of the session, as a
		// removed application's keys are revoked with it.
		if err := keyStandsTx(ctx, q, n.KeyID, n.ApplicationID, now); err != nil {
			return err
		}

		s, err := readSessionTx(ctx, q, n.SessionID)

		switch {
		case err != nil:
			return err
		case s.ApplicationID != n.ApplicationID:
			return ErrBrowserSessionNotFound
		case s.KeepAliveRun != "":
			return ErrBrowserKeepAliveSession
		case s.ContextID != "" && !n.Contexts:
			return ErrBrowserLiveViewOfContext
		case s.State.Terminal() || s.State == browser.StateReleasing || s.Request != browser.RequestNone:
			return ErrBrowserSessionEnding
		case s.State != browser.StateStarting && s.State != browser.StateRunning:
			// A STATE BILLET CANNOT READ is could-not-tell, never a credential.
			return fmt.Errorf("alloc: session %s reads a state billet does not know, %q", n.SessionID, s.State)
		}

		if _, err := q.DeleteRevokedBrowserLiveViewsOfSession(ctx,
			ledgerdb.DeleteRevokedBrowserLiveViewsOfSessionParams{
				SessionID: n.SessionID, Before: ts(now.Add(-liveViewsKept)),
			}); err != nil {
			return fmt.Errorf("alloc: forget session %s's revoked live views: %w", n.SessionID, err)
		}

		held, err := q.CountBrowserLiveViewsOfSession(ctx, n.SessionID)
		if err != nil {
			return fmt.Errorf("alloc: count session %s's live views: %w", n.SessionID, err)
		}

		if held >= browser.MaxSessionViews {
			return fmt.Errorf("%w: it holds %d", ErrBrowserLiveViewsHeld, held)
		}

		// COUNTED IN THE TRANSACTION THAT WRITES, so two mints at once cannot both pass a
		// count one short of the bound.
		standing, err := q.CountStandingBrowserLiveViews(ctx, ledgerdb.CountStandingBrowserLiveViewsParams{
			SessionID: n.SessionID, Now: ts(now),
		})
		if err != nil {
			return fmt.Errorf("alloc: count session %s's live views: %w", n.SessionID, err)
		}

		if standing >= browser.MaxStandingViews {
			return fmt.Errorf("%w: it holds %d; revoke one first", ErrTooManyBrowserLiveViews, standing)
		}

		expires := now.Add(n.TTL)

		if err := q.InsertBrowserLiveView(ctx, ledgerdb.InsertBrowserLiveViewParams{
			ViewID: id, SessionID: n.SessionID, ApplicationID: n.ApplicationID, KeyID: n.KeyID, Mode: string(n.Mode),
			TokenHash: n.Hash, CreatedAt: ts(now), ExpiresAt: ts(expires),
		}); err != nil {
			return fmt.Errorf("alloc: write a live view of session %s: %w", n.SessionID, err)
		}

		out = browser.LiveView{ID: id, SessionID: n.SessionID, ApplicationID: n.ApplicationID, KeyID: n.KeyID,
			Mode: n.Mode, CreatedAt: parseStamp(ts(now)), ExpiresAt: parseStamp(ts(expires))}

		return nil
	})

	return out, err
}

// keyStandsTx refuses with ErrApplicationNotFound a key that is not the application's,
// was revoked, has expired at now, or whose application was removed.
func keyStandsTx(ctx context.Context, q state.ReadOps, keyID, applicationID string, now time.Time) error {
	row, err := q.ReadApplicationKey(ctx, keyID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrApplicationNotFound
	case err != nil:
		return fmt.Errorf("alloc: read key %s: %w", keyID, err)
	}

	// THE EDGE'S OWN JUDGEMENT of a key, so the two never disagree on one.
	key := applicationKeyFrom(&row)
	if key.ApplicationID != applicationID || !key.StandsAt(now) {
		return ErrApplicationNotFound
	}

	return nil
}

func liveViewFrom(id, session, application, key, mode, created, expires, revoked, by string) browser.LiveView {
	return browser.LiveView{ID: id, SessionID: session, ApplicationID: application, KeyID: key,
		Mode: browser.ViewMode(mode), CreatedAt: parseStamp(created), ExpiresAt: parseStamp(expires),
		RevokedAt: endedStamp(revoked), RevokedBy: by}
}

// BrowserLiveViewByHash is the token whose SHA-256 is hash, whatever its state: the edge
// judges whether it opens a view.
func (a *Allocator) BrowserLiveViewByHash(ctx context.Context, hash string) (browser.LiveView, error) {
	if !edgeSessionHash.MatchString(hash) {
		return browser.LiveView{}, ErrBrowserLiveViewNotFound
	}

	var out browser.LiveView

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadBrowserLiveViewByHash(ctx, hash)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserLiveViewNotFound
		case err != nil:
			return fmt.Errorf("alloc: read a live view: %w", err)
		}

		out = liveViewFrom(r.ViewID, r.SessionID, r.ApplicationID, r.KeyID, r.Mode, r.CreatedAt, r.ExpiresAt,
			r.RevokedAt, r.RevokedBy)

		return nil
	})

	return out, err
}

// BrowserLiveView is the token id, whatever its state.
func (a *Allocator) BrowserLiveView(ctx context.Context, id string) (browser.LiveView, error) {
	if !edgeSessionID.MatchString(id) {
		return browser.LiveView{}, ErrBrowserLiveViewNotFound
	}

	var out browser.LiveView

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadBrowserLiveView(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserLiveViewNotFound
		case err != nil:
			return fmt.Errorf("alloc: read live view %s: %w", id, err)
		}

		out = liveViewFrom(r.ViewID, r.SessionID, r.ApplicationID, r.KeyID, r.Mode, r.CreatedAt, r.ExpiresAt,
			r.RevokedAt, r.RevokedBy)

		return nil
	})

	return out, err
}

// RevokeBrowserLiveView revokes the application's token id, by its key keyID, which must
// stand as the revoke is written, once: a token already revoked stays revoked as it was.
// Another application's token is one that does not exist. It answers the token as the
// transaction left it.
func (a *Allocator) RevokeBrowserLiveView(ctx context.Context, id, applicationID, keyID, by string,
) (browser.LiveView, error) {
	if !edgeSessionID.MatchString(id) {
		return browser.LiveView{}, ErrBrowserLiveViewNotFound
	}

	if err := checkActor(by); err != nil {
		return browser.LiveView{}, err
	}

	var out browser.LiveView

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := a.now()

		if err := keyStandsTx(ctx, q, keyID, applicationID, now); err != nil {
			return err
		}

		r, err := q.ReadBrowserLiveView(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserLiveViewNotFound
		case err != nil:
			return fmt.Errorf("alloc: read live view %s: %w", id, err)
		case r.ApplicationID != applicationID:
			return ErrBrowserLiveViewNotFound
		}

		out = liveViewFrom(r.ViewID, r.SessionID, r.ApplicationID, r.KeyID, r.Mode, r.CreatedAt, r.ExpiresAt,
			r.RevokedAt, r.RevokedBy)

		if r.RevokedAt != "" {
			return nil
		}

		if _, err := q.RevokeBrowserLiveView(ctx, ledgerdb.RevokeBrowserLiveViewParams{
			ViewID: id, RevokedAt: ts(now), RevokedBy: by,
		}); err != nil {
			return fmt.Errorf("alloc: revoke live view %s: %w", id, err)
		}

		out.RevokedAt, out.RevokedBy = parseStamp(ts(now)), by

		return nil
	})

	return out, err
}

// EndedBrowserLiveView is a token revoked, as the edge's watch reads it.
type EndedBrowserLiveView struct {
	ID        string
	RevokedAt time.Time
}

// BrowserLiveViewsRevokedSince is the tokens revoked after the cursor (since,
// afterID), oldest first, at most limit, as ApplicationKeysEndedSince pages.
func (a *Allocator) BrowserLiveViewsRevokedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]EndedBrowserLiveView, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of revoked live views holds at least one")
	}

	var out []EndedBrowserLiveView

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListBrowserLiveViewsRevokedSince(ctx,
			ledgerdb.ListBrowserLiveViewsRevokedSinceParams{Since: ts(since), AfterID: afterID, MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list the live views revoked since %s: %w", ts(since), err)
		}

		out = make([]EndedBrowserLiveView, 0, len(rows))
		for _, r := range rows {
			out = append(out, EndedBrowserLiveView{ID: r.ViewID, RevokedAt: endedStamp(r.RevokedAt)})
		}

		return nil
	})

	return out, err
}

// BrowserLiveViewsByID reads the tokens of ids in one statement, as the edge's
// reconciliation of the views open does; an id that names none is absent from the
// answer, and one that is not a token's id names none.
func (a *Allocator) BrowserLiveViewsByID(ctx context.Context, ids []string) ([]browser.LiveView, error) {
	// ONE ID IS THE ONE-ROW READ, the primary key's own lookup: a row read alone never
	// depends on the batched statement, which the watch's fallback reads one at a time.
	if len(ids) == 1 {
		v, err := a.BrowserLiveView(ctx, ids[0])

		switch {
		case errors.Is(err, ErrBrowserLiveViewNotFound):
			return nil, nil
		case err != nil:
			return nil, err
		}

		return []browser.LiveView{v}, nil
	}

	packed, err := packEdgeIDs(ids)
	if err != nil || packed == "" {
		return nil, err
	}

	var out []browser.LiveView

	err = a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadBrowserLiveViewsByID(ctx, packed)
		if err != nil {
			return fmt.Errorf("alloc: read %d live views: %w", len(ids), err)
		}

		out = make([]browser.LiveView, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			out = append(out, liveViewFrom(r.ViewID, r.SessionID, r.ApplicationID, r.KeyID, r.Mode, r.CreatedAt,
				r.ExpiresAt, r.RevokedAt, r.RevokedBy))
		}

		return nil
	})

	return out, err
}

// BrowserViewAdmission is a live view's token, the session it is for and the key that
// minted it, as one read of the ledger sees them together.
type BrowserViewAdmission struct {
	View    browser.LiveView
	Session browser.Session
	Key     ApplicationKey
}

// BrowserViewAdmission reads token id, its session and its key in one statement:
// ErrBrowserLiveViewNotFound when any of the three is gone.
func (a *Allocator) BrowserViewAdmission(ctx context.Context, id string) (BrowserViewAdmission, error) {
	if !edgeSessionID.MatchString(id) {
		return BrowserViewAdmission{}, ErrBrowserLiveViewNotFound
	}

	var out BrowserViewAdmission

	err := a.db.View(ctx, func(q querier) error {
		var err error

		out, err = viewAdmissionTx(ctx, state.ReadQueries(q), id)

		return err
	})

	return out, err
}

// viewAdmissionTx reads token id, its session and its key in one statement.
func viewAdmissionTx(ctx context.Context, q state.ReadOps, id string) (BrowserViewAdmission, error) {
	r, err := q.ReadBrowserViewAdmission(ctx, id)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return BrowserViewAdmission{}, ErrBrowserLiveViewNotFound
	case err != nil:
		return BrowserViewAdmission{}, fmt.Errorf("alloc: read live view %s's admission: %w", id, err)
	}

	return BrowserViewAdmission{
		View: liveViewFrom(r.ViewID, r.SessionID, r.ApplicationID, r.KeyID, r.Mode, r.CreatedAt, r.ExpiresAt,
			r.RevokedAt, r.RevokedBy),
		Session: browser.Session{ID: r.SessionID, ApplicationID: r.SessionApplicationID,
			State: browser.State(r.SessionState), ComputeID: r.SessionComputeID,
			Request: browser.Request(r.SessionRequest)},
		Key: ApplicationKey{ID: r.KeyID, ApplicationID: r.KeyApplicationID, CreatedAt: parseStamp(r.KeyCreatedAt),
			ExpiresAt: expiryStamp(r.KeyExpiresAt), RevokedAt: endedStamp(r.KeyRevokedAt),
			ApplicationRemovedAt: endedStamp(r.ApplicationRemovedAt)},
	}, nil
}

// ErrBrowserViewNotRunning is a live view's admission whose session is not running on the
// compute its stream was opened to.
var ErrBrowserViewNotRunning = errors.New("alloc: the live view's session is not running there")

// AdmitBrowserView is a live view's last admission, one read: token id with its session
// and its key, judged by the allocator's clock (application applicationID's token for
// session sessionID, of a mode billet knows, opening now, minted by a key of its
// application that stands, and the session that application's and running on
// computeID). It writes nothing and answers the session as it read it. The open is told
// by MarkBrowserViewOpened, once the edge has upgraded the viewer's connection, so no
// event names a view the edge refused (#1028).
//
// ErrBrowserLiveViewNotFound is every refusal of the token or its key, alike;
// ErrBrowserViewNotRunning a session that is not running on computeID.
func (a *Allocator) AdmitBrowserView(ctx context.Context, applicationID, id, sessionID, computeID string,
) (browser.Session, error) {
	if !edgeSessionID.MatchString(id) || !edgeSessionID.MatchString(applicationID) {
		return browser.Session{}, ErrBrowserLiveViewNotFound
	}

	var out browser.Session

	err := a.db.View(ctx, func(q querier) error {
		adm, err := viewAdmissionTx(ctx, state.ReadQueries(q), id)
		if err != nil {
			return err
		}

		now := a.now()
		v, k, s := &adm.View, &adm.Key, &adm.Session

		switch {
		case v.ApplicationID != applicationID || v.SessionID != sessionID || !v.Mode.Valid() || !v.OpensAt(now) ||
			k.ApplicationID != v.ApplicationID || !k.StandsAt(now) || s.ApplicationID != v.ApplicationID:
			return ErrBrowserLiveViewNotFound
		case s.State != browser.StateRunning || s.ComputeID != computeID:
			return fmt.Errorf("%w: session %s is %s", ErrBrowserViewNotRunning, s.ID, s.State)
		}

		out = adm.Session

		return nil
	})

	return out, err
}

// MarkBrowserViewOpened records that application applicationID's live view token id
// opened a view, once the edge upgraded the viewer's connection after AdmitBrowserView
// admitted it, and on the token's first open tells live_view.opened (#1028). A viewer
// that reconnects, which anyone holding the token may do in a loop, tells nothing past
// the first. It judges the token, its key and its session again, as its admission did
// but for the token's time: ErrBrowserLiveViewNotFound for a token not of applicationID,
// revoked, or whose key or application ended, and ErrBrowserViewNotRunning for session
// sessionID no longer running (its end taking the token with it included), each
// recording nothing.
func (a *Allocator) MarkBrowserViewOpened(ctx context.Context, applicationID, id, sessionID string) error {
	if !edgeSessionID.MatchString(id) || !edgeSessionID.MatchString(applicationID) {
		return ErrBrowserLiveViewNotFound
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		adm, err := viewAdmissionTx(ctx, q, id)
		if errors.Is(err, ErrBrowserLiveViewNotFound) {
			// A SESSION'S END TAKES ITS VIEWS' TOKENS WITH IT: a token gone with a session
			// that no longer runs is that session's stop, not the token's end.
			if s, serr := readSessionTx(ctx, q, sessionID); errors.Is(serr, ErrBrowserSessionNotFound) ||
				(serr == nil && s.ApplicationID == applicationID && s.State != browser.StateRunning) {
				return fmt.Errorf("%w: session %s no longer runs", ErrBrowserViewNotRunning, sessionID)
			}
		}

		if err != nil {
			return err
		}

		// JUDGED AGAIN, as its admission was but for its time, which an open view outlives:
		// a token revoked, a key or an application ended, or a session no longer running
		// since its admission records nothing, and the edge ends the view it opened.
		now := a.now()
		v, k, s := &adm.View, &adm.Key, &adm.Session

		switch {
		case v.ApplicationID != applicationID || !v.Mode.Valid() || !v.RevokedAt.IsZero() ||
			k.ApplicationID != v.ApplicationID || !k.StandsAt(now) || s.ApplicationID != v.ApplicationID:
			return ErrBrowserLiveViewNotFound
		case s.State != browser.StateRunning:
			return fmt.Errorf("%w: session %s is %s", ErrBrowserViewNotRunning, s.ID, s.State)
		}

		first, err := q.MarkBrowserLiveViewOpened(ctx, ledgerdb.MarkBrowserLiveViewOpenedParams{
			OpenedAt: ts(now), ViewID: v.ID})
		if err != nil {
			return fmt.Errorf("alloc: record live view %s's open: %w", v.ID, err)
		}

		if first == 0 {
			return nil
		}

		return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: v.ApplicationID, Type: appevent.LiveViewOpened,
			Data: appevent.Data{SessionID: v.SessionID, ViewID: v.ID, Mode: string(v.Mode)}})
	})
}
