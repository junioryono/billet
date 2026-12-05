package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// A CONTEXT KEPT SIGNED IN (#1032): its schedule, its runs and what its probes found, each
// decided in the transaction that writes it. A slot fires once (the runs' unique index and
// the schedule's next slot moved in the transaction that fires it), a firing is admitted by
// the deployment's window in the transaction that records its session (so the window's cap
// is never passed), and context.needs_sign_in is raised in the transaction that records the
// sign-out that changed the schedule, once for each sign-out.

// ErrKeepAliveNotFound is a context with no keep-alive, or another application's.
var ErrKeepAliveNotFound = errors.New("alloc: no keep-alive for that browser context")

// ErrKeepAliveRefused is a keep-alive asked with a field billet does not keep.
var ErrKeepAliveRefused = errors.New("alloc: the keep-alive is refused")

// ErrKeepAliveMoved is a firing or a skip of a slot whose keep-alive moved since it was
// read: set again, paused, deleted, or its slot already taken. The caller reads it again.
var ErrKeepAliveMoved = errors.New("alloc: the keep-alive moved since it was read")

// ErrKeepAliveWindowFull is a firing the deployment's window refused: as many keep-alive
// sessions as it allows started within it. The slot stays due.
var ErrKeepAliveWindowFull = errors.New("alloc: the keep-alive window is full")

// KeepAliveSkip is a firing refused for a reason its slot is skipped for: the context with
// no READY version, or awaiting a sign-in after a sign-out.
type KeepAliveSkip struct{ Reason browser.RunReason }

func (e *KeepAliveSkip) Error() string {
	return "alloc: the keep-alive's slot is skipped: " + string(e.Reason)
}

// maxKeepAliveField bounds a probe's URL and selectors as the ledger keeps them; the probe's
// own grammar (guestbrowser.CheckProbe) is the caller's, and narrower.
const maxKeepAliveField = 2048

// keepAliveRunsKept is how long a keep-alive's ended runs are kept, which its view and an
// operator read.
const keepAliveRunsKept = 30 * 24 * time.Hour

// KeepAliveSet is a keep-alive as its application sets it.
type KeepAliveSet struct {
	ApplicationID, ContextID string
	Every                    time.Duration
	Probe                    browser.KeepAliveProbe
	// NextAt is its first slot, which the caller spreads.
	NextAt time.Time
	By     string
}

// SetKeepAlive records a context's keep-alive, or replaces it: its interval, its probe and
// its first slot, a pause cleared and its unknowns forgotten; what its last probe found is
// kept. Another application's context, or a deleted one, is ErrBrowserContextNotFound.
func (a *Allocator) SetKeepAlive(ctx context.Context, set KeepAliveSet) (browser.KeepAlive, error) {
	switch {
	case !edgeSessionID.MatchString(set.ApplicationID) || !edgeSessionID.MatchString(set.ContextID):
		return browser.KeepAlive{}, ErrBrowserContextNotFound
	case set.Every < time.Second:
		return browser.KeepAlive{}, fmt.Errorf("%w: a keep-alive runs at an interval of at least a second",
			ErrKeepAliveRefused)
	case set.NextAt.IsZero():
		return browser.KeepAlive{}, fmt.Errorf("%w: a keep-alive names its first slot", ErrKeepAliveRefused)
	case strings.TrimSpace(set.By) == "":
		return browser.KeepAlive{}, fmt.Errorf("%w: a keep-alive names who set it", ErrKeepAliveRefused)
	}

	for _, f := range []string{set.Probe.URL, set.Probe.SignedIn, set.Probe.SignedOut} {
		if f == "" || len(f) > maxKeepAliveField {
			return browser.KeepAlive{}, fmt.Errorf("%w: a keep-alive's probe names its page and its two selectors",
				ErrKeepAliveRefused)
		}
	}

	settings, err := newLeaseID()
	if err != nil {
		return browser.KeepAlive{}, err
	}

	var out browser.KeepAlive

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if _, err := standingContextTx(ctx, q, set.ApplicationID, set.ContextID); err != nil {
			return err
		}

		at := ts(a.now())

		if err := q.UpsertBrowserKeepAlive(ctx, ledgerdb.UpsertBrowserKeepAliveParams{
			ContextID: set.ContextID, ApplicationID: set.ApplicationID, EveryS: int64(set.Every / time.Second),
			ProbeUrl: set.Probe.URL, ProbeSignedIn: set.Probe.SignedIn, ProbeSignedOut: set.Probe.SignedOut,
			NextAt: ts(set.NextAt), Settings: settings, At: at, By: set.By,
		}); err != nil {
			return fmt.Errorf("alloc: record browser context %s's keep-alive: %w", set.ContextID, err)
		}

		row, err := q.ReadBrowserKeepAlive(ctx, set.ContextID)
		if err != nil {
			return fmt.Errorf("alloc: read browser context %s's keep-alive: %w", set.ContextID, err)
		}

		out = keepAliveFrom(&row)

		return nil
	})

	return out, err
}

// ClearKeepAlive stops keeping one of an application's contexts alive: ErrKeepAliveNotFound
// for a context with none. A run already started finishes; nothing fires after it.
func (a *Allocator) ClearKeepAlive(ctx context.Context, applicationID, contextID string) error {
	if !edgeSessionID.MatchString(applicationID) || !edgeSessionID.MatchString(contextID) {
		return ErrKeepAliveNotFound
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadBrowserKeepAlive(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrKeepAliveNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s's keep-alive: %w", contextID, err)
		case row.ApplicationID != applicationID:
			return ErrKeepAliveNotFound
		}

		if _, err := q.DeleteBrowserKeepAlive(ctx, contextID); err != nil {
			return fmt.Errorf("alloc: clear browser context %s's keep-alive: %w", contextID, err)
		}

		return nil
	})
}

// KeepAliveOf is one of an application's contexts' keep-alive and its newest run, nil for
// none: ErrKeepAliveNotFound for a context with no keep-alive, or another application's.
func (a *Allocator) KeepAliveOf(ctx context.Context, applicationID, contextID string) (browser.KeepAlive,
	*browser.KeepAliveRun, error,
) {
	if !edgeSessionID.MatchString(applicationID) || !edgeSessionID.MatchString(contextID) {
		return browser.KeepAlive{}, nil, ErrKeepAliveNotFound
	}

	var (
		k    browser.KeepAlive
		last *browser.KeepAliveRun
	)

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		row, err := q.ReadBrowserKeepAlive(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrKeepAliveNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s's keep-alive: %w", contextID, err)
		case row.ApplicationID != applicationID:
			return ErrKeepAliveNotFound
		}

		k = keepAliveFrom(&row)

		run, err := q.LatestBrowserKeepAliveRun(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s's newest keep-alive run: %w", contextID, err)
		default:
			r := keepAliveRunFrom(&run)
			last = &r
		}

		return nil
	})

	return k, last, err
}

// KeepAliveRun reads one keep-alive run.
func (a *Allocator) KeepAliveRun(ctx context.Context, id string) (browser.KeepAliveRun, error) {
	var out browser.KeepAliveRun

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).ReadBrowserKeepAliveRun(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrKeepAliveNotFound
		case err != nil:
			return fmt.Errorf("alloc: read keep-alive run %s: %w", id, err)
		}

		out = keepAliveRunFrom(&row)

		return nil
	})

	return out, err
}

// DueKeepAlives is the keep-alives due at now and not paused, the most overdue first, at
// most limit.
func (a *Allocator) DueKeepAlives(ctx context.Context, now time.Time, limit int) ([]browser.KeepAlive, error) {
	var out []browser.KeepAlive

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListDueBrowserKeepAlives(ctx, ledgerdb.ListDueBrowserKeepAlivesParams{
			Now: ts(now), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the keep-alives due: %w", err)
		}

		for i := range rows {
			out = append(out, keepAliveFrom(&rows[i]))
		}

		return nil
	})

	return out, err
}

// KeepAliveFire fires one slot of a keep-alive: as its caller read it (Epoch, Slot), the
// session its run starts (chosen by the caller from the context, as any session of it is),
// the deployment's window and its cap, and the slot after it.
type KeepAliveFire struct {
	ContextID string
	Epoch     int64
	Slot      time.Time
	Session   BrowserSessionRequest
	Window    time.Duration
	Cap       int
	Next      time.Time
}

// FireKeepAlive fires a keep-alive's slot in one transaction: the schedule as its caller
// read it, still due and not paused; its context standing with a READY version to keep, and
// not awaiting a sign-in after a sign-out (*KeepAliveSkip otherwise); fewer keep-alive
// sessions started within the deployment's window than its cap (ErrKeepAliveWindowFull);
// then its persisting session admitted, placed and recorded as any of the context's is, its
// run recorded beside it, and the schedule moved to its next slot. A session's refusal (the
// context's writer, a quota, no room) is answered as it is, and the slot is left due for
// SkipKeepAliveSlot.
func (a *Allocator) FireKeepAlive(ctx context.Context, fire KeepAliveFire) (browser.Session, browser.KeepAliveRun,
	error,
) {
	if fire.Window <= 0 || fire.Cap < 1 || !fire.Next.After(fire.Slot) {
		return browser.Session{}, browser.KeepAliveRun{}, fmt.Errorf("%w: a firing names its window, its cap and a "+
			"next slot after it", ErrKeepAliveRefused)
	}

	runID, err := newLeaseID()
	if err != nil {
		return browser.Session{}, browser.KeepAliveRun{}, err
	}

	var (
		s   browser.Session
		run browser.KeepAliveRun
	)

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)
		now := a.now()

		k, err := firingTx(ctx, q, fire, now)
		if err != nil {
			return err
		}

		c, err := standingContextTx(ctx, q, k.ApplicationID, k.ContextID)
		if err != nil {
			return err
		}

		switch {
		case c.ReadyVersion == "":
			return &KeepAliveSkip{Reason: browser.RunEmpty}
		case k.SignIn == browser.SignInSignedOut && c.ReadyVersion == k.SignOutVersion:
			// SIGNED OUT ON THIS VERSION: nothing a run of it does changes that until its end
			// user signs in again, which a newer READY version says.
			return &KeepAliveSkip{Reason: browser.RunSignedOutWait}
		}

		// THE WINDOW'S CAP, COUNTED WHERE THE SESSION IS RECORDED, so two controllers' passes
		// cannot each find the last start free.
		started, err := q.CountBrowserKeepAliveStartsSince(ctx, ts(now.Add(-fire.Window)))
		if err != nil {
			return fmt.Errorf("alloc: count the keep-alive sessions in the window: %w", err)
		}

		if started >= int64(fire.Cap) {
			return ErrKeepAliveWindowFull
		}

		req := fire.Session
		req.ApplicationID, req.ContextID, req.Persist, req.KeepAliveRun = k.ApplicationID, k.ContextID, true, runID

		if err := checkBrowserRequest(req); err != nil {
			return err
		}

		s, _, err = a.createSessionTx(ctx, tx, req, now)
		if err != nil {
			return err
		}

		run = browser.KeepAliveRun{ID: runID, ContextID: k.ContextID, ApplicationID: k.ApplicationID,
			Slot: fire.Slot.UTC(), Settings: k.Settings, SessionID: s.ID, CreatedAt: parseStamp(ts(now))}

		if err := insertKeepAliveRunTx(ctx, q, run); err != nil {
			return err
		}

		return a.advanceTx(ctx, q, k, fire.Next, now)
	})
	if err != nil {
		return browser.Session{}, browser.KeepAliveRun{}, err
	}

	return s, run, nil
}

// SkipKeepAliveSlot records a keep-alive's slot as skipped for reason, a run with no session,
// and moves the schedule to next: fenced as a firing is, ErrKeepAliveMoved for one that
// moved since it was read.
func (a *Allocator) SkipKeepAliveSlot(ctx context.Context, contextID string, epoch int64, slot time.Time,
	reason browser.RunReason, next time.Time,
) error {
	if !reason.Valid() || reason == "" || !next.After(slot) {
		return fmt.Errorf("%w: a skip names its reason and a next slot after it", ErrKeepAliveRefused)
	}

	runID, err := newLeaseID()
	if err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)
		now := a.now()

		k, err := firingTx(ctx, q, KeepAliveFire{ContextID: contextID, Epoch: epoch, Slot: slot}, now)
		if err != nil {
			return err
		}

		// A SLOT NOT RUN, OR NOT RUN FOR ROOM OR A QUOTA, counts as an unknown does, so its
		// back-off grows.
		if reason == browser.RunNotRun || reason == browser.RunNoCapacity || reason == browser.RunQuota {
			k.Attempts++
		}

		at := parseStamp(ts(now))

		if err := insertKeepAliveRunTx(ctx, q, browser.KeepAliveRun{ID: runID, ContextID: contextID,
			ApplicationID: k.ApplicationID, Slot: slot.UTC(), Settings: k.Settings, Reason: reason, CreatedAt: at,
			EndedAt: at}); err != nil {
			return err
		}

		return a.advanceTx(ctx, q, k, next, now)
	})
}

// firingTx reads a keep-alive for its firing as its caller read it: still at the epoch and
// the slot it read, not paused, and due at now.
func firingTx(ctx context.Context, q state.WriteOps, fire KeepAliveFire, now time.Time) (browser.KeepAlive, error) {
	row, err := q.ReadBrowserKeepAlive(ctx, fire.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return browser.KeepAlive{}, ErrKeepAliveMoved
	case err != nil:
		return browser.KeepAlive{}, fmt.Errorf("alloc: read browser context %s's keep-alive: %w", fire.ContextID, err)
	}

	k := keepAliveFrom(&row)

	if k.Epoch != fire.Epoch || !k.NextAt.Equal(fire.Slot) || k.Paused != "" || now.Before(k.NextAt) {
		return browser.KeepAlive{}, ErrKeepAliveMoved
	}

	return k, nil
}

// advanceTx moves a keep-alive to its next slot, and forgets its runs ended long ago.
func (a *Allocator) advanceTx(ctx context.Context, q state.WriteOps, k browser.KeepAlive, next, now time.Time) error {
	k.NextAt = next

	if err := setKeepAliveTx(ctx, q, k, now); err != nil {
		return err
	}

	if err := q.PruneBrowserKeepAliveRuns(ctx, ts(now.Add(-keepAliveRunsKept))); err != nil {
		return fmt.Errorf("alloc: forget old keep-alive runs: %w", err)
	}

	return nil
}

// RecordKeepAliveProbe records what a run's probe answered, once, and what it changes of
// its keep-alive: a sign-in clears a sign-out and its back-off; a sign-out is recorded with
// the READY version it was seen on, and raises context.needs_sign_in in this transaction
// when this write is what moved the keep-alive into it; an unknown backs off, or pauses for
// a reason no asking again changes. It answers whether context.needs_sign_in was raised.
func (a *Allocator) RecordKeepAliveProbe(ctx context.Context, runID string, answer browser.SignIn,
	reason browser.RunReason,
) (bool, error) {
	switch {
	case answer == "" || !answer.Valid() || !reason.Valid():
		return false, fmt.Errorf("%w: %q (%q) is not a probe's answer", ErrKeepAliveRefused, answer, reason)
	case (answer == browser.SignInUnknown) != (reason != ""):
		return false, fmt.Errorf("%w: only an unknown carries a reason, and it always does", ErrKeepAliveRefused)
	}

	var raised bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		raised, err = a.recordProbeTx(ctx, state.WriteQueries(tx), runID, answer, reason)

		return err
	})

	return raised, err
}

// recordProbeTx is RecordKeepAliveProbe's transaction, which a run's session ending without
// an answer shares (endKeepAliveRunTx).
func (a *Allocator) recordProbeTx(ctx context.Context, q state.WriteOps, runID string, answer browser.SignIn,
	reason browser.RunReason,
) (bool, error) {
	row, err := q.ReadBrowserKeepAliveRun(ctx, runID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, ErrKeepAliveNotFound
	case err != nil:
		return false, fmt.Errorf("alloc: read keep-alive run %s: %w", runID, err)
	case row.Answer != "":
		// ANSWERED ONCE: a probe asked again, or an answer that came after the run's session
		// ended, changes nothing.
		return false, nil
	}

	n, err := q.SetBrowserKeepAliveRunAnswer(ctx, ledgerdb.SetBrowserKeepAliveRunAnswerParams{
		ID: runID, Answer: string(answer), Reason: string(reason),
	})
	if err != nil {
		return false, fmt.Errorf("alloc: record keep-alive run %s's answer: %w", runID, err)
	}

	if n == 0 {
		return false, nil
	}

	krow, err := q.ReadBrowserKeepAlive(ctx, row.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		// ITS KEEP-ALIVE WAS CLEARED, or its context deleted: the run's answer is all there is.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read browser context %s's keep-alive: %w", row.ContextID, err)
	}

	k := keepAliveFrom(&krow)

	// A RUN OF SETTINGS SINCE REPLACED (another URL, other selectors, or the keep-alive
	// cleared and set again) tells the keep-alive nothing, and nor does one a newer run's
	// session has come after (a session that ended late): its answer is the run's alone.
	if row.Settings != k.Settings {
		return false, nil
	}

	latest, err := q.LatestBrowserKeepAliveSessionRun(ctx, row.ContextID)
	if err != nil {
		return false, fmt.Errorf("alloc: read browser context %s's newest keep-alive run: %w", row.ContextID, err)
	}

	if latest != row.ID {
		return false, nil
	}

	now := a.now()

	// WHAT ITS NEWEST DEFINITE PROBE FOUND, and when: an unknown says nothing of it.
	if answer != browser.SignInUnknown {
		k.SignIn, k.ProbedAt = answer, now
	}

	var raise bool

	switch answer {
	case browser.SignInSignedIn:
		k.Attempts, k.SignOutVersion, k.NeedsSignInAt = 0, "", time.Time{}
	case browser.SignInSignedOut:
		c, err := q.ReadBrowserContext(ctx, k.ContextID)
		if err != nil {
			return false, fmt.Errorf("alloc: read browser context %s: %w", k.ContextID, err)
		}

		// ONCE FOR EACH SIGN-OUT OF A VERSION: raised by the write that moves the keep-alive
		// into it, or that finds a newer version signed out than the one it was told of (its
		// end user signed in again, and that sign-in has ended too). A slot of the version told
		// of is skipped, so it is never told twice.
		if k.NeedsSignInAt.IsZero() || k.SignOutVersion != c.ReadyVersion {
			k.NeedsSignInAt, raise = now, true
		}

		k.Attempts, k.SignOutVersion = 0, c.ReadyVersion

		if raise {
			if err := a.contextNeedsSignInTx(ctx, q, k.ApplicationID, k.ContextID, c.ExternalID, now); err != nil {
				return false, err
			}
		}
	default:
		k.Attempts++

		if reason.Pauses() {
			k.Paused = reason
		} else if retry := now.Add(browser.RetryAfter(k.Attempts-1, k.Every)); retry.Before(k.NextAt) {
			k.NextAt = retry
		}
	}

	if err := setKeepAliveTx(ctx, q, k, now); err != nil {
		return false, err
	}

	return raise, nil
}

// endKeepAliveRunTx ends the run a keep-alive session was for, in the transaction that
// ended the session: a run whose probe never answered is recorded unknown, not run, which
// its keep-alive backs off from as from any unknown.
func (a *Allocator) endKeepAliveRunTx(ctx context.Context, q state.WriteOps, runID string) error {
	if _, err := a.recordProbeTx(ctx, q, runID, browser.SignInUnknown, browser.RunNotRun); err != nil &&
		!errors.Is(err, ErrKeepAliveNotFound) {
		return err
	}

	if _, err := q.EndBrowserKeepAliveRun(ctx, ledgerdb.EndBrowserKeepAliveRunParams{
		ID: runID, EndedAt: ts(a.now()), Answer: string(browser.SignInUnknown), Reason: string(browser.RunNotRun),
	}); err != nil {
		return fmt.Errorf("alloc: end keep-alive run %s: %w", runID, err)
	}

	return nil
}

// contextNeedsSignInTx raises context.needs_sign_in for an application's context (#1028),
// in the transaction that recorded the sign-out: its context by id and by the external id
// the application chose, and when it was probed, never what the page showed.
func (a *Allocator) contextNeedsSignInTx(ctx context.Context, q state.WriteOps, applicationID, contextID,
	externalID string, probedAt time.Time,
) error {
	return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: applicationID, Type: appevent.ContextNeedsSignIn,
		Data: appevent.Data{ContextID: contextID, ExternalID: externalID, ProbedAt: probedAt}})
}

// standingContextTx reads one of an application's standing contexts: another application's,
// or a deleted one, is ErrBrowserContextNotFound.
func standingContextTx(ctx context.Context, q state.ReadOps, applicationID, contextID string,
) (ledgerdb.BrowserContext, error) {
	row, err := q.ReadBrowserContext(ctx, contextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ledgerdb.BrowserContext{}, ErrBrowserContextNotFound
	case err != nil:
		return ledgerdb.BrowserContext{}, fmt.Errorf("alloc: read browser context %s: %w", contextID, err)
	case row.DeletedAt != "" || row.ApplicationID != applicationID:
		return ledgerdb.BrowserContext{}, ErrBrowserContextNotFound
	}

	return row, nil
}

// setKeepAliveTx writes a keep-alive's state, fenced on the epoch it carries.
func setKeepAliveTx(ctx context.Context, q state.WriteOps, k browser.KeepAlive, now time.Time) error {
	n, err := q.SetBrowserKeepAliveState(ctx, ledgerdb.SetBrowserKeepAliveStateParams{
		ContextID: k.ContextID, Epoch: k.Epoch, NextAt: ts(k.NextAt), Attempts: int64(k.Attempts),
		PausedReason: string(k.Paused), SignIn: string(k.SignIn), ProbedAt: stampOrEmpty(k.ProbedAt),
		SignOutVersion: k.SignOutVersion, NeedsSignInAt: stampOrEmpty(k.NeedsSignInAt), UpdatedAt: ts(now),
	})
	if err != nil {
		return fmt.Errorf("alloc: write browser context %s's keep-alive: %w", k.ContextID, err)
	}

	if n == 0 {
		return ErrKeepAliveMoved
	}

	return nil
}

func insertKeepAliveRunTx(ctx context.Context, q state.WriteOps, r browser.KeepAliveRun) error {
	if err := q.InsertBrowserKeepAliveRun(ctx, ledgerdb.InsertBrowserKeepAliveRunParams{
		ID: r.ID, ContextID: r.ContextID, ApplicationID: r.ApplicationID, Slot: ts(r.Slot), Settings: r.Settings,
		SessionID: r.SessionID,
		Answer:    string(r.Answer), Reason: string(r.Reason), CreatedAt: ts(r.CreatedAt), EndedAt: stampOrEmpty(r.EndedAt),
	}); err != nil {
		// THE SLOT'S UNIQUE INDEX refuses a second firing of one slot whatever the check
		// before it missed; writes are serialized and the firing is fenced on its epoch and
		// slot before this, so an error here is the ledger's, said as one.
		return fmt.Errorf("alloc: record keep-alive run of browser context %s at %s: %w", r.ContextID, ts(r.Slot),
			err)
	}

	return nil
}

func keepAliveFrom(r *ledgerdb.BrowserKeepaliveSchedule) browser.KeepAlive {
	return browser.KeepAlive{
		ContextID: r.ContextID, ApplicationID: r.ApplicationID, Every: time.Duration(r.EveryS) * time.Second,
		Probe:  browser.KeepAliveProbe{URL: r.ProbeUrl, SignedIn: r.ProbeSignedIn, SignedOut: r.ProbeSignedOut},
		NextAt: parseStamp(r.NextAt), Attempts: int(r.Attempts), Paused: browser.RunReason(r.PausedReason),
		SignIn: browser.SignIn(r.SignIn), ProbedAt: endedStamp(r.ProbedAt), SignOutVersion: r.SignOutVersion,
		NeedsSignInAt: endedStamp(r.NeedsSignInAt), Epoch: r.Epoch, Settings: r.Settings,
		CreatedAt: parseStamp(r.CreatedAt),
		CreatedBy: r.CreatedBy, UpdatedAt: parseStamp(r.UpdatedAt),
	}
}

func keepAliveRunFrom(r *ledgerdb.BrowserKeepaliveRun) browser.KeepAliveRun {
	return browser.KeepAliveRun{
		ID: r.ID, ContextID: r.ContextID, ApplicationID: r.ApplicationID, Slot: parseStamp(r.Slot),
		SessionID: r.SessionID, Answer: browser.SignIn(r.Answer), Reason: browser.RunReason(r.Reason),
		CreatedAt: parseStamp(r.CreatedAt), EndedAt: endedStamp(r.EndedAt), Settings: r.Settings,
	}
}
