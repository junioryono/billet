package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// AN APPLICATION'S EVENTS (#1028): what happened to its browser sessions and contexts,
// written in the transaction that made the change it tells, so it is told exactly when
// that change committed and never otherwise. Its delivery to the application's webhook
// is a row beside it, carried out afterwards by the controller's loop (internal/app),
// which reaches the network this package never does: a destination that hangs or
// refuses holds no transaction and no session.

// applicationWebhooksDomain is sealing's domain for an application's webhook, spelled as
// the ledger keeps it (sealing.DomainApplicationWebhooks, which a ledger writer does not
// import).
const applicationWebhooksDomain = "application-webhooks"

// The webhooks' refusals.
var (
	// ErrApplicationWebhookNotFound is an application with no webhook set.
	ErrApplicationWebhookNotFound = errors.New("alloc: the application has no webhook")
	// ErrWebhookMoved is a webhook's values prepared from a version, or sealed under a data
	// key, that is no longer the one the ledger holds: they are prepared again.
	ErrWebhookMoved = errors.New("alloc: the application's webhook moved while it was sealed")
	// ErrWebhookRefused is a webhook write a field of which billet does not keep.
	ErrWebhookRefused = errors.New("alloc: the webhook write is refused")
)

// WebhookDeliveryState is where one event's delivery to its webhook is.
type WebhookDeliveryState string

// The delivery's states, closed in Go for the reason migration 35 gives.
const (
	// DeliveryPending is a delivery still owed: never tried, or tried and to be tried
	// again at its next_at.
	DeliveryPending WebhookDeliveryState = "pending"
	// DeliveryDelivered is a delivery its webhook answered with a 2xx.
	DeliveryDelivered WebhookDeliveryState = "delivered"
	// DeliveryFailed is a delivery given up on: its attempts spent, a refusal no try can
	// change, or its webhook removed or unusable.
	DeliveryFailed WebhookDeliveryState = "failed"
)

// appendEventTx tells event e to its application, in the transaction q of the change it
// tells: it takes the application's next place in its stream, an id and the time, writes
// the event rendered once, and owes the application's webhook a delivery of it when the
// application has one. An application removed, or never registered, is told nothing.
//
// The CALLER RAISES AN EVENT ONCE A CHANGE: only where its write changed the row it tells
// of, so a retried or repeated act tells nothing twice.
func (a *Allocator) appendEventTx(ctx context.Context, q state.WriteOps, e appevent.Event) error {
	_, err := a.appendEventIDTx(ctx, q, e)

	return err
}

// appendEventIDTx is appendEventTx answering the event's id, empty when nothing was told.
func (a *Allocator) appendEventIDTx(ctx context.Context, q state.WriteOps, e appevent.Event) (string, error) {
	if !edgeSessionID.MatchString(e.ApplicationID) {
		return "", nil
	}

	seq, err := q.NextApplicationEventSeq(ctx, e.ApplicationID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("alloc: number application %s's event: %w", e.ApplicationID, err)
	}

	id, err := newLeaseID()
	if err != nil {
		return "", err
	}

	at := a.now()
	e.ID, e.Seq, e.At = id, seq, at

	payload, err := appevent.Render(&e)
	if err != nil {
		return "", fmt.Errorf("alloc: render application %s's %s event: %w", e.ApplicationID, e.Type, err)
	}

	if err := q.InsertApplicationEvent(ctx, ledgerdb.InsertApplicationEventParams{
		ID: id, ApplicationID: e.ApplicationID, Seq: seq, EventType: string(e.Type), At: ts(at),
		Payload: string(payload),
	}); err != nil {
		return "", fmt.Errorf("alloc: record application %s's %s event: %w", e.ApplicationID, e.Type, err)
	}

	hooks, err := q.CountApplicationWebhooks(ctx, e.ApplicationID)
	if err != nil {
		return "", fmt.Errorf("alloc: read application %s's webhook: %w", e.ApplicationID, err)
	}

	if hooks == 0 {
		return id, nil
	}

	if err := q.InsertApplicationWebhookDelivery(ctx, ledgerdb.InsertApplicationWebhookDeliveryParams{
		EventID: id, ApplicationID: e.ApplicationID, EventType: string(e.Type), NextAt: ts(at), CreatedAt: ts(at),
	}); err != nil {
		return "", fmt.Errorf("alloc: owe application %s's webhook its %s event: %w", e.ApplicationID, e.Type, err)
	}

	return id, nil
}

// LoggedEvent is one event as its application's log keeps it: its place, its id, its
// type, when, and the one rendering a webhook is sent and the pull stream answers.
type LoggedEvent struct {
	Seq     int64
	ID      string
	Type    appevent.Type
	At      time.Time
	Payload string
}

// ApplicationEventsAfter is at most limit of one application's events after place after
// in its stream, in order: the pull stream's page.
func (a *Allocator) ApplicationEventsAfter(ctx context.Context, applicationID string, after int64, limit int,
) ([]LoggedEvent, error) {
	if !edgeSessionID.MatchString(applicationID) {
		return nil, ErrApplicationNotFound
	}

	if limit <= 0 || after < 0 {
		return nil, errors.New("alloc: a page of events reads at least one, after a place in its stream")
	}

	var out []LoggedEvent

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListApplicationEventsAfter(ctx, ledgerdb.ListApplicationEventsAfterParams{
			ApplicationID: applicationID, After: after, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's events: %w", applicationID, err)
		}

		out = make([]LoggedEvent, 0, len(rows))
		for _, r := range rows {
			out = append(out, LoggedEvent{Seq: r.Seq, ID: r.ID, Type: appevent.Type(r.EventType), At: parseStamp(r.At),
				Payload: r.Payload})
		}

		return nil
	})

	return out, err
}

// ForgetApplicationEventsBefore deletes the events older than before whose delivery is
// not still owed, and answers how many.
func (a *Allocator) ForgetApplicationEventsBefore(ctx context.Context, before time.Time) (int64, error) {
	var forgot int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// WHAT IS STILL OWED PAST ITS EVENT'S RETENTION IS GIVEN UP ON FIRST: a webhook that
		// never opens, its keys absent from this host, holds no event for ever.
		if _, err := q.GiveUpApplicationWebhookDeliveriesBefore(ctx,
			ledgerdb.GiveUpApplicationWebhookDeliveriesBeforeParams{LastError: deliveryOutlivedItsEvent,
				SettledAt: ts(a.now()), Before: ts(before)}); err != nil {
			return fmt.Errorf("alloc: give up on the webhook deliveries owed since before %s: %w", ts(before), err)
		}

		n, err := q.DeleteApplicationEventsBefore(ctx, ts(before))
		if err != nil {
			return fmt.Errorf("alloc: forget the application events before %s: %w", ts(before), err)
		}

		forgot = n

		return nil
	})

	return forgot, err
}

// deliveryOutlivedItsEvent is why a delivery still owed when its event's retention ended
// was given up on.
const deliveryOutlivedItsEvent = "it was not delivered while its event was kept"

// ForgetWebhookDeliveriesBefore deletes the deliveries settled before before, and answers
// how many. One still owed is kept.
func (a *Allocator) ForgetWebhookDeliveriesBefore(ctx context.Context, before time.Time) (int64, error) {
	var forgot int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).DeleteSettledApplicationWebhookDeliveriesBefore(ctx, ts(before))
		if err != nil {
			return fmt.Errorf("alloc: forget the webhook deliveries settled before %s: %w", ts(before), err)
		}

		forgot = n

		return nil
	})

	return forgot, err
}

// ApplicationWebhook is an application's webhook as the ledger holds it: its values
// sealed, never in the clear.
type ApplicationWebhook struct {
	ApplicationID string
	// Version is moved by every change of its values, which each is sealed bound to.
	Version   int64
	DataKeyID string
	// SealedURL, SealedSecret and SealedPriorSecret are sealed under DataKeyID; the prior
	// secret, empty for none, still signs beside the new one until PriorUntil.
	SealedURL, SealedSecret, SealedPriorSecret string
	PriorUntil                                 time.Time
	CreatedAt                                  time.Time
	CreatedBy                                  string
	ChangedAt                                  time.Time
	ChangedBy                                  string
}

// ReadApplicationWebhook reads an application's webhook: ErrApplicationWebhookNotFound for
// one with none.
func (a *Allocator) ReadApplicationWebhook(ctx context.Context, applicationID string) (ApplicationWebhook, error) {
	if !edgeSessionID.MatchString(applicationID) {
		return ApplicationWebhook{}, ErrApplicationWebhookNotFound
	}

	var out ApplicationWebhook

	err := a.db.View(ctx, func(tx querier) error {
		r, err := state.ReadQueries(tx).ReadApplicationWebhook(ctx, applicationID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationWebhookNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s's webhook: %w", applicationID, err)
		}

		out = ApplicationWebhook{ApplicationID: r.ApplicationID, Version: r.Version, DataKeyID: r.DataKeyID,
			SealedURL: r.SealedUrl, SealedSecret: r.SealedSecret, SealedPriorSecret: r.SealedPriorSecret,
			PriorUntil: parseStamp(r.PriorUntil), CreatedAt: parseStamp(r.CreatedAt), CreatedBy: r.CreatedBy,
			ChangedAt: parseStamp(r.ChangedAt), ChangedBy: r.ChangedBy}

		return nil
	})

	return out, err
}

// RecordApplicationWebhookDataKey records an application's webhook's data key, wrapped
// outside the ledger, only while the application stands and the key it is wrapped under
// is current, and answers the application's webhook data key: p, or the one already
// recorded.
//
// THE WEBHOOK'S OWN TWIN OF RecordDataKey, as RecordBrowserContextDataKey is a context's:
// a removal that shreds the data key and a mint that races it are each decided in one
// transaction that reads the application, so a removed application never gets a data
// key again.
func (a *Allocator) RecordApplicationWebhookDataKey(ctx context.Context, applicationID string, p DataKey,
) (DataKey, error) {
	switch {
	case checkHexID(p.ID) != nil:
		return DataKey{}, fmt.Errorf("%w: a data key's id: %w", ErrSealingKeyRefused, checkHexID(p.ID))
	case !edgeSessionID.MatchString(applicationID):
		return DataKey{}, ErrApplicationNotFound
	case p.Domain != applicationWebhooksDomain || p.Owner != applicationID || p.Wrapped == "":
		return DataKey{}, fmt.Errorf("%w: a webhook's data key is its application's, in the webhooks' domain",
			ErrSealingKeyRefused)
	}

	var out DataKey

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := applicationStandsTx(ctx, q, applicationID); err != nil {
			return err
		}

		dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: p.Domain, Owner: p.Owner})
		if err == nil {
			out = DataKey{ID: dk.ID, Domain: p.Domain, Owner: p.Owner, KeyID: dk.KeyID, Wrapped: dk.Wrapped}

			return nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read application %s's webhook data key: %w", applicationID, err)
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
			return fmt.Errorf("alloc: record application %s's webhook data key: %w", applicationID, err)
		}

		out = p

		return nil
	})

	return out, err
}

// applicationStandsTx refuses an application not registered or removed, read in the
// transaction that writes for it.
func applicationStandsTx(ctx context.Context, q state.ReadOps, applicationID string) error {
	r, err := q.ReadApplication(ctx, applicationID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrApplicationNotFound
	case err != nil:
		return fmt.Errorf("alloc: read application %s: %w", applicationID, err)
	case r.RemovedAt != "":
		return fmt.Errorf("%w: %s", ErrApplicationRemoved, applicationID)
	}

	return nil
}

// WebhookChange is what a write of a webhook's values is: an operator setting it, or
// rotating its secret.
type WebhookChange string

const (
	// WebhookSet sets the webhook's address and a new secret, whatever it had.
	WebhookSet WebhookChange = "set"
	// WebhookRotate keeps its address and replaces its secret, the old one signing beside
	// it until the prior secret's bound.
	WebhookRotate WebhookChange = "rotate"
)

// SealedWebhook is a webhook's values sealed outside the ledger, ready to be recorded.
type SealedWebhook struct {
	ApplicationID string
	// PriorVersion is the version the values were prepared from, zero for an application
	// that had no webhook; they were sealed bound to PriorVersion+1.
	PriorVersion int64
	// DataKeyID is the data key they were sealed under.
	DataKeyID                                  string
	SealedURL, SealedSecret, SealedPriorSecret string
	// PriorUntil bounds the prior secret, zero with none.
	PriorUntil time.Time
}

// PutApplicationWebhook records a webhook's values sealed outside the ledger, as change,
// and answers the version written. In one transaction it reads the application as
// standing, its data key as the one the values were sealed under, and the webhook at the
// version they were prepared from: anything else that moved meanwhile is ErrWebhookMoved,
// and the caller seals again. The change is an application event, which names no value.
func (a *Allocator) PutApplicationWebhook(ctx context.Context, w SealedWebhook, change WebhookChange, by string,
) (int64, error) {
	switch {
	case !edgeSessionID.MatchString(w.ApplicationID):
		return 0, ErrApplicationNotFound
	case checkHexID(w.DataKeyID) != nil, w.SealedURL == "", w.SealedSecret == "", w.PriorVersion < 0,
		(w.SealedPriorSecret == "") != w.PriorUntil.IsZero():
		return 0, fmt.Errorf("%w: a webhook names its data key and its sealed address and secret, and a prior "+
			"secret only with its bound", ErrWebhookRefused)
	case change != WebhookSet && change != WebhookRotate:
		return 0, fmt.Errorf("%w: a webhook is set or its secret rotated", ErrWebhookRefused)
	case change == WebhookRotate && w.PriorVersion == 0:
		return 0, ErrApplicationWebhookNotFound
	case checkActor(by) != nil:
		return 0, checkActor(by)
	}

	version := w.PriorVersion + 1

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := applicationStandsTx(ctx, q, w.ApplicationID); err != nil {
			return err
		}

		dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: applicationWebhooksDomain,
			Owner: w.ApplicationID})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: application %s has no webhook data key now", ErrWebhookMoved, w.ApplicationID)
		case err != nil:
			return fmt.Errorf("alloc: read application %s's webhook data key: %w", w.ApplicationID, err)
		case dk.ID != w.DataKeyID:
			return fmt.Errorf("%w: application %s's webhook data key is not the one its values were sealed under",
				ErrWebhookMoved, w.ApplicationID)
		}

		at := ts(a.now())
		prior := stampOrEmpty(w.PriorUntil)

		if w.PriorVersion == 0 {
			if hooks, err := q.CountApplicationWebhooks(ctx, w.ApplicationID); err != nil {
				return fmt.Errorf("alloc: read application %s's webhook: %w", w.ApplicationID, err)
			} else if hooks > 0 {
				return fmt.Errorf("%w: application %s has a webhook now", ErrWebhookMoved, w.ApplicationID)
			}

			if err := q.InsertApplicationWebhook(ctx, ledgerdb.InsertApplicationWebhookParams{
				ApplicationID: w.ApplicationID, Version: version, DataKeyID: w.DataKeyID, SealedUrl: w.SealedURL,
				SealedSecret: w.SealedSecret, SealedPriorSecret: w.SealedPriorSecret, PriorUntil: prior,
				CreatedAt: at, CreatedBy: by, ChangedAt: at, ChangedBy: by,
			}); err != nil {
				return fmt.Errorf("alloc: record application %s's webhook: %w", w.ApplicationID, err)
			}
		} else {
			n, err := q.UpdateApplicationWebhook(ctx, ledgerdb.UpdateApplicationWebhookParams{
				Version: version, SealedUrl: w.SealedURL, SealedSecret: w.SealedSecret,
				SealedPriorSecret: w.SealedPriorSecret, PriorUntil: prior, ChangedAt: at, ChangedBy: by,
				ApplicationID: w.ApplicationID, PriorVersion: w.PriorVersion, DataKeyID: w.DataKeyID,
			})
			if err != nil {
				return fmt.Errorf("alloc: record application %s's webhook: %w", w.ApplicationID, err)
			}

			if n == 0 {
				return fmt.Errorf("%w: application %s's webhook is no longer at version %d", ErrWebhookMoved,
					w.ApplicationID, w.PriorVersion)
			}
		}

		kind := application.EventWebhookSet
		if change == WebhookRotate {
			kind = application.EventWebhookSecretRotated
		} else if _, err := q.RestartApplicationWebhookDeliveries(ctx,
			ledgerdb.RestartApplicationWebhookDeliveriesParams{Now: at, ApplicationID: w.ApplicationID}); err != nil {
			// A NEW DESTINATION IS OWED WHAT THE OLD ONE WAS, afresh: neither the old one's
			// wait nor its spent tries.
			return fmt.Errorf("alloc: start application %s's webhook deliveries afresh: %w", w.ApplicationID, err)
		}

		return a.recordApplicationEventTx(ctx, q, w.ApplicationID, kind, "", by,
			"version "+strconv.FormatInt(version, 10))
	})
	if err != nil {
		return 0, err
	}

	return version, nil
}

// RemoveApplicationWebhook removes an application's webhook, shreds its data key and
// gives up on every delivery still owed to it, in one transaction, and answers whether
// there was one to remove.
func (a *Allocator) RemoveApplicationWebhook(ctx context.Context, applicationID, by string) (bool, error) {
	switch {
	case !edgeSessionID.MatchString(applicationID):
		return false, ErrApplicationNotFound
	case checkActor(by) != nil:
		return false, checkActor(by)
	}

	var removed bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		var err error
		if removed, err = a.removeWebhookTx(ctx, q, applicationID, by, "its webhook was removed"); err != nil {
			return err
		}

		if !removed {
			return nil
		}

		return a.recordApplicationEventTx(ctx, q, applicationID, application.EventWebhookRemoved, "", by,
			"its data key destroyed")
	})

	return removed, err
}

// removeWebhookTx deletes an application's webhook, shreds its data key, recording the
// shred, and fails every delivery still owed to it with why, inside a write: what a
// webhook's removal and its application's do. It answers whether there was a webhook.
func (a *Allocator) removeWebhookTx(ctx context.Context, q state.WriteOps, applicationID, by, why string,
) (bool, error) {
	n, err := q.DeleteApplicationWebhook(ctx, applicationID)
	if err != nil {
		return false, fmt.Errorf("alloc: remove application %s's webhook: %w", applicationID, err)
	}

	shredded, err := q.ShredSealingDataKey(ctx, ledgerdb.ShredSealingDataKeyParams{
		Domain: applicationWebhooksDomain, Owner: applicationID,
	})
	if err != nil {
		return false, fmt.Errorf("alloc: shred application %s's webhook data key: %w", applicationID, err)
	}

	if shredded > 0 {
		if err := a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventShred,
			Domain: applicationWebhooksDomain, Owner: applicationID, Actor: by,
			Detail: "the webhook is removed and its data key destroyed"}); err != nil {
			return false, err
		}
	}

	if _, err := q.FailApplicationWebhookDeliveriesOf(ctx, ledgerdb.FailApplicationWebhookDeliveriesOfParams{
		LastError: why, SettledAt: ts(a.now()), ApplicationID: applicationID,
	}); err != nil {
		return false, fmt.Errorf("alloc: give up on application %s's webhook deliveries: %w", applicationID, err)
	}

	return n > 0, nil
}

// QueueWebhookTest tells an application's webhook a webhook.test event, which says
// nothing happened, and answers its id: ErrApplicationWebhookNotFound for an application
// with no webhook, which a test would reach nobody.
func (a *Allocator) QueueWebhookTest(ctx context.Context, applicationID, by string) (string, error) {
	switch {
	case !edgeSessionID.MatchString(applicationID):
		return "", ErrApplicationNotFound
	case checkActor(by) != nil:
		return "", checkActor(by)
	}

	var id string

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := applicationStandsTx(ctx, q, applicationID); err != nil {
			return err
		}

		hooks, err := q.CountApplicationWebhooks(ctx, applicationID)
		if err != nil {
			return fmt.Errorf("alloc: read application %s's webhook: %w", applicationID, err)
		}

		if hooks == 0 {
			return ErrApplicationWebhookNotFound
		}

		if id, err = a.appendEventIDTx(ctx, q, appevent.Event{ApplicationID: applicationID,
			Type: appevent.WebhookTest}); err != nil {
			return err
		}

		// AN OPERATOR'S TEST ASKS ITS DESTINATION NOW, alone: one that fails is its own try,
		// never the backlog's, and one delivered wakes the backlog (SettleWebhookDelivery).
		if _, err := q.WakeApplicationWebhookDelivery(ctx, ledgerdb.WakeApplicationWebhookDeliveryParams{
			Now: ts(a.now()), EventID: id}); err != nil {
			return fmt.Errorf("alloc: wake application %s's webhook test: %w", applicationID, err)
		}

		return a.recordApplicationEventTx(ctx, q, applicationID, application.EventWebhookTested, "", by, "")
	})

	return id, err
}

// WebhookDelivery is one event's delivery to its webhook.
type WebhookDelivery struct {
	EventID       string
	ApplicationID string
	// Seq is its event's place in its application's stream, and Payload its body; an
	// event the log no longer holds has neither.
	Seq       int64
	Payload   string
	State     WebhookDeliveryState
	Attempts  int64
	NextAt    time.Time
	LastError string
	CreatedAt time.Time
	SettledAt time.Time
	// EventType is its event's type, where it is read.
	EventType appevent.Type
}

// ApplicationsOwedDeliveries is at most limit applications owed a delivery at now.
func (a *Allocator) ApplicationsOwedDeliveries(ctx context.Context, now time.Time, limit int) ([]string, error) {
	var out []string

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		out, err = state.ReadQueries(tx).ListApplicationsWithDueDeliveries(ctx,
			ledgerdb.ListApplicationsWithDueDeliveriesParams{Now: ts(now), MaxRows: int64(max(limit, 1))})
		if err != nil {
			return fmt.Errorf("alloc: list the applications owed a webhook delivery: %w", err)
		}

		return nil
	})

	return out, err
}

// DueWebhookDeliveries is at most limit of one application's deliveries due at now, in
// its stream's order.
func (a *Allocator) DueWebhookDeliveries(ctx context.Context, applicationID string, now time.Time, limit int,
) ([]WebhookDelivery, error) {
	var out []WebhookDelivery

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListDueApplicationWebhookDeliveries(ctx,
			ledgerdb.ListDueApplicationWebhookDeliveriesParams{
				ApplicationID: applicationID, Now: ts(now), MaxRows: int64(max(limit, 1)),
			})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's due webhook deliveries: %w", applicationID, err)
		}

		out = make([]WebhookDelivery, 0, len(rows))
		for _, r := range rows {
			out = append(out, WebhookDelivery{EventID: r.EventID, ApplicationID: applicationID, Seq: r.Seq,
				Payload: r.Payload, State: DeliveryPending, Attempts: r.Attempts})
		}

		return nil
	})

	return out, err
}

// WebhookDeliveryStillOwed says whether a delivery is still owed to its application's
// webhook at version, under the data key dataKeyID: what the loop asks before each send, so
// a webhook removed or replaced while a batch was sent is sent nothing more of it.
func (a *Allocator) WebhookDeliveryStillOwed(ctx context.Context, eventID string, version int64, dataKeyID string,
) (bool, error) {
	var owed bool

	err := a.db.View(ctx, func(tx querier) error {
		n, err := state.ReadQueries(tx).WebhookDeliveryStillOwed(ctx, ledgerdb.WebhookDeliveryStillOwedParams{
			EventID: eventID, Version: version, DataKeyID: dataKeyID,
		})
		if err != nil {
			return fmt.Errorf("alloc: read webhook delivery %s: %w", eventID, err)
		}

		owed = n > 0

		return nil
	})

	return owed, err
}

// WebhookTry names the webhook a try was sent to: its application, version and data key.
// A try's answer is recorded only while that webhook stands, so an answer of one removed
// or replaced since changes nothing the webhook that stands is owed.
type WebhookTry struct {
	ApplicationID string
	Version       int64
	DataKeyID     string
}

// RetryWebhookDeliveries records a try of webhook's destination that may succeed if made
// again (why), counted against every delivery it is owed at now, each moved to next, and
// gives up on those whose tries reach maxAttempts; it answers how many were given up on.
// Its destination failed, not one event, so it is asked again once, its backlog ages
// together and is given up on together, and no application owed less waits behind it.
func (a *Allocator) RetryWebhookDeliveries(ctx context.Context, webhook WebhookTry, now, next time.Time, why string,
	maxAttempts int64,
) (int64, error) {
	var gaveUp int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		tried, err := q.RetryApplicationWebhookDeliveries(ctx, ledgerdb.RetryApplicationWebhookDeliveriesParams{
			NextAt: ts(next), LastError: why, ApplicationID: webhook.ApplicationID, Now: ts(now),
			Version: webhook.Version, DataKeyID: webhook.DataKeyID,
		})
		if err != nil {
			return fmt.Errorf("alloc: record a failed try of application %s's webhook: %w", webhook.ApplicationID, err)
		}

		if tried == 0 {
			return nil
		}

		gaveUp, err = q.GiveUpSpentApplicationWebhookDeliveries(ctx,
			ledgerdb.GiveUpSpentApplicationWebhookDeliveriesParams{SettledAt: ts(a.now()),
				ApplicationID: webhook.ApplicationID, MaxAttempts: maxAttempts})
		if err != nil {
			return fmt.Errorf("alloc: give up on application %s's spent webhook deliveries: %w",
				webhook.ApplicationID, err)
		}

		return nil
	})

	return gaveUp, err
}

// SettleWebhookDelivery ends a delivery by its try's answer, delivered or given up on
// with why, once, and only while webhook stands: it answers whether it ended it.
func (a *Allocator) SettleWebhookDelivery(ctx context.Context, webhook WebhookTry, eventID string, delivered bool,
	why string,
) (bool, error) {
	settled := DeliveryFailed
	if delivered {
		settled = DeliveryDelivered
	}

	var ended bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		n, err := q.SettleApplicationWebhookDelivery(ctx,
			ledgerdb.SettleApplicationWebhookDeliveryParams{State: string(settled), LastError: why,
				SettledAt: now, EventID: eventID, Version: webhook.Version, DataKeyID: webhook.DataKeyID})
		if err != nil {
			return fmt.Errorf("alloc: settle webhook delivery %s: %w", eventID, err)
		}

		ended = n > 0

		// ITS DESTINATION ANSWERED, so what waited out an earlier failure is sent at the next
		// look rather than at the end of its wait.
		if ended && delivered {
			if _, err := q.WakeApplicationWebhookDeliveries(ctx, ledgerdb.WakeApplicationWebhookDeliveriesParams{
				Now: now, ApplicationID: webhook.ApplicationID}); err != nil {
				return fmt.Errorf("alloc: wake application %s's webhook deliveries: %w", webhook.ApplicationID, err)
			}
		}

		return nil
	})

	return ended, err
}

// PostponeWebhookDeliveries moves what webhook is owed and due before next to next,
// counting no try, while it stands: a webhook billet could not tell opens waits behind
// those that can be sent, rather than holding the head of every look.
func (a *Allocator) PostponeWebhookDeliveries(ctx context.Context, webhook WebhookTry, next time.Time) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).PostponeApplicationWebhookDeliveries(ctx,
			ledgerdb.PostponeApplicationWebhookDeliveriesParams{NextAt: ts(next),
				ApplicationID: webhook.ApplicationID, Version: webhook.Version,
				DataKeyID: webhook.DataKeyID}); err != nil {
			return fmt.Errorf("alloc: postpone application %s's webhook deliveries: %w", webhook.ApplicationID, err)
		}

		return nil
	})
}

// GiveUpWebhookDelivery gives up on a delivery with nothing to try, its webhook or its
// event gone, with why, once, counting no try.
func (a *Allocator) GiveUpWebhookDelivery(ctx context.Context, eventID, why string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).GiveUpApplicationWebhookDelivery(ctx,
			ledgerdb.GiveUpApplicationWebhookDeliveryParams{LastError: why, SettledAt: ts(a.now()),
				EventID: eventID}); err != nil {
			return fmt.Errorf("alloc: give up on webhook delivery %s: %w", eventID, err)
		}

		return nil
	})
}

// WebhookDeliveryOf reads one event's delivery: ErrApplicationWebhookNotFound for an event
// owed none.
func (a *Allocator) WebhookDeliveryOf(ctx context.Context, eventID string) (WebhookDelivery, error) {
	var out WebhookDelivery

	err := a.db.View(ctx, func(tx querier) error {
		r, err := state.ReadQueries(tx).ReadApplicationWebhookDelivery(ctx, eventID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationWebhookNotFound
		case err != nil:
			return fmt.Errorf("alloc: read webhook delivery %s: %w", eventID, err)
		}

		out = WebhookDelivery{EventID: r.EventID, ApplicationID: r.ApplicationID, State: WebhookDeliveryState(r.State),
			Attempts: r.Attempts, NextAt: parseStamp(r.NextAt), LastError: r.LastError,
			CreatedAt: parseStamp(r.CreatedAt), SettledAt: endedStamp(r.SettledAt), EventType: appevent.Type(r.EventType)}

		return nil
	})

	return out, err
}

// WebhookDeliveryCounts is how many deliveries are in each state: one application's, or
// every application's for an empty id.
func (a *Allocator) WebhookDeliveryCounts(ctx context.Context, applicationID string,
) (map[WebhookDeliveryState]int64, error) {
	out := map[WebhookDeliveryState]int64{}

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		if applicationID == "" {
			rows, err := q.CountApplicationWebhookDeliveries(ctx)
			if err != nil {
				return fmt.Errorf("alloc: count the webhook deliveries: %w", err)
			}

			for _, r := range rows {
				out[WebhookDeliveryState(r.State)] = r.Deliveries
			}

			return nil
		}

		rows, err := q.CountApplicationWebhookDeliveriesOf(ctx, applicationID)
		if err != nil {
			return fmt.Errorf("alloc: count application %s's webhook deliveries: %w", applicationID, err)
		}

		for _, r := range rows {
			out[WebhookDeliveryState(r.State)] = r.Deliveries
		}

		return nil
	})

	return out, err
}

// FailedWebhookDeliveries is at most limit of one application's deliveries given up on,
// the most recent first.
func (a *Allocator) FailedWebhookDeliveries(ctx context.Context, applicationID string, limit int,
) ([]WebhookDelivery, error) {
	var out []WebhookDelivery

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListFailedApplicationWebhookDeliveries(ctx,
			ledgerdb.ListFailedApplicationWebhookDeliveriesParams{ApplicationID: applicationID,
				MaxRows: int64(max(limit, 1))})
		if err != nil {
			return fmt.Errorf("alloc: list application %s's failed webhook deliveries: %w", applicationID, err)
		}

		out = make([]WebhookDelivery, 0, len(rows))
		for _, r := range rows {
			out = append(out, WebhookDelivery{EventID: r.EventID, ApplicationID: applicationID, State: DeliveryFailed,
				EventType: appevent.Type(r.EventType), Attempts: r.Attempts, LastError: r.LastError,
				SettledAt: endedStamp(r.SettledAt)})
		}

		return nil
	})

	return out, err
}
