package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// ErrBrowserSessionNotFound is a session id the ledger does not hold.
var ErrBrowserSessionNotFound = errors.New("alloc: no such browser session")

// ErrBrowserRefused is a session request or change refused as asked: a field it names
// is not one billet keeps, or the session or its golden is not where the request needs.
var ErrBrowserRefused = errors.New("alloc: the browser session request is refused")

// ErrGoldenRetired is a golden no longer published when a session of it is recorded: one a
// start chose before it was retired, answered with ErrNoCapacity, so a start asks again.
var ErrGoldenRetired = errors.New("alloc: the golden is no longer published")

// maxAskedIdentity bounds the identity a session's start sends, which the ledger keeps
// and every start of it sends again.
const maxAskedIdentity = 16 << 10

// BrowserSessionRequest asks for an application's browser session from a browser
// golden (#1022).
type BrowserSessionRequest struct {
	ApplicationID string
	// KeyID is the key that asked, which a stream to the session is held to.
	KeyID string
	// ContextID is a context to start from (#1023), empty for a fresh profile; and
	// ContextEpoch the epoch the caller read it at, which chose the golden and the
	// identity. Persist saves the context when the session is released, which makes it the
	// context's one writer; SaveTimeout bounds that save, and a persisting start while one
	// is in flight is told how long it may take.
	ContextID    string
	ContextEpoch int64
	Persist      bool
	SaveTimeout  time.Duration
	Interactive  bool
	GoldenID     string
	// Asked is the identity the session's engine is started with, as one JSON object
	// the caller checked, and Learn whether it learns the guest's own fields: kept, and
	// sent byte for byte by every start of the session.
	Asked string
	Learn bool
	// IdleTimeout and Lifetime end the session (after no activity, and absolutely), and
	// StartWithin bounds its start, each by asking for its release.
	IdleTimeout time.Duration
	Lifetime    time.Duration
	StartWithin time.Duration
	// KeepAliveRun is the keep-alive run the session is for (#1032), set only by
	// FireKeepAlive: such a session is placed only on a node that runs a probe
	// (KeepAliveWireVersion).
	KeepAliveRun string
}

// BrowserStarted is what a session's start proved: the engine's launch, Chrome's
// product, the identity it verified, and the start's measured times.
type BrowserStarted struct {
	Launch, Product, Identity  string
	RestoreMillis, StartMillis int64
}

// CreateBrowserSession admits a session against its application's quotas, places and
// charges its compute and records both, in one transaction: a session exists from the
// moment its compute is charged, and the quotas it is admitted by are read where they
// are spent, so two starts cannot each find the last one free.
//
// It is restored from a published browser golden, on a host that said it runs browser
// sessions at their wire, whose golden store is the golden's and whose fingerprint for
// the golden's image is the golden's exactly. A quota's refusal is the
// *application.Exceeded the quota answered.
func (a *Allocator) CreateBrowserSession(ctx context.Context, req BrowserSessionRequest) (browser.Session,
	workspace.Compute, error,
) {
	if err := checkBrowserRequest(req); err != nil {
		return browser.Session{}, workspace.Compute{}, err
	}

	var (
		s       browser.Session
		compute workspace.Compute
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		var err error

		s, compute, err = a.createSessionTx(ctx, tx, req, a.now())

		return err
	})
	if err != nil {
		return browser.Session{}, workspace.Compute{}, err
	}

	return s, compute, nil
}

// createSessionTx admits, places and records a session in tx, at now: CreateBrowserSession's
// one transaction, which a keep-alive's firing shares.
func (a *Allocator) createSessionTx(ctx context.Context, tx *sql.Tx, req BrowserSessionRequest, now time.Time,
) (browser.Session, workspace.Compute, error) {
	var (
		s       browser.Session
		compute workspace.Compute
	)

	err := func() error {
		q := state.WriteQueries(tx)

		// A CONTEXT'S WRITER AND ITS PIN ARE DECIDED WHERE THE SESSION IS RECORDED, as its
		// quotas are, so two persisting starts cannot each find the context free; and BEFORE
		// THE QUOTAS, so a writer that holds the application's last session still answers
		// which of the two waits is for, and how long.
		var fromVersion string

		if req.ContextID != "" {
			var err error
			if fromVersion, err = admitContextSessionTx(ctx, q, req, now); err != nil {
				return err
			}
		}

		if err := a.admitSessionTx(ctx, q, req.ApplicationID, now); err != nil {
			return err
		}

		golden, err := readGoldenTx(ctx, q, req.GoldenID)
		if err != nil {
			return err
		}

		switch {
		case golden.State != workspace.GoldenPublished:
			// A GOLDEN RETIRED SINCE IT WAS CHOSEN has no room for a session, which a start
			// asks of the next golden: no fault of the request's.
			return fmt.Errorf("%w: %w: golden %s is %s, and a session starts only from a published one",
				ErrNoCapacity, ErrGoldenRetired, golden.ID, golden.State)
		case golden.Kind != workspace.GoldenBrowser:
			// A SESSION ONLY FROM A BROWSER GOLDEN, by its kind: a repository's golden holds
			// what its repository's workspaces were admitted for.
			return fmt.Errorf("%w: golden %s is a repository's, and a session starts only from a browser golden",
				ErrBrowserRefused, golden.ID)
		}

		matching, err := goldenFingerprintHosts(ctx, q, golden)
		if err != nil {
			return err
		}

		// A GOLDEN NOT SHARED THROUGH ITS STORE IS RESTORED ONLY WHERE A COPY IS, as a
		// workspace's is.
		copies, err := q.ListGoldenCopies(ctx, golden.ID)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", golden.ID, err)
		}

		present := map[string]bool{}
		for _, cp := range copies {
			present[cp.Node] = workspace.CopyState(cp.State) == workspace.CopyPresent
		}

		// EVERY SESSION ONLY WHERE IT IS REFUSED WHAT A WORKSPACE IS (BrowserPublicWireVersion,
		// #1469), and a context's only where its profile can be carried (ContextWireVersion).
		minWire := max(BrowserWireVersion, BrowserPublicWireVersion)
		if req.ContextID != "" {
			minWire = max(minWire, ContextWireVersion)
		}

		// A KEEP-ALIVE'S SESSION ONLY WHERE ITS PROBE CAN BE ASKED (KeepAliveWireVersion).
		if req.KeepAliveRun != "" {
			minWire = max(minWire, KeepAliveWireVersion)
		}

		node, site, cost, ok, err := a.placeWorkspaceCompute(ctx, tx, golden.VCPU, golden.Memory,
			func(n nodeRow, c workspaceCaps) bool {
				return c.browsers && n.wire >= minWire && a.browserSiteOffered(n.site) && a.guestAdmits(c) &&
					n.provider == golden.Provider && c.store == golden.StoreID && matching[n.name] &&
					(golden.Shared || present[n.name])
			})
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("%w for a browser session of golden %s: no host that runs browser sessions on its "+
				"store%s%s, with its fingerprint, has %d vCPU and %s free", ErrNoCapacity, golden.ID,
				a.browserSiteWords(), a.guestWords(), golden.VCPU, golden.Memory)
		}

		sessionID, err := newLeaseID()
		if err != nil {
			return err
		}

		computeID, err := newLeaseID()
		if err != nil {
			return err
		}

		at := ts(now)

		compute = workspace.Compute{
			ID: computeID, Kind: workspace.KindBrowserSession, GoldenID: golden.ID, Node: node, Site: site,
			Provider: golden.Provider, StoreID: golden.StoreID, VCPU: cost.vcpu, Memory: cost.memory,
			Phase: workspace.PhasePlaced, CreatedAt: at,
		}

		if err := insertComputeTx(ctx, q, compute); err != nil {
			return err
		}

		s = browser.Session{
			ID: sessionID, ApplicationID: req.ApplicationID, KeyID: req.KeyID, ContextID: req.ContextID,
			Persist: req.Persist, FromVersion: fromVersion, Interactive: req.Interactive,
			GoldenID: golden.ID, State: browser.StateStarting, ComputeID: computeID, Asked: req.Asked,
			Learn: req.Learn, IdleTimeout: req.IdleTimeout.Truncate(time.Second), Deadline: now.Add(req.Lifetime).UTC(),
			StartBy: now.Add(req.StartWithin).UTC(), LastActivity: parseStamp(at), CreatedAt: parseStamp(at),
			KeepAliveRun: req.KeepAliveRun,
		}

		if err := q.InsertBrowserSession(ctx, ledgerdb.InsertBrowserSessionParams{
			ID: s.ID, ApplicationID: s.ApplicationID, KeyID: s.KeyID, ContextID: s.ContextID,
			Interactive: boolInt(s.Interactive), GoldenID: s.GoldenID, State: string(s.State), ComputeID: s.ComputeID,
			Asked: s.Asked, Learn: boolInt(s.Learn), IdleTimeoutS: int64(req.IdleTimeout / time.Second),
			Deadline: ts(s.Deadline), StartBy: ts(s.StartBy), LastActivityAt: at, CreatedAt: at,
			Persist: boolInt(s.Persist), FromVersion: s.FromVersion, KeepAliveRun: s.KeepAliveRun,
		}); err != nil {
			return fmt.Errorf("alloc: record browser session %s: %w", s.ID, err)
		}

		return nil
	}()
	if err != nil {
		return browser.Session{}, workspace.Compute{}, err
	}

	return s, compute, nil
}

// browserSiteOffered says whether a session may be placed at site: every site when none is
// configured.
func (a *Allocator) browserSiteOffered(site string) bool {
	return a.browserSites == nil || (site != "" && slices.Contains(a.browserSites, site))
}

// browserSiteWords is what a refused placement says of server.browsers.sites: nothing when it
// names none.
func (a *Allocator) browserSiteWords() string {
	if a.browserSites == nil {
		return ""
	}

	return " at a site server.browsers.sites names"
}

// checkBrowserRequest refuses a request whose fields billet does not keep, before
// anything is read.
func checkBrowserRequest(req BrowserSessionRequest) error {
	switch {
	case !edgeSessionID.MatchString(req.ApplicationID):
		return fmt.Errorf("%w: a session names its application by its id", ErrBrowserRefused)
	case req.KeyID != "" && !edgeSessionID.MatchString(req.KeyID):
		return fmt.Errorf("%w: a session names the key that asked by its id", ErrBrowserRefused)
	case req.ContextID != "" && !edgeSessionID.MatchString(req.ContextID):
		return fmt.Errorf("%w: a session names its context by its id", ErrBrowserRefused)
	case req.Persist && req.ContextID == "":
		// A SAVE NEEDS SOMEWHERE TO GO: a fresh profile persisted is a context nobody named.
		return fmt.Errorf("%w: a session persists only a context it names", ErrBrowserRefused)
	case req.Persist && req.SaveTimeout < time.Second:
		return fmt.Errorf("%w: a persisting session's save is bounded", ErrBrowserRefused)
	case workspace.CheckID(req.GoldenID) != nil:
		return fmt.Errorf("%w: a session names its golden by its id", ErrBrowserRefused)
	case req.Asked == "" || len(req.Asked) > maxAskedIdentity || strings.TrimSpace(req.Asked) != req.Asked:
		return fmt.Errorf("%w: a session's identity is one JSON object of at most %d bytes", ErrBrowserRefused,
			maxAskedIdentity)
	case req.IdleTimeout < time.Second || req.Lifetime < time.Second || req.StartWithin < time.Second:
		return fmt.Errorf("%w: a session's idle timeout, lifetime and start bound are each at least a second",
			ErrBrowserRefused)
	}

	return nil
}

// admitSessionTx refuses a session its application may not start now: one not
// registered, removed, or holding or starting as many as its quotas allow, read in the
// transaction that records the session.
func (a *Allocator) admitSessionTx(ctx context.Context, q state.WriteOps, applicationID string, now time.Time) error {
	row, err := q.ReadApplication(ctx, applicationID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrApplicationNotFound
	case err != nil:
		return fmt.Errorf("alloc: read application %s: %w", applicationID, err)
	}

	app := applicationFrom(&row)
	if !app.Stands() {
		return fmt.Errorf("%w: application %s", ErrApplicationRemoved, applicationID)
	}

	open, err := q.CountOpenBrowserSessionsOfApplication(ctx, applicationID)
	if err != nil {
		return fmt.Errorf("alloc: count application %s's sessions: %w", applicationID, err)
	}

	raw, err := q.ListBrowserSessionStartsSince(ctx, ledgerdb.ListBrowserSessionStartsSinceParams{
		ApplicationID: applicationID, Since: ts(now.Add(-time.Minute)),
	})
	if err != nil {
		return fmt.Errorf("alloc: read application %s's recent starts: %w", applicationID, err)
	}

	starts := make([]time.Time, 0, len(raw))
	for _, r := range raw {
		starts = append(starts, parseStamp(r))
	}

	return app.Quotas.AdmitSession(int(open), starts, now)
}

// MarkBrowserStarted records what a session's start proved, once its compute is
// recorded running: the session runs, and its CDP endpoint may be reached.
func (a *Allocator) MarkBrowserStarted(ctx context.Context, id string, epoch int64, started BrowserStarted) error {
	return a.moveSession(ctx, id, epoch, func(q state.WriteOps, s *browser.Session) error {
		if s.State != browser.StateStarting {
			return fmt.Errorf("%w: session %s is %s, not starting", ErrBadTransition, id, s.State)
		}

		c, err := readComputeTx(ctx, q, s.ComputeID)
		if err != nil {
			return err
		}

		if c.Phase != workspace.PhaseRunning {
			return fmt.Errorf("%w: session %s's compute is %s, not running", ErrBadTransition, id, c.Phase)
		}

		at := a.now()
		s.State, s.Launch, s.Product, s.Identity = browser.StateRunning, started.Launch, started.Product,
			started.Identity

		// A RELEASE ASKED WHILE IT STARTED is carried out at once: the session never runs
		// for its application.
		if s.Request == browser.RequestRelease {
			s.State = browser.StateReleasing
		}
		s.RestoreMillis, s.StartMillis = max(started.RestoreMillis, 0), max(started.StartMillis, 0)
		s.StartedAt, s.LastActivity = at, at

		// ITS START IS TOLD IN THE TRANSACTION THAT RECORDS IT (#1028), once: a session moves
		// out of starting only here.
		return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: s.ApplicationID, Type: appevent.SessionStarted,
			Data: appevent.Data{SessionID: s.ID, ContextID: s.ContextID, State: string(s.State)}})
	})
}

// RequestBrowserRelease records that a session's release was asked, and why. It ends
// nothing itself: the controller stops the session's compute, and only the compute's
// proof ends the session. Asking again is the same act; the first reason stands.
func (a *Allocator) RequestBrowserRelease(ctx context.Context, id string, reason browser.ReleaseReason,
	by string,
) error {
	if !reason.Valid() {
		return fmt.Errorf("%w: %q is not a reason a session is released for", ErrBrowserRefused, reason)
	}

	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a release names who asked", ErrBrowserRefused)
	}

	for {
		s, err := a.BrowserSession(ctx, id)
		if err != nil {
			return err
		}

		if s.Request == browser.RequestRelease || s.State.Terminal() {
			return nil
		}

		err = a.moveSession(ctx, id, s.Epoch, func(q state.WriteOps, s *browser.Session) error {
			// A TIMEOUT ASKS ONLY WHILE ONE IS DUE, judged from the row this transaction holds:
			// activity committed since the caller read the session moves it on, and the
			// timeout recorded is the one due now, which may have changed meanwhile.
			if timeoutReason(reason) {
				due, ok := s.Due(a.now())
				if !ok {
					return errNoLongerDue
				}

				reason = due
			}

			s.Request, s.Reason, s.RequestedBy, s.RequestedAt = browser.RequestRelease, reason, by, a.now()
			if s.State == browser.StateRunning {
				s.State = browser.StateReleasing
			}

			// AN IDLE TIMEOUT IS TOLD WHERE IT IS RECORDED (#1028): a release is asked once, and
			// the first reason stands, so it is told at most once.
			if reason != browser.ReleaseIdleTimeout {
				return nil
			}

			return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: s.ApplicationID,
				Type: appevent.SessionIdleTimeout, Data: appevent.Data{SessionID: s.ID, ContextID: s.ContextID,
					State: string(s.State), ReleaseReason: string(reason)}})
		})
		// A SESSION THAT MOVED MEANWHILE IS READ AGAIN, so a release asked while its start
		// was being recorded is never lost.
		if errors.Is(err, ErrFenced) {
			continue
		}

		if errors.Is(err, errNoLongerDue) {
			return nil
		}

		return err
	}
}

// errNoLongerDue is a timeout's release no longer due when it was to be recorded.
var errNoLongerDue = errors.New("alloc: the timeout is no longer due")

// timeoutReason says reason is one only time asks for, which is asked only while due.
func timeoutReason(reason browser.ReleaseReason) bool {
	return reason == browser.ReleaseIdleTimeout || reason == browser.ReleaseAbsoluteTimeout ||
		reason == browser.ReleaseFailedStart
}

// RecordBrowserActivity moves a session's last activity forward to at, while it is
// open: what its idle timeout runs from.
func (a *Allocator) RecordBrowserActivity(ctx context.Context, id string, at time.Time) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).RecordBrowserSessionActivity(ctx,
			ledgerdb.RecordBrowserSessionActivityParams{ID: id, At: ts(at)}); err != nil {
			return fmt.Errorf("alloc: record browser session %s's activity: %w", id, err)
		}

		return nil
	})
}

// BrowserSession reads one session.
func (a *Allocator) BrowserSession(ctx context.Context, id string) (browser.Session, error) {
	var out browser.Session

	err := a.db.View(ctx, func(q querier) error {
		var err error
		out, err = readSessionTx(ctx, state.ReadQueries(q), id)

		return err
	})

	return out, err
}

// OpenBrowserSessions is every session not yet ended, oldest first.
func (a *Allocator) OpenBrowserSessions(ctx context.Context) ([]browser.Session, error) {
	var out []browser.Session

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListOpenBrowserSessions(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the open browser sessions: %w", err)
		}

		out = sessionsFrom(rows)

		return nil
	})

	return out, err
}

// BrowserSessions is the newest sessions, at most limit, the ended ones only when
// asked for.
func (a *Allocator) BrowserSessions(ctx context.Context, includeEnded bool, limit int) ([]browser.Session, error) {
	var out []browser.Session

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListBrowserSessions(ctx, ledgerdb.ListBrowserSessionsParams{
			IncludeEnded: boolInt(includeEnded), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the browser sessions: %w", err)
		}

		out = sessionsFrom(rows)

		return nil
	})

	return out, err
}

// BrowserSessionsOf is one application's newest sessions, at most limit, the ended ones
// only when asked for.
func (a *Allocator) BrowserSessionsOf(ctx context.Context, applicationID string, includeEnded bool, limit int,
) ([]browser.Session, error) {
	var out []browser.Session

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListBrowserSessionsOfApplication(ctx,
			ledgerdb.ListBrowserSessionsOfApplicationParams{
				ApplicationID: applicationID, IncludeEnded: boolInt(includeEnded), MaxRows: int64(max(limit, 1)),
			})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's browser sessions: %w", applicationID, err)
		}

		out = sessionsFrom(rows)

		return nil
	})

	return out, err
}

// moveSession changes a session in one transaction, fenced on the epoch the caller
// read: edit sees the session as the ledger holds it and changes it in place.
func (a *Allocator) moveSession(ctx context.Context, id string, epoch int64,
	edit func(q state.WriteOps, s *browser.Session) error,
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSessionTx(ctx, q, id)
		if err != nil {
			return err
		}

		if s.Epoch != epoch {
			return fmt.Errorf("%w: browser session %s is at epoch %d, not %d", ErrFenced, id, s.Epoch, epoch)
		}

		if err := edit(q, &s); err != nil {
			return err
		}

		return setSessionTx(ctx, q, s)
	})
}

// setSessionTx writes a session's state and facts, fenced on the epoch it carries.
func setSessionTx(ctx context.Context, q state.WriteOps, s browser.Session) error {
	rows, err := q.SetBrowserSession(ctx, ledgerdb.SetBrowserSessionParams{
		ID: s.ID, Epoch: s.Epoch, State: string(s.State), Identity: s.Identity, Launch: s.Launch,
		Product: s.Product, LastActivityAt: stampOrEmpty(s.LastActivity), Request: string(s.Request),
		ReleaseReason: string(s.Reason), RequestedBy: s.RequestedBy, RequestedAt: stampOrEmpty(s.RequestedAt),
		RestoreMs: s.RestoreMillis, StartMs: s.StartMillis, StartedAt: stampOrEmpty(s.StartedAt),
		EndedAt: stampOrEmpty(s.EndedAt), Detail: boundDetail(s.Detail),
	})
	if err != nil {
		return fmt.Errorf("alloc: write browser session %s: %w", s.ID, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: browser session %s moved while it was being changed", ErrFenced, s.ID)
	}

	return nil
}

// sessionEndedTx ends the session a browser session's compute ran, in the transaction
// that recorded the compute's proof: released when it ran, failed when it never did.
// The proof is what ends it, and nothing else does.
func (a *Allocator) sessionEndedTx(ctx context.Context, q state.WriteOps, c workspace.Compute) error {
	row, err := q.ReadBrowserSessionOfCompute(ctx, c.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("alloc: read the session of compute %s: %w", c.ID, err)
	}

	s := sessionFrom(&row)
	if s.State.Terminal() {
		return nil
	}

	s.State = browser.StateReleased
	if s.StartedAt.IsZero() {
		s.State = browser.StateFailed
	}

	if s.Detail == "" && c.Phase == workspace.PhaseRefused {
		s.Detail = "its start proved nothing started: " + c.Detail
	}

	s.EndedAt = a.now()

	// A SAVE NOT KEPT BY NOW NEVER WILL BE: its profile went with the compute, and the
	// session says it was released without it.
	if s.Persist {
		if err := a.endPersistingTx(ctx, q, &s); err != nil {
			return err
		}
	}

	// ITS LIVE VIEWS END WITH IT: none opens anything any more.
	if _, err := q.DeleteBrowserLiveViewsOfSession(ctx, s.ID); err != nil {
		return fmt.Errorf("alloc: forget session %s's live views: %w", s.ID, err)
	}

	// A KEEP-ALIVE'S RUN ENDS WITH ITS SESSION (#1032), unknown when its probe never
	// answered, which its keep-alive backs off from.
	if s.KeepAliveRun != "" {
		if err := a.endKeepAliveRunTx(ctx, q, s.KeepAliveRun); err != nil {
			return err
		}
	}

	if err := setSessionTx(ctx, q, s); err != nil {
		return err
	}

	// ITS END IS TOLD WITH ITS PROOF (#1028), once: a session is ended only here, and only
	// from a state that is not already terminal. Its detail is never told: it may quote
	// what its node answered.
	ended := appevent.SessionEnded
	if s.State == browser.StateFailed {
		ended = appevent.SessionFailed
	}

	return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: s.ApplicationID, Type: ended,
		Data: appevent.Data{SessionID: s.ID, ContextID: s.ContextID, State: string(s.State),
			ReleaseReason: string(s.Reason)}})
}

func readSessionTx(ctx context.Context, q state.ReadOps, id string) (browser.Session, error) {
	row, err := q.ReadBrowserSession(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return browser.Session{}, ErrBrowserSessionNotFound
	}

	if err != nil {
		return browser.Session{}, fmt.Errorf("alloc: read browser session %s: %w", id, err)
	}

	return sessionFrom(&row), nil
}

func sessionsFrom(rows []ledgerdb.BrowserSession) []browser.Session {
	out := make([]browser.Session, 0, len(rows))
	for i := range rows {
		out = append(out, sessionFrom(&rows[i]))
	}

	return out
}

func sessionFrom(r *ledgerdb.BrowserSession) browser.Session {
	return browser.Session{
		ID: r.ID, ApplicationID: r.ApplicationID, KeyID: r.KeyID, ContextID: r.ContextID,
		Persist: r.Persist == 1, FromVersion: r.FromVersion, KeepAliveRun: r.KeepAliveRun,
		Interactive: r.Interactive == 1, GoldenID: r.GoldenID, State: browser.State(r.State), Epoch: r.Epoch,
		ComputeID: r.ComputeID, Asked: r.Asked, Learn: r.Learn == 1, Identity: r.Identity, Launch: r.Launch,
		Product: r.Product, IdleTimeout: time.Duration(r.IdleTimeoutS) * time.Second,
		Deadline: parseStamp(r.Deadline), StartBy: parseStamp(r.StartBy),
		LastActivity: parseStamp(r.LastActivityAt), Request: browser.Request(r.Request),
		Reason: browser.ReleaseReason(r.ReleaseReason), RequestedBy: r.RequestedBy,
		RequestedAt: parseStamp(r.RequestedAt), RestoreMillis: r.RestoreMs, StartMillis: r.StartMs,
		CreatedAt: parseStamp(r.CreatedAt), StartedAt: parseStamp(r.StartedAt), EndedAt: endedStamp(r.EndedAt),
		Detail: r.Detail,
	}
}

// stampOrEmpty is t as the ledger writes it, or empty for the zero time.
func stampOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return ts(t)
}

// Now is the allocator's clock: what a session's timeouts are judged against, and what
// its activity is stamped with.
func (a *Allocator) Now() time.Time { return a.now() }
