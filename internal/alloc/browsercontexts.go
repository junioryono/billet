package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// AN APPLICATION'S BROWSER CONTEXTS (#1023): its saved browser state, each save a
// version sealed under the context's own data key and kept in an object store. A
// context's one writer is its open persisting session, read where it is decided, so no
// second record can disagree with it; a version is READY only once its object was read
// back and verified; and a deletion shreds the context's data key in the transaction
// that records it, so no copy of the store opens it again.

// The contexts' refusals.
var (
	// ErrBrowserContextNotFound is a context the ledger does not hold, or one deleted.
	ErrBrowserContextNotFound = errors.New("alloc: no such browser context")
	// ErrBrowserContextRefused is a context request a field of which billet does not
	// keep.
	ErrBrowserContextRefused = errors.New("alloc: the browser context request is refused")
	// ErrContextLocked is a context a persisting session holds: another persisting
	// session, or its deletion, waits for it to end.
	ErrContextLocked = errors.New("alloc: the browser context is held by a persisting session")
	// ErrContextNotReady is a context whose writer's save is in flight; ContextNotReady
	// carries how long to wait.
	ErrContextNotReady = errors.New("alloc: the browser context's save is in flight")
	// ErrContextExists is an external id a standing context of the application has;
	// ContextExists carries its id.
	ErrContextExists = errors.New("alloc: the application has a browser context of that external id")
	// ErrContextVersionRefused is a version that cannot be made READY: its context was
	// deleted or its data key changed, or it was written by an older Chrome than its
	// context is pinned to. It is settled failed.
	ErrContextVersionRefused = errors.New("alloc: the browser context version is refused")
)

// errReadyNotItsOwn is a ready pointer naming a version that is not its context's own READY
// one: a ledger not as billet wrote it, could-not-tell to a read.
var errReadyNotItsOwn = errors.New("alloc: a ready pointer that is not its context's own READY version")

// ContextNotReady is ErrContextNotReady with how long its save may still take, at
// least a second and at most thirty, which the API answers as Retry-After.
type ContextNotReady struct{ RetryAfter time.Duration }

func (e *ContextNotReady) Error() string {
	return ErrContextNotReady.Error() + "; ask again in " + e.RetryAfter.String()
}

func (e *ContextNotReady) Unwrap() error { return ErrContextNotReady }

// ContextExists is ErrContextExists naming the standing context.
type ContextExists struct{ ID string }

func (e *ContextExists) Error() string { return ErrContextExists.Error() + ": " + e.ID }

func (e *ContextExists) Unwrap() error { return ErrContextExists }

// The bounds of a context's records.
const (
	// maxChosenIdentity bounds a context's chosen identity, as a session's asked one is.
	maxChosenIdentity = maxAskedIdentity
	// minRetryAfter and maxRetryAfter bound a context_not_ready's wait.
	minRetryAfter = time.Second
	maxRetryAfter = 30 * time.Second
	// FailedBlobGrace is how long a failed version's object is left before it is removed:
	// longer than a store's bounded put, so a put still in flight when its save was
	// failed never lands after its removal.
	FailedBlobGrace = time.Hour
)

// BrowserContextRequest asks for an application's context.
type BrowserContextRequest struct {
	ApplicationID string
	// KeyID is the key that asked.
	KeyID      string
	ExternalID string
	// Chosen is the identity a session's browser chooses, as one JSON object of its
	// chosen fields the caller checked.
	Chosen     string
	EgressPool string
	Stealth    bool
}

// CreateBrowserContext admits a context against its application's contexts quota and
// records it, in one transaction: two creations at once cannot both find the last one
// free, and an external id a standing context of the application has is ContextExists.
func (a *Allocator) CreateBrowserContext(ctx context.Context, req BrowserContextRequest) (browser.Context, error) {
	switch {
	case !edgeSessionID.MatchString(req.ApplicationID):
		return browser.Context{}, fmt.Errorf("%w: a context names its application by its id",
			ErrBrowserContextRefused)
	case req.KeyID != "" && !edgeSessionID.MatchString(req.KeyID):
		return browser.Context{}, fmt.Errorf("%w: a context names the key that asked by its id",
			ErrBrowserContextRefused)
	case browser.CheckExternalID(req.ExternalID) != nil:
		return browser.Context{}, fmt.Errorf("%w: %w", ErrBrowserContextRefused, browser.CheckExternalID(req.ExternalID))
	case browser.CheckEgressPool(req.EgressPool) != nil:
		return browser.Context{}, fmt.Errorf("%w: %w", ErrBrowserContextRefused, browser.CheckEgressPool(req.EgressPool))
	case req.Stealth:
		// NO STEALTH UNTIL IT EXISTS (#1033): a context recorded as stealthy and run as
		// itself would be what it did not ask for.
		return browser.Context{}, fmt.Errorf("%w: stealth is not offered", ErrBrowserContextRefused)
	case req.Chosen == "" || len(req.Chosen) > maxChosenIdentity || strings.TrimSpace(req.Chosen) != req.Chosen:
		return browser.Context{}, fmt.Errorf("%w: a context's identity is one JSON object of at most %d bytes",
			ErrBrowserContextRefused, maxChosenIdentity)
	}

	var out browser.Context

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadApplication(ctx, req.ApplicationID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", req.ApplicationID, err)
		}

		app := applicationFrom(&row)
		if !app.Stands() {
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, req.ApplicationID)
		}

		existing, err := q.ReadBrowserContextByExternalID(ctx, ledgerdb.ReadBrowserContextByExternalIDParams{
			ApplicationID: req.ApplicationID, ExternalID: req.ExternalID,
		})

		switch {
		case err == nil:
			return &ContextExists{ID: existing.ID}
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read application %s's context: %w", req.ApplicationID, err)
		}

		held, err := q.CountStandingBrowserContextsOfApplication(ctx, req.ApplicationID)
		if err != nil {
			return fmt.Errorf("alloc: count application %s's contexts: %w", req.ApplicationID, err)
		}

		if err := app.Quotas.AdmitContext(int(held)); err != nil {
			return err
		}

		id, err := newLeaseID()
		if err != nil {
			return err
		}

		at := ts(a.now())

		if err := q.InsertBrowserContext(ctx, ledgerdb.InsertBrowserContextParams{
			ID: id, ApplicationID: req.ApplicationID, ExternalID: req.ExternalID, Chosen: req.Chosen,
			EgressPool: req.EgressPool, Stealth: 0, CreatedAt: at, CreatedBy: req.KeyID,
		}); err != nil {
			return fmt.Errorf("alloc: record browser context: %w", err)
		}

		out = browser.Context{ID: id, ApplicationID: req.ApplicationID, ExternalID: req.ExternalID,
			Chosen: req.Chosen, EgressPool: req.EgressPool, CreatedAt: parseStamp(at), CreatedBy: req.KeyID}

		return nil
	})

	return out, err
}

// BrowserContextView is a context with what its status is read from.
type BrowserContextView struct {
	Context browser.Context
	// Writer is its open persisting session, nil for none.
	Writer *browser.Writer
	// Newest is its newest version, nil for none; Ready its READY version, nil for none.
	Newest, Ready *browser.Version
	Status        browser.Status
}

// BrowserContext reads one context and what its status is made of. A deleted context
// is ErrBrowserContextNotFound.
func (a *Allocator) BrowserContext(ctx context.Context, id string) (BrowserContextView, error) {
	return a.browserContext(ctx, "", id)
}

// BrowserContextOf reads one of an application's contexts. ANOTHER APPLICATION'S IS NONE,
// told before anything else of it is read, so no fault reading what it holds answers
// differently from a context that does not exist.
func (a *Allocator) BrowserContextOf(ctx context.Context, applicationID, id string) (BrowserContextView, error) {
	if !edgeSessionID.MatchString(applicationID) {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	return a.browserContext(ctx, applicationID, id)
}

// browserContext reads context id, and only of applicationID when it is not empty.
func (a *Allocator) browserContext(ctx context.Context, applicationID, id string) (BrowserContextView, error) {
	if !edgeSessionID.MatchString(id) {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	var out BrowserContextView

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		row, err := q.ReadBrowserContext(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", id, err)
		}

		c := contextFrom(&row)
		if !c.Stands() || (applicationID != "" && c.ApplicationID != applicationID) {
			return ErrBrowserContextNotFound
		}

		out, err = contextViewTx(ctx, q, c)

		return err
	})

	return out, err
}

// BrowserContextByExternalID reads an application's standing context of an external id.
func (a *Allocator) BrowserContextByExternalID(ctx context.Context, applicationID, externalID string) (
	BrowserContextView, error,
) {
	if !edgeSessionID.MatchString(applicationID) || browser.CheckExternalID(externalID) != nil {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	var out BrowserContextView

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		row, err := q.ReadBrowserContextByExternalID(ctx, ledgerdb.ReadBrowserContextByExternalIDParams{
			ApplicationID: applicationID, ExternalID: externalID,
		})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s's context: %w", applicationID, err)
		}

		c := contextFrom(&row)

		out, err = contextViewTx(ctx, q, c)

		return err
	})

	return out, err
}

// contextViewTx reads what a context's status is made of.
func contextViewTx(ctx context.Context, q state.ReadOps, c browser.Context) (BrowserContextView, error) {
	out := BrowserContextView{Context: c}

	writer, held, err := contextWriterTx(ctx, q, c.ID)
	if err != nil {
		return out, err
	}

	if held {
		out.Writer = &writer
	}

	newest, err := q.ReadNewestBrowserContextVersion(ctx, c.ID)

	switch {
	case err == nil:
		v := versionFrom(&newest)
		out.Newest = &v
	case !errors.Is(err, sql.ErrNoRows):
		return out, fmt.Errorf("alloc: read browser context %s's newest version: %w", c.ID, err)
	}

	if c.ReadyVersion != "" {
		ready, err := q.ReadBrowserContextVersion(ctx, c.ReadyVersion)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			// A POINTER TO NO VERSION AT ALL is as wrong as one to another's.
			return out, fmt.Errorf("%w: browser context %s's ready version %s is not kept", errReadyNotItsOwn,
				c.ID, c.ReadyVersion)
		case err != nil:
			return out, fmt.Errorf("alloc: read browser context %s's ready version: %w", c.ID, err)
		}

		v := versionFrom(&ready)
		// A READY POINTER IS ITS CONTEXT'S OWN READY VERSION, or the ledger is not what billet
		// wrote: never one that would restore another context's profile.
		if v.ContextID != c.ID || v.State != browser.VersionReady {
			return out, fmt.Errorf("%w: browser context %s's ready version %s is %s of context %s", errReadyNotItsOwn,
				c.ID, v.ID, v.State, v.ContextID)
		}

		out.Ready = &v
	}

	out.Status = browser.StatusOf(&out.Context, out.Writer, out.Newest)

	return out, nil
}

// contextWriterTx is a context's open persisting session, and whether it has one. Two
// would be a ledger no admission of billet's wrote, and is answered as an error, never as
// either.
func contextWriterTx(ctx context.Context, q state.ReadOps, contextID string) (browser.Writer, bool, error) {
	rows, err := q.ListContextWriters(ctx, contextID)
	if err != nil {
		return browser.Writer{}, false, fmt.Errorf("alloc: read browser context %s's writer: %w", contextID, err)
	}

	switch len(rows) {
	case 0:
		return browser.Writer{}, false, nil
	case 1:
		return browser.Writer{SessionID: rows[0].ID, Releasing: browser.Request(rows[0].Request) ==
			browser.RequestRelease, RequestedAt: parseStamp(rows[0].RequestedAt)}, true, nil
	default:
		return browser.Writer{}, false, fmt.Errorf("alloc: browser context %s has %d writers, and admits one", contextID, len(rows))
	}
}

// BrowserContextVersion reads one version.
func (a *Allocator) BrowserContextVersion(ctx context.Context, id string) (browser.Version, error) {
	var out browser.Version

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).ReadBrowserContextVersion(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: no version %s", ErrBrowserContextNotFound, id)
		case err != nil:
			return fmt.Errorf("alloc: read browser context version %s: %w", id, err)
		}

		out = versionFrom(&row)

		return nil
	})

	return out, err
}

// BrowserContextVersionOfSession reads the version a persisting session saves, or
// ErrBrowserContextNotFound when its save has not begun.
func (a *Allocator) BrowserContextVersionOfSession(ctx context.Context, sessionID string) (browser.Version, error) {
	var out browser.Version

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).ReadBrowserContextVersionOfSession(ctx, sessionID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: session %s saves no version yet", ErrBrowserContextNotFound, sessionID)
		case err != nil:
			return fmt.Errorf("alloc: read session %s's version: %w", sessionID, err)
		}

		out = versionFrom(&row)

		return nil
	})

	return out, err
}

// RecordBrowserContextDataKey records a context's data key, wrapped outside the ledger,
// only while the context stands and the key it is wrapped under is current, and answers
// the context's data key: p, or the one already recorded.
//
// A CONTEXT'S OWN TWIN OF RecordDataKey: a delete that shreds a context's data key and a
// mint that races it are decided in one transaction each, so a deleted context never
// gets a data key again.
func (a *Allocator) RecordBrowserContextDataKey(ctx context.Context, contextID string, p DataKey) (DataKey, error) {
	switch {
	case checkHexID(p.ID) != nil:
		return DataKey{}, fmt.Errorf("%w: a data key's id: %w", ErrSealingKeyRefused, checkHexID(p.ID))
	case p.Domain != browserContextsDomain || p.Owner != contextID || p.Wrapped == "":
		return DataKey{}, fmt.Errorf("%w: a context's data key is its own, in the browser contexts' domain",
			ErrSealingKeyRefused)
	}

	var out DataKey

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := q.ReadBrowserContext(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", contextID, err)
		case c.DeletedAt != "":
			return ErrBrowserContextNotFound
		}

		dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: p.Domain, Owner: p.Owner})
		if err == nil {
			out = DataKey{ID: dk.ID, Domain: p.Domain, Owner: p.Owner, KeyID: dk.KeyID, Wrapped: dk.Wrapped}

			return nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read browser context %s's data key: %w", contextID, err)
		}

		current, err := q.CurrentSealingKey(ctx)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNoSealingKey
		case err != nil:
			return fmt.Errorf("alloc: read the current sealing key: %w", err)
		case current.ID != p.KeyID:
			return fmt.Errorf("%w: key %s is current now, not %s", ErrSealingKeyMoved, current.ID, p.KeyID)
		}

		if err := q.InsertSealingDataKey(ctx, ledgerdb.InsertSealingDataKeyParams{
			ID: p.ID, Domain: p.Domain, Owner: p.Owner, KeyID: p.KeyID, Wrapped: p.Wrapped, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record browser context %s's data key: %w", contextID, err)
		}

		out = p

		return nil
	})

	return out, err
}

// browserContextsDomain is sealing's domain for a context, spelled as the ledger keeps
// it (sealing.DomainBrowserContexts, which a ledger writer does not import).
const browserContextsDomain = "browser-contexts"

// DeleteBrowserContext deletes a standing context: it records the deletion and shreds the
// context's data key in one transaction, so nothing sealed for it opens from this ledger
// again, whatever copy of its objects survives. Its objects are removed afterwards, as
// housekeeping. A context a persisting session holds is ErrContextLocked.
func (a *Allocator) DeleteBrowserContext(ctx context.Context, id, by string) error {
	_, err := a.deleteBrowserContext(ctx, "", id, by)

	return err
}

// DeleteBrowserContextOf deletes one of an application's contexts, as DeleteBrowserContext
// does, and answers it as it stood when it was deleted, with the deletion's time. Another
// application's context is ErrBrowserContextNotFound, told in the transaction that deletes.
func (a *Allocator) DeleteBrowserContextOf(ctx context.Context, applicationID, id, by string) (
	BrowserContextView, error,
) {
	if !edgeSessionID.MatchString(applicationID) {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	return a.deleteBrowserContext(ctx, applicationID, id, by)
}

// deleteBrowserContext deletes context id, and only of applicationID when it is not empty.
func (a *Allocator) deleteBrowserContext(ctx context.Context, applicationID, id, by string) (
	BrowserContextView, error,
) {
	if !edgeSessionID.MatchString(id) {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	if strings.TrimSpace(by) == "" {
		return BrowserContextView{}, fmt.Errorf("%w: a deletion names who asked", ErrBrowserContextRefused)
	}

	var out BrowserContextView

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadBrowserContext(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", id, err)
		case row.DeletedAt != "", applicationID != "" && row.ApplicationID != applicationID:
			return ErrBrowserContextNotFound
		}

		_, held, err := contextWriterTx(ctx, q, id)
		if err != nil {
			return err
		}

		if held {
			return ErrContextLocked
		}

		// THE CONTEXT AS IT STOOD, read where it is deleted, so nothing saved between a
		// read and the deletion is answered otherwise.
		out, err = contextViewTx(ctx, q, contextFrom(&row))
		if errors.Is(err, errReadyNotItsOwn) {
			// A DELETION OF A CONTEXT WHOSE READY POINTER IS NOT ITS OWN still goes ahead: its key
			// is shredded, and its answer names no ready version.
			c := contextFrom(&row)
			c.ReadyVersion = ""
			out, err = contextViewTx(ctx, q, c)
		}

		if err != nil {
			return err
		}

		at := ts(a.now())
		out.Context.DeletedAt = parseStamp(at)

		if _, err := q.MarkBrowserContextDeleted(ctx, ledgerdb.MarkBrowserContextDeletedParams{
			DeletedAt: at, DeletedBy: by, ID: id,
		}); err != nil {
			return fmt.Errorf("alloc: record browser context %s's deletion: %w", id, err)
		}

		shredded, err := q.ShredSealingDataKey(ctx, ledgerdb.ShredSealingDataKeyParams{
			Domain: browserContextsDomain, Owner: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: shred browser context %s's data key: %w", id, err)
		}

		// ITS KEEP-ALIVE GOES WITH IT (#1032): nothing fires for a context that is gone.
		if _, err := q.DeleteBrowserKeepAlive(ctx, id); err != nil {
			return fmt.Errorf("alloc: clear browser context %s's keep-alive: %w", id, err)
		}

		detail := "the context is deleted and its data key destroyed"
		if shredded == 0 {
			detail = "the context is deleted; it had no data key"
		}

		if err := a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventShred,
			Domain: browserContextsDomain, Owner: id, Actor: by, Detail: detail}); err != nil {
			return err
		}

		// ITS DELETION IS TOLD WHERE IT IS RECORDED (#1028), once: a context standing is
		// deleted once.
		return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: row.ApplicationID, Type: appevent.ContextDeleted,
			Data: appevent.Data{ContextID: id, ExternalID: row.ExternalID}})
	})

	return out, err
}

// deleteApplicationContextsTx deletes every standing context of a removed application
// and shreds the data key of every context it ever kept, in the transaction that
// removes it (ADR-044): one statement each, bounded by its contexts quota.
func (a *Allocator) deleteApplicationContextsTx(ctx context.Context, q state.WriteOps, applicationID, by string,
) error {
	deleted, err := q.MarkApplicationBrowserContextsDeleted(ctx, ledgerdb.MarkApplicationBrowserContextsDeletedParams{
		DeletedAt: ts(a.now()), DeletedBy: by, ApplicationID: applicationID,
	})
	if err != nil {
		return fmt.Errorf("alloc: delete application %s's browser contexts: %w", applicationID, err)
	}

	if err := q.DeleteBrowserKeepAlivesOfApplication(ctx, applicationID); err != nil {
		return fmt.Errorf("alloc: clear application %s's keep-alives: %w", applicationID, err)
	}

	shredded, err := q.ShredApplicationBrowserContextDataKeys(ctx, applicationID)
	if err != nil {
		return fmt.Errorf("alloc: shred application %s's browser contexts' data keys: %w", applicationID, err)
	}

	if deleted == 0 && shredded == 0 {
		return nil
	}

	return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventShred, Domain: browserContextsDomain,
		Owner: "application:" + applicationID, Actor: by,
		Detail: strconv.FormatInt(deleted, 10) + " contexts deleted with their application and " +
			strconv.FormatInt(shredded, 10) + " data keys destroyed"})
}

// admitContextSessionTx decides a session started from a context, in the transaction
// that records it: the context stands and is the application's and is as the caller read
// it, and a persisting session is refused while another holds the context
// (ErrContextLocked) or its save is in flight (ContextNotReady). It answers the READY
// version the session starts from, empty for none.
func admitContextSessionTx(ctx context.Context, q state.WriteOps, req BrowserSessionRequest, now time.Time,
) (string, error) {
	row, err := q.ReadBrowserContext(ctx, req.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrBrowserContextNotFound
	case err != nil:
		return "", fmt.Errorf("alloc: read browser context %s: %w", req.ContextID, err)
	case row.DeletedAt != "" || row.ApplicationID != req.ApplicationID:
		// ANOTHER APPLICATION'S CONTEXT IS ONE THAT DOES NOT EXIST.
		return "", ErrBrowserContextNotFound
	case row.Epoch != req.ContextEpoch:
		// THE CONTEXT MOVED SINCE ITS CALLER CHOSE THE GOLDEN AND THE IDENTITY: it reads it
		// again.
		return "", fmt.Errorf("%w: browser context %s is at epoch %d, not %d", ErrFenced, req.ContextID, row.Epoch,
			req.ContextEpoch)
	}

	if err := pinHeldTx(ctx, q, &row, req); err != nil {
		return "", err
	}

	if !req.Persist {
		return row.ReadyVersion, nil
	}

	if err := writerAdmitsTx(ctx, q, req.ContextID, req.SaveTimeout, now); err != nil {
		return "", err
	}

	return row.ReadyVersion, nil
}

// writerAdmitsTx is whether context contextID's writer admits another persisting session:
// none with no writer, ErrContextLocked while it runs, and a ContextNotReady naming the
// wait while its save is in flight.
func writerAdmitsTx(ctx context.Context, q state.ReadOps, contextID string, saveTimeout time.Duration,
	now time.Time,
) error {
	writer, held, err := contextWriterTx(ctx, q, contextID)
	if err != nil {
		return err
	}

	switch {
	case !held:
		return nil
	case !writer.Releasing:
		return ErrContextLocked
	}

	// A SAVE IN FLIGHT: how long it may still take, from its own bound when it has begun
	// and from its release otherwise.
	saveBy := writer.RequestedAt.Add(saveTimeout)

	version, err := q.ReadBrowserContextVersionOfSession(ctx, writer.SessionID)

	switch {
	case err == nil:
		saveBy = parseStamp(version.SaveBy)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read session %s's version: %w", writer.SessionID, err)
	}

	return &ContextNotReady{RetryAfter: min(max(saveBy.Sub(now), minRetryAfter), maxRetryAfter)}
}

// ContextWriterAdmits is whether one of an application's contexts admits another persisting
// session now, as the transaction that records one decides it: read alone, so a start
// says why before it chooses a golden, and decided again where a session is recorded.
func (a *Allocator) ContextWriterAdmits(ctx context.Context, applicationID, contextID string,
	saveTimeout time.Duration,
) error {
	if !edgeSessionID.MatchString(applicationID) || !edgeSessionID.MatchString(contextID) {
		return ErrBrowserContextNotFound
	}

	return a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		row, err := q.ReadBrowserContext(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", contextID, err)
		case row.DeletedAt != "", row.ApplicationID != applicationID:
			return ErrBrowserContextNotFound
		}

		return writerAdmitsTx(ctx, q, contextID, saveTimeout, a.now())
	})
}

// pinHeldTx refuses a session that does not keep its context's pin: on the pinned golden
// while it is published, sending the pinned identity whole and learning nothing; off it
// only once it is not, learning the guest's own fields. A context with no pin learns.
func pinHeldTx(ctx context.Context, q state.ReadOps, c *ledgerdb.BrowserContext, req BrowserSessionRequest) error {
	onPin := c.Pinned != "" && req.GoldenID == c.PinnedGoldenID

	switch {
	case onPin && (req.Learn || req.Asked != c.Pinned):
		return fmt.Errorf("%w: a session on its context's pinned golden sends its pinned identity and learns nothing",
			ErrBrowserRefused)
	case !onPin && !req.Learn:
		return fmt.Errorf("%w: a session off its context's pin learns the guest's own fields", ErrBrowserRefused)
	case c.Pinned == "" || onPin:
		return nil
	}

	pinned, err := readGoldenTx(ctx, q, c.PinnedGoldenID)

	switch {
	case errors.Is(err, ErrGoldenNotFound):
		return nil
	case err != nil:
		return err
	case pinned.State == workspace.GoldenPublished:
		// THE PIN HOLDS WHILE ITS GOLDEN IS PUBLISHED: a context moves forward only once
		// its golden is retired, never beside it.
		return fmt.Errorf("%w: browser context %s runs on golden %s while it is published", ErrBrowserRefused, c.ID,
			c.PinnedGoldenID)
	}

	return nil
}

// ContextSave begins a persisting session's save: the version it writes, where its
// object is kept, the data key it is sealed under and the bound on the save.
type ContextSave struct {
	SessionID, VersionID, ObjectKey, Store, DataKeyID string
	SaveBy                                            time.Time
}

// BeginContextSave records a persisting session's save as a saving version, once: asked
// again, it answers the version it recorded. Only a session asked to release that is its
// context's writer saves, and only while the context stands; the version records the
// golden, Chrome build and identity the session ran with, which it pins once READY.
func (a *Allocator) BeginContextSave(ctx context.Context, save ContextSave) (browser.Version, error) {
	switch {
	case !edgeSessionID.MatchString(save.SessionID), !edgeSessionID.MatchString(save.VersionID),
		save.ObjectKey == "", save.Store == "", checkHexID(save.DataKeyID) != nil, save.SaveBy.IsZero():
		return browser.Version{}, fmt.Errorf("%w: a save names its session, version, object, data key and bound",
			ErrBrowserContextRefused)
	}

	var out browser.Version

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		existing, err := q.ReadBrowserContextVersionOfSession(ctx, save.SessionID)
		if err == nil {
			out = versionFrom(&existing)

			return nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read session %s's version: %w", save.SessionID, err)
		}

		s, err := readSessionTx(ctx, q, save.SessionID)
		if err != nil {
			return err
		}

		switch {
		case !s.Persist || s.ContextID == "":
			return fmt.Errorf("%w: session %s does not persist a context", ErrBrowserContextRefused, s.ID)
		case s.State.Terminal() || s.Request != browser.RequestRelease:
			return fmt.Errorf("%w: session %s is %s and not asked to release", ErrBadTransition, s.ID, s.State)
		case s.StartedAt.IsZero() || s.Product == "" || s.Identity == "":
			return fmt.Errorf("%w: session %s never ran, so it has nothing to save", ErrBadTransition, s.ID)
		}

		// A KEEP-ALIVE SAVES ONLY A PROVED SIGN-IN (#1032), decided here where its save is
		// begun, whatever its controller decided before.
		if s.KeepAliveRun != "" {
			run, err := q.ReadBrowserKeepAliveRun(ctx, s.KeepAliveRun)
			if err != nil {
				return fmt.Errorf("alloc: read keep-alive run %s: %w", s.KeepAliveRun, err)
			}

			if browser.SignIn(run.Answer) != browser.SignInSignedIn {
				return fmt.Errorf("%w: keep-alive session %s's probe proved no sign-in, so it saves nothing",
					ErrBrowserContextRefused, s.ID)
			}
		}

		c, err := q.ReadBrowserContext(ctx, s.ContextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", s.ContextID, err)
		case c.DeletedAt != "":
			return ErrBrowserContextNotFound
		}

		chrome, err := browser.ChromeBuild(s.Product)
		if err != nil {
			return fmt.Errorf("%w: session %s's product: %w", ErrBrowserContextRefused, s.ID, err)
		}

		at := ts(a.now())

		if err := q.InsertBrowserContextVersion(ctx, ledgerdb.InsertBrowserContextVersionParams{
			ID: save.VersionID, ContextID: s.ContextID, SessionID: s.ID, State: string(browser.VersionSaving),
			GoldenID: s.GoldenID, Chrome: chrome, Identity: s.Identity, ObjectKey: save.ObjectKey, Store: save.Store,
			DataKeyID: save.DataKeyID, SaveBy: ts(save.SaveBy), CreatedAt: at,
		}); err != nil {
			return fmt.Errorf("alloc: record session %s's save: %w", s.ID, err)
		}

		row, err := q.ReadBrowserContextVersion(ctx, save.VersionID)
		if err != nil {
			return fmt.Errorf("alloc: read session %s's save: %w", s.ID, err)
		}

		out = versionFrom(&row)

		return nil
	})

	return out, err
}

// RecordContextSaved records what a saving version's writer's node said of the profile
// it saved: its size and SHA-256, which the object's read-back is held to. Written once;
// asked again with the same answer, it is the same act.
func (a *Allocator) RecordContextSaved(ctx context.Context, versionID string, size int64, digest string) error {
	if size <= 0 || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: a saved profile has a size and a SHA-256", ErrBrowserContextRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		n, err := q.RecordBrowserContextVersionSaved(ctx, ledgerdb.RecordBrowserContextVersionSavedParams{
			PlainSize: size, PlainDigest: digest, ID: versionID,
		})
		if err != nil {
			return fmt.Errorf("alloc: record version %s's profile: %w", versionID, err)
		}

		if n > 0 {
			return nil
		}

		v, err := q.ReadBrowserContextVersion(ctx, versionID)
		if err != nil {
			return fmt.Errorf("alloc: read version %s: %w", versionID, err)
		}

		if v.State == string(browser.VersionSaving) && v.PlainSize == size && v.PlainDigest == digest {
			return nil
		}

		return fmt.Errorf("%w: version %s is %s, with another profile recorded", ErrBadTransition, versionID, v.State)
	})
}

// MarkContextVersionReady makes a saving version its context's READY version, once its
// object was read back and verified: the version before it is superseded, and the
// context pinned to the golden, Chrome build and identity it was written with. A context
// deleted meanwhile, a data key that is not the one the version was sealed under, or a
// version written by an older Chrome than its context is pinned to settles it failed, as
// ErrContextVersionRefused.
func (a *Allocator) MarkContextVersionReady(ctx context.Context, versionID string, sealedSize int64,
	dataKeyID string,
) error {
	var refused error

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		row, err := q.ReadBrowserContextVersion(ctx, versionID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: no version %s", ErrBrowserContextNotFound, versionID)
		case err != nil:
			return fmt.Errorf("alloc: read version %s: %w", versionID, err)
		}

		v := versionFrom(&row)

		switch {
		case v.State == browser.VersionReady:
			return nil
		case v.State != browser.VersionSaving:
			return fmt.Errorf("%w: version %s is %s", ErrBadTransition, versionID, v.State)
		case v.PlainDigest == "" || sealedSize <= 0:
			return fmt.Errorf("%w: version %s's profile was never recorded", ErrBadTransition, versionID)
		}

		why, err := readyRefusalTx(ctx, q, v, dataKeyID, a.now())
		if err != nil {
			return err
		}

		if why != "" {
			refused = fmt.Errorf("%w: %s", ErrContextVersionRefused, why)

			return a.failVersionTx(ctx, q, versionID, why)
		}

		c, err := q.ReadBrowserContext(ctx, v.ContextID)
		if err != nil {
			return fmt.Errorf("alloc: read browser context %s: %w", v.ContextID, err)
		}

		if c.ReadyVersion != "" {
			n, err := q.SupersedeBrowserContextVersion(ctx, ledgerdb.SupersedeBrowserContextVersionParams{
				SettledAt: now, ID: c.ReadyVersion, ContextID: c.ID,
			})
			if err != nil {
				return fmt.Errorf("alloc: supersede version %s: %w", c.ReadyVersion, err)
			}

			// THE READY VERSION IT REPLACES IS ITS CONTEXT'S OWN, or the ledger is not what billet
			// wrote: never another context's retired by this save, which fails at once, as a
			// refusal does, rather than being asked again until its bound.
			if n != 1 {
				why := "its context's ready version is not its own READY version"
				refused = fmt.Errorf("%w: %s", ErrContextVersionRefused, why)

				return a.failVersionTx(ctx, q, versionID, why)
			}
		}

		n, err := q.SetBrowserContextReady(ctx, ledgerdb.SetBrowserContextReadyParams{
			ReadyVersion: v.ID, Pinned: v.Identity, PinnedGoldenID: v.GoldenID, PinnedChrome: v.Chrome, ID: c.ID,
			Epoch: c.Epoch,
		})
		if err != nil {
			return fmt.Errorf("alloc: make version %s ready: %w", v.ID, err)
		}

		if n == 0 {
			return fmt.Errorf("%w: browser context %s moved while its version was made ready", ErrFenced, c.ID)
		}

		if _, err := q.SettleBrowserContextVersion(ctx, ledgerdb.SettleBrowserContextVersionParams{
			State: string(browser.VersionReady), SealedSize: sealedSize, SettledAt: now, ID: v.ID,
		}); err != nil {
			return fmt.Errorf("alloc: settle version %s: %w", v.ID, err)
		}

		// ITS SAVE IS TOLD WHERE IT IS MADE READY (#1028), once: a version leaves saving once.
		return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: c.ApplicationID, Type: appevent.ContextSaved,
			Data: appevent.Data{SessionID: v.SessionID, ContextID: c.ID, ExternalID: c.ExternalID,
				VersionID: v.ID}})
	})
	if err != nil {
		return err
	}

	return refused
}

// readyRefusalTx is why a saving version may not be made READY, empty when it may.
func readyRefusalTx(ctx context.Context, q state.WriteOps, v browser.Version, dataKeyID string, now time.Time,
) (string, error) {
	// PAST ITS BOUND A SAVE IS NOT KEPT: its session may be released without it, and a
	// save made READY after that would be one its writer was told it lost.
	if !now.Before(v.SaveBy) {
		return "it was not kept within its bound", nil
	}

	c, err := q.ReadBrowserContext(ctx, v.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "its context is gone", nil
	case err != nil:
		return "", fmt.Errorf("alloc: read browser context %s: %w", v.ContextID, err)
	case c.DeletedAt != "":
		return "its context was deleted while it was saved", nil
	}

	dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: browserContextsDomain,
		Owner: v.ContextID})

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "its context has no data key now", nil
	case err != nil:
		return "", fmt.Errorf("alloc: read browser context %s's data key: %w", v.ContextID, err)
	case dk.ID != v.DataKeyID || dk.ID != dataKeyID:
		return "its context's data key is not the one it was sealed under", nil
	}

	// NEVER BACK TO AN OLDER CHROME: Chrome cannot open a profile a newer build wrote, so
	// a pin moved to an older one would strand every version after it.
	return olderChrome(v.Chrome, c.PinnedChrome), nil
}

// olderChrome is why a version written by Chrome build v may not move a pin on build pinned,
// empty when it may: no pin yet, or a build no older. A BUILD THAT CANNOT BE ORDERED IS NO
// PROOF IT IS NEWER, and refuses as an older one does.
func olderChrome(v, pinned string) string {
	if pinned == "" {
		return ""
	}

	order, err := browser.CompareBuilds(v, pinned)

	switch {
	case err != nil:
		return "its Chrome build cannot be compared with its context's: " + err.Error()
	case order < 0:
		return "it was written by Chrome " + v + ", older than its context's " + pinned
	default:
		return ""
	}
}

// FailContextVersion settles a saving version failed, with billet's own words for why:
// nothing it saved is kept, and its context's READY version is unchanged. One already
// settled is left as it is.
func (a *Allocator) FailContextVersion(ctx context.Context, versionID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%w: a failed version says why", ErrBrowserContextRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return a.failVersionTx(ctx, state.WriteQueries(tx), versionID, reason)
	})
}

// failVersionTx settles a saving version failed and says on its session that it was
// released without its save, in one transaction, whoever found the failure.
func (a *Allocator) failVersionTx(ctx context.Context, q state.WriteOps, versionID, reason string) error {
	n, err := q.SettleBrowserContextVersion(ctx, ledgerdb.SettleBrowserContextVersionParams{
		State: string(browser.VersionFailed), Reason: boundDetail(reason), SettledAt: ts(a.now()), ID: versionID,
	})
	if err != nil {
		return fmt.Errorf("alloc: fail version %s: %w", versionID, err)
	}

	if n == 0 {
		return nil
	}

	v, err := q.ReadBrowserContextVersion(ctx, versionID)
	if err != nil {
		return fmt.Errorf("alloc: read version %s: %w", versionID, err)
	}

	return a.lostSaveTx(ctx, q, v.SessionID, reason)
}

// lostSaveTx says on a persisting session that it is released without its save, and ends
// its persisting: A LOSS IS DURABLE, so no later pass, and no successor controller with
// another bound or contexts kept again, begins a save the session was told it lost; and
// the context, whose writer it no longer is, may be written by another session at once.
// A session that ran is told it lost its save once, where its persisting ends.
func (a *Allocator) lostSaveTx(ctx context.Context, q state.WriteOps, sessionID, reason string) error {
	ended, err := q.EndBrowserSessionPersist(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("alloc: end session %s's persisting: %w", sessionID, err)
	}

	s, err := readSessionTx(ctx, q, sessionID)
	if err != nil {
		return err
	}

	if ended > 0 && !s.StartedAt.IsZero() {
		// A KEEP-ALIVE THAT BEGAN NO SAVE LOST NONE (#1032): it saves only a proved sign-in,
		// and telling its application of a lost save would say its context's sign-in failed.
		told, err := a.keepAliveSaveBegunTx(ctx, q, &s)
		if err != nil {
			return err
		}

		if told {
			if err := a.saveFailedTx(ctx, q, &s); err != nil {
				return err
			}
		}
	}

	if s.Detail != "" {
		return nil
	}

	s.Detail = browser.SaveLostDetail + reason

	return setSessionTx(ctx, q, s)
}

// keepAliveSaveBegunTx answers whether s's lost save is one to tell: any persisting
// session's, and a keep-alive's only once it began one.
func (a *Allocator) keepAliveSaveBegunTx(ctx context.Context, q state.WriteOps, s *browser.Session) (bool, error) {
	if s.KeepAliveRun == "" {
		return true, nil
	}

	_, err := q.ReadBrowserContextVersionOfSession(ctx, s.ID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read session %s's version: %w", s.ID, err)
	}

	return true, nil
}

// DeclineKeepAliveSave ends a keep-alive session's persisting without a save, because its
// probe proved no sign-in (#1032): its context keeps the version it had, nothing is told
// lost, and the session says why. A run that proved a sign-in is refused.
func (a *Allocator) DeclineKeepAliveSave(ctx context.Context, sessionID string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSessionTx(ctx, q, sessionID)

		switch {
		case err != nil:
			return err
		case s.KeepAliveRun == "":
			return fmt.Errorf("%w: session %s is no keep-alive's", ErrBrowserContextRefused, sessionID)
		case !s.Persist:
			return nil
		}

		run, err := q.ReadBrowserKeepAliveRun(ctx, s.KeepAliveRun)
		if err != nil {
			return fmt.Errorf("alloc: read keep-alive run %s: %w", s.KeepAliveRun, err)
		}

		if browser.SignIn(run.Answer) == browser.SignInSignedIn {
			return fmt.Errorf("%w: session %s's probe proved a sign-in, which is saved", ErrBrowserContextRefused,
				sessionID)
		}

		if _, err := q.EndBrowserSessionPersist(ctx, sessionID); err != nil {
			return fmt.Errorf("alloc: end session %s's persisting: %w", sessionID, err)
		}

		s, err = readSessionTx(ctx, q, sessionID)
		if err != nil || s.Detail != "" {
			return err
		}

		s.Detail = KeepAliveNoSaveDetail

		return setSessionTx(ctx, q, s)
	})
}

// KeepAliveNoSaveDetail is what a keep-alive session whose probe proved no sign-in says, and
// KeepAliveUnprovedDetail one whose probe proved nothing before its session ended.
const (
	KeepAliveNoSaveDetail   = "not saved: its keep-alive's probe proved no sign-in"
	KeepAliveUnprovedDetail = "not saved: its keep-alive's probe proved nothing before its session ended"
)

// keepAliveNoSaveDetailTx is what keep-alive session s, which began no save, says it saved:
// nothing because its probe found it signed out, nothing because its probe proved nothing
// (unknown, never answered, or a run that cannot be found), or nothing for why when its probe
// proved a sign-in and its session ended before the save began. None is told the
// application, whose READY version stands each way.
func (a *Allocator) keepAliveNoSaveDetailTx(ctx context.Context, q state.WriteOps, s *browser.Session,
	why string,
) (string, error) {
	run, err := q.ReadBrowserKeepAliveRun(ctx, s.KeepAliveRun)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return KeepAliveUnprovedDetail, nil
	case err != nil:
		return "", fmt.Errorf("alloc: read keep-alive run %s: %w", s.KeepAliveRun, err)
	case browser.SignIn(run.Answer) == browser.SignInSignedIn:
		return browser.SaveLostDetail + why, nil
	case browser.SignIn(run.Answer) == browser.SignInSignedOut:
		return KeepAliveNoSaveDetail, nil
	}

	return KeepAliveUnprovedDetail, nil
}

// saveFailedTx tells session s's application that s, which ran, was released without its
// save (#1028), in the transaction that ended its persisting: the session, its context and
// the version that failed, never why, which may quote what a node or a store said.
func (a *Allocator) saveFailedTx(ctx context.Context, q state.WriteOps, s *browser.Session) error {
	data := appevent.Data{SessionID: s.ID, ContextID: s.ContextID}

	v, err := q.ReadBrowserContextVersionOfSession(ctx, s.ID)

	switch {
	case err == nil && v.ContextID == s.ContextID:
		data.VersionID = v.ID
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read session %s's version: %w", s.ID, err)
	}

	c, err := q.ReadBrowserContext(ctx, s.ContextID)

	switch {
	case err == nil && c.ApplicationID == s.ApplicationID:
		data.ExternalID = c.ExternalID
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read session %s's context: %w", s.ID, err)
	}

	return a.appendEventTx(ctx, q, appevent.Event{ApplicationID: s.ApplicationID, Type: appevent.ContextSaveFailed,
		Data: data})
}

// ReleasedWithoutSave records on a persisting session that it is released without its
// save, and why, when nothing else says it already: a save never begun (its context
// deleted, contexts no longer kept, its bound passed before a data key could be had). A
// save begun meanwhile fails with it, so the loss is one answer.
func (a *Allocator) ReleasedWithoutSave(ctx context.Context, sessionID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%w: a session released without its save says why", ErrBrowserContextRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSessionTx(ctx, q, sessionID)
		if err != nil || !s.Persist {
			return err
		}

		// A SESSION THAT SAVED LOST NOTHING, whatever asks after.
		if saved, err := savedTx(ctx, q, &s); err != nil || saved {
			return err
		}

		if _, err := q.FailSavingVersionOfSession(ctx, ledgerdb.FailSavingVersionOfSessionParams{
			Reason: boundDetail(reason), SettledAt: ts(a.now()), SessionID: sessionID,
		}); err != nil {
			return fmt.Errorf("alloc: fail session %s's save: %w", sessionID, err)
		}

		return a.lostSaveTx(ctx, q, sessionID, reason)
	})
}

// savedTx says whether session s's save is kept: its version of its context READY, or
// superseded by a later one.
func savedTx(ctx context.Context, q state.WriteOps, s *browser.Session) (bool, error) {
	v, err := q.ReadBrowserContextVersionOfSession(ctx, s.ID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read session %s's version: %w", s.ID, err)
	}

	vs := browser.VersionState(v.State)

	return v.ContextID == s.ContextID && (vs == browser.VersionReady || vs == browser.VersionSuperseded), nil
}

// failSaveOfSessionTx settles a persisting session's save in flight failed, for why, in the
// transaction that recorded its compute's proof.
func (a *Allocator) failSaveOfSessionTx(ctx context.Context, q state.WriteOps, sessionID, why string) error {
	if _, err := q.FailSavingVersionOfSession(ctx, ledgerdb.FailSavingVersionOfSessionParams{
		Reason: why, SettledAt: ts(a.now()), SessionID: sessionID,
	}); err != nil {
		return fmt.Errorf("alloc: fail session %s's save: %w", sessionID, err)
	}

	return nil
}

// endPersistingTx settles a persisting session whose compute was proved gone: a save it
// kept in its own context stands, and anything else is lost, whether its save had begun or
// not, or its context was deleted under it. A LOSS ENDS ITS PERSISTING and, on a session
// that ran, says so, and why; one that never started had no profile to lose. The save in
// flight fails with the same reason the session gives.
func (a *Allocator) endPersistingTx(ctx context.Context, q state.WriteOps, s *browser.Session) error {
	// A CONTEXT DELETED UNDER IT keeps nothing it saved, as the controller says when it
	// finds the context gone: the same loss, and the same reason.
	why := saveLostWithCompute

	c, err := q.ReadBrowserContext(ctx, s.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		why = saveLostWithContext
	case err != nil:
		return fmt.Errorf("alloc: read session %s's context: %w", s.ID, err)
	case c.DeletedAt != "":
		why = saveLostWithContext
	}

	if err := a.failSaveOfSessionTx(ctx, q, s.ID, why); err != nil {
		return err
	}

	if saved, err := savedTx(ctx, q, s); err != nil || saved {
		return err
	}

	ended, err := q.EndBrowserSessionPersist(ctx, s.ID)
	if err != nil {
		return fmt.Errorf("alloc: end session %s's persisting: %w", s.ID, err)
	}

	// A KEEP-ALIVE THAT BEGAN NO SAVE LOST NONE (#1032), whichever way its compute ended.
	lost, err := a.keepAliveSaveBegunTx(ctx, q, s)
	if err != nil {
		return err
	}

	if ended > 0 && !s.StartedAt.IsZero() && lost {
		if err := a.saveFailedTx(ctx, q, s); err != nil {
			return err
		}
	}

	s.Persist = false

	switch {
	case s.Detail != "" || s.StartedAt.IsZero():
	case lost:
		s.Detail = browser.SaveLostDetail + why
	default:
		if s.Detail, err = a.keepAliveNoSaveDetailTx(ctx, q, s, why); err != nil {
			return err
		}
	}

	return nil
}

// saveLostWithCompute is why a save fails whose compute was proved gone before it was kept,
// and saveLostWithContext why one fails whose context was deleted under it.
const (
	saveLostWithCompute = "its session's compute ended before its save was kept"
	saveLostWithContext = "its context was deleted"
)

// ContextBlob is a version whose object nothing needs.
type ContextBlob struct{ VersionID, ObjectKey, Store string }

// ContextBlobsToRemove is at most limit versions kept in store whose objects nothing needs: superseded
// versions no open session started from, failed ones past FailedBlobGrace, and the
// settled versions of deleted contexts.
func (a *Allocator) ContextBlobsToRemove(ctx context.Context, store string, limit int) ([]ContextBlob, error) {
	var out []ContextBlob

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListBrowserContextBlobsToRemove(ctx,
			ledgerdb.ListBrowserContextBlobsToRemoveParams{
				Store: store, FailedBefore: ts(a.now().Add(-FailedBlobGrace)), MaxRows: int64(max(limit, 1)),
			})
		if err != nil {
			return fmt.Errorf("alloc: list the browser context objects to remove: %w", err)
		}

		for _, r := range rows {
			out = append(out, ContextBlob{VersionID: r.ID, ObjectKey: r.ObjectKey, Store: r.Store})
		}

		return nil
	})

	return out, err
}

// MarkContextBlobGone records a version's object proved gone by its store.
func (a *Allocator) MarkContextBlobGone(ctx context.Context, versionID string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).MarkBrowserContextBlobGone(ctx, ledgerdb.MarkBrowserContextBlobGoneParams{
			At: ts(a.now()), ID: versionID,
		}); err != nil {
			return fmt.Errorf("alloc: record version %s's object gone: %w", versionID, err)
		}

		return nil
	})
}

// ForgetGoneContexts removes the rows of versions whose objects are proved gone and that
// nothing reads, then of deleted contexts with no version left, at most limit contexts a
// call, and answers how many contexts it removed.
func (a *Allocator) ForgetGoneContexts(ctx context.Context, limit int) (int, error) {
	var removed int

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if _, err := q.RemoveGoneBrowserContextVersions(ctx); err != nil {
			return fmt.Errorf("alloc: forget the browser context versions whose objects are gone: %w", err)
		}

		ids, err := q.ListDeletedBrowserContexts(ctx, int64(max(limit, 1)))
		if err != nil {
			return fmt.Errorf("alloc: list the deleted browser contexts: %w", err)
		}

		for _, id := range ids {
			n, err := q.RemoveDeletedBrowserContext(ctx, id)
			if err != nil {
				return fmt.Errorf("alloc: forget browser context %s: %w", id, err)
			}

			removed += int(n)
		}

		return nil
	})

	return removed, err
}

func contextFrom(r *ledgerdb.BrowserContext) browser.Context {
	return browser.Context{
		ID: r.ID, ApplicationID: r.ApplicationID, ExternalID: r.ExternalID, Chosen: r.Chosen, Pinned: r.Pinned,
		PinnedGoldenID: r.PinnedGoldenID, PinnedChrome: r.PinnedChrome, EgressPool: r.EgressPool,
		Stealth: r.Stealth == 1, ReadyVersion: r.ReadyVersion, Epoch: r.Epoch, CreatedAt: parseStamp(r.CreatedAt),
		CreatedBy: r.CreatedBy, DeletedAt: endedStamp(r.DeletedAt), DeletedBy: r.DeletedBy,
	}
}

func versionFrom(r *ledgerdb.BrowserContextVersion) browser.Version {
	return browser.Version{
		ID: r.ID, ContextID: r.ContextID, SessionID: r.SessionID, State: browser.VersionState(r.State),
		GoldenID: r.GoldenID, Chrome: r.Chrome, Identity: r.Identity, ObjectKey: r.ObjectKey, Store: r.Store,
		DataKeyID: r.DataKeyID,
		PlainSize: r.PlainSize, PlainDigest: r.PlainDigest, SealedSize: r.SealedSize, Reason: r.Reason,
		SaveBy: parseStamp(r.SaveBy), CreatedAt: parseStamp(r.CreatedAt), SettledAt: parseStamp(r.SettledAt),
		BlobGoneAt: endedStamp(r.BlobGoneAt),
	}
}
