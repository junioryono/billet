package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alerts"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
)

// AN APPLICATION'S WEBHOOK (#1028): where its events are sent, which its operator sets,
// sealed in the ledger under the application's own data key (the domain
// application-webhooks), and the controller's loop that sends each event once it
// committed, signed as the Standard Webhooks specification describes, through the
// alerts' sender: its own client, bounded, refusing a redirect, quoting nothing of the
// address or the answer.

// The bounds of a webhook's delivery.
const (
	// webhookEvery is how often the loop looks for what is owed.
	webhookEvery = 5 * time.Second
	// webhookApplicationsAPass bounds the applications a look reads, the one owed longest
	// first; webhookApplicationsAtOnce how many are sent to at once, each by one request at
	// a time. A look starts an application not already being sent to and waits for none,
	// so one whose destination is slow holds its own turn and one of the places, never the
	// next look.
	webhookApplicationsAPass  = 64
	webhookApplicationsAtOnce = 16
	// webhookDeliveriesATurn and webhookTurn bound one application's turn: so many
	// deliveries, and no new send once its turn has lasted so long.
	webhookDeliveriesATurn = 20
	webhookTurn            = 30 * time.Second
	// webhookRetryFirst is the wait after a failed try, doubled after each up to
	// webhookRetryMost; webhookMaxAttempts is how many tries a delivery gets before it is
	// given up on and reported: about three hours of a destination that never answers
	// (TestTheRetryScheduleIsAboutThreeHours).
	webhookRetryFirst  = 30 * time.Second
	webhookRetryMost   = time.Hour
	webhookMaxAttempts = 10
	// webhookUnreadWait is how long what a webhook billet could not tell opens waits,
	// counting no try.
	webhookUnreadWait = time.Minute
	// webhookFailureBytes bounds what a failed delivery records.
	webhookFailureBytes = 300
	// WebhookRotationGrace is how long a rotated-out secret still signs beside the new
	// one, so a receiver can move to the new secret without missing a delivery.
	WebhookRotationGrace = 24 * time.Hour
	// webhookSealAttempts bounds how often a webhook is sealed again after it, or its data
	// key, moved meanwhile.
	webhookSealAttempts = 3
)

// The webhook's sealed fields.
const (
	webhookFieldURL         = "url"
	webhookFieldSecret      = "secret"
	webhookFieldPriorSecret = "prior_secret"
)

// webhookPlace is where one of a webhook's sealed values belongs: its application's
// data key, bound to the application, the field and the webhook's version, so a value
// never opens for another application, as another field, or from another version.
func webhookPlace(dk alloc.DataKey, applicationID string, version int64, field string) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainApplicationWebhooks, Owner: applicationID, DataKeyID: dk.ID,
		Fields: []sealing.Field{{Name: "application", Value: applicationID}, {Name: "field", Value: field},
			{Name: "version", Value: strconv.FormatInt(version, 10)}}}
}

// webhookDataKey is a standing application's webhook data key, made and wrapped under the
// current key when it has none: wrapped before the ledger's transaction, and recorded only
// while the application stands, so a removed application never has one again.
func webhookDataKey(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, applicationID string,
) (alloc.DataKey, error) {
	domain := string(sealing.DomainApplicationWebhooks)

	for range prepareAttempts {
		dk, err := a.ExistingDataKey(ctx, domain, applicationID)
		if err == nil || !errors.Is(err, alloc.ErrNoDataKey) {
			return dk, err
		}

		keyID, err := a.CurrentSealingKey(ctx)
		if err != nil {
			return alloc.DataKey{}, err
		}

		id, err := sealing.NewID()
		if err != nil {
			return alloc.DataKey{}, err
		}

		prepared := alloc.DataKey{ID: id, Domain: domain, Owner: applicationID, KeyID: keyID}

		if prepared.Wrapped, err = ring.WrapNewDataKey(ctx, dataKeyPlace(prepared)); err != nil {
			return alloc.DataKey{}, fmt.Errorf("make application %s's webhook data key: %w", applicationID, err)
		}

		dk, err = a.RecordApplicationWebhookDataKey(ctx, applicationID, prepared)
		if !errors.Is(err, alloc.ErrSealingKeyMoved) {
			return dk, err
		}
	}

	return alloc.DataKey{}, fmt.Errorf("application %s's webhook data key: the current key changed under %d "+
		"attempts: %w", applicationID, prepareAttempts, alloc.ErrSealingKeyMoved)
}

// sealedWebhook is a webhook's values as sealWebhook sealed them.
type sealedWebhook struct {
	url, secret, prior string
}

// sealWebhook seals a webhook's values bound to version under dk: the address, the secret
// and, when it has one, the prior secret.
func sealWebhook(ctx context.Context, ring sealing.Ring, dk alloc.DataKey, applicationID string, version int64,
	address alerts.URL, secret, prior appevent.Secret,
) (sealedWebhook, error) {
	seal := func(field, text string) (string, error) {
		return ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, webhookPlace(dk, applicationID, version, field),
			sealing.NewValue([]byte(text)))
	}

	var (
		out sealedWebhook
		err error
	)

	if out.url, err = seal(webhookFieldURL, string(address)); err != nil {
		return sealedWebhook{}, fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
	}

	if out.secret, err = seal(webhookFieldSecret, secret.Text()); err != nil {
		return sealedWebhook{}, fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
	}

	if prior.Valid() {
		if out.prior, err = seal(webhookFieldPriorSecret, prior.Text()); err != nil {
			return sealedWebhook{}, fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
		}
	}

	return out, nil
}

// SetApplicationWebhook sets a standing application's webhook to address with a new
// signing secret, which it answers: the one time the secret leaves billet in the clear.
// The address and the secret are sealed before the ledger's transaction begins, under the
// application's data key, and recorded only if neither the webhook nor the key moved
// meanwhile; one that did is sealed again, a few times.
func SetApplicationWebhook(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, applicationID string,
	address alerts.URL, by string,
) (appevent.Secret, error) {
	if _, err := alerts.ParseURL(string(address)); err != nil {
		return appevent.Secret{}, fmt.Errorf("%w: %w", alloc.ErrWebhookRefused, err)
	}

	var last error

	for range webhookSealAttempts {
		var prior int64

		current, err := a.ReadApplicationWebhook(ctx, applicationID)

		switch {
		case err == nil:
			prior = current.Version
		case !errors.Is(err, alloc.ErrApplicationWebhookNotFound):
			return appevent.Secret{}, err
		}

		dk, err := webhookDataKey(ctx, a, ring, applicationID)
		if err != nil {
			return appevent.Secret{}, err
		}

		secret, err := appevent.NewSecret()
		if err != nil {
			return appevent.Secret{}, err
		}

		sealed, err := sealWebhook(ctx, ring, dk, applicationID, prior+1, address, secret, appevent.Secret{})
		if err != nil {
			return appevent.Secret{}, err
		}

		_, err = a.PutApplicationWebhook(ctx, alloc.SealedWebhook{ApplicationID: applicationID, PriorVersion: prior,
			DataKeyID: dk.ID, SealedURL: sealed.url, SealedSecret: sealed.secret}, alloc.WebhookSet, by)

		switch {
		case err == nil:
			return secret, nil
		case !errors.Is(err, alloc.ErrWebhookMoved):
			return appevent.Secret{}, err
		}

		last = err
	}

	return appevent.Secret{}, fmt.Errorf("application %s's webhook moved %d times while it was sealed: %w",
		applicationID, webhookSealAttempts, last)
}

// RotateApplicationWebhookSecret replaces a webhook's signing secret with a new one, which
// it answers, keeping its address: the old secret still signs beside the new one for
// WebhookRotationGrace, so a receiver moves to the new one without missing a delivery.
func RotateApplicationWebhookSecret(ctx context.Context, a *alloc.Allocator, ring sealing.Ring,
	applicationID, by string,
) (appevent.Secret, error) {
	var last error

	for range webhookSealAttempts {
		opened, err := OpenApplicationWebhook(ctx, a, ring, applicationID, a.Now())
		if err != nil {
			return appevent.Secret{}, err
		}

		secret, err := rotateFrom(ctx, a, ring, applicationID, &opened, by)

		switch {
		case err == nil:
			return secret, nil
		case !errors.Is(err, alloc.ErrWebhookMoved):
			return appevent.Secret{}, err
		}

		last = err
	}

	return appevent.Secret{}, fmt.Errorf("application %s's webhook moved %d times while it was sealed: %w",
		applicationID, webhookSealAttempts, last)
}

// rotateFrom records a new secret for the webhook as opened was opened, its current secret
// kept as the prior: alloc.ErrWebhookMoved when the webhook is no longer what was opened.
//
// SEALED UNDER THE DATA KEY IT WAS OPENED UNDER, never one read again: a removal and a fresh
// set between the two would start the version at 1 again under a new key, and a key read
// afterwards would pass both of the write's fences and put back the address the removal took
// away. Under the key it opened, a webhook made since is a key moved.
func rotateFrom(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, applicationID string,
	opened *OpenedWebhook, by string,
) (appevent.Secret, error) {
	secrets := opened.Secrets()
	if len(secrets) == 0 {
		return appevent.Secret{}, fmt.Errorf("%w: it has no secret", errWebhookUnopened)
	}

	dk := opened.inner().dataKey

	secret, err := appevent.NewSecret()
	if err != nil {
		return appevent.Secret{}, err
	}

	sealed, err := sealWebhook(ctx, ring, dk, applicationID, opened.Version()+1,
		opened.URL(), secret, secrets[0])
	if err != nil {
		return appevent.Secret{}, err
	}

	if _, err := a.PutApplicationWebhook(ctx, alloc.SealedWebhook{ApplicationID: applicationID,
		PriorVersion: opened.Version(), DataKeyID: dk.ID, SealedURL: sealed.url, SealedSecret: sealed.secret,
		SealedPriorSecret: sealed.prior, PriorUntil: a.Now().Add(WebhookRotationGrace)}, alloc.WebhookRotate,
		by); err != nil {
		return appevent.Secret{}, err
	}

	return secret, nil
}

// OpenedWebhook is an application's webhook opened: where it is sent, and the secrets a
// delivery is signed with, the current one first.
//
// IT HOLDS CREDENTIALS, so it redacts itself on every rendering, on value receivers, and
// ITS FIELDS ARE TWO PRIVATE POINTERS DEEP, as sealing.Value's bytes are: a verb that does
// not fit a struct (%p, %t) turns its methods off and prints its fields as they are,
// following one pointer and never a second.
type OpenedWebhook struct{ p **openedWebhook }

type openedWebhook struct {
	url     alerts.URL
	secrets []appevent.Secret
	version int64
	// dataKey is the data key the webhook was opened under, which what is sealed again for
	// it is sealed under and its sends are held to.
	dataKey alloc.DataKey
}

// newOpenedWebhook holds what a webhook opened to.
func newOpenedWebhook(url alerts.URL, secrets []appevent.Secret, version int64, dk alloc.DataKey) OpenedWebhook {
	p := &openedWebhook{url: url, secrets: secrets, version: version, dataKey: dk}

	return OpenedWebhook{p: &p}
}

func (w OpenedWebhook) inner() *openedWebhook {
	if w.p == nil || *w.p == nil {
		return &openedWebhook{}
	}

	return *w.p
}

// URL is where the webhook is sent.
func (w OpenedWebhook) URL() alerts.URL { return w.inner().url }

// Secrets are the secrets a delivery is signed with, the current one first.
func (w OpenedWebhook) Secrets() []appevent.Secret { return slices.Clone(w.inner().secrets) }

// Version is the webhook's version as it was opened.
func (w OpenedWebhook) Version() int64 { return w.inner().version }

// DataKeyID is the id of the data key the webhook was opened under.
func (w OpenedWebhook) DataKeyID() string { return w.inner().dataKey.ID }

const redactedWebhook = "[redacted application webhook]"

// String covers %v and %s.
func (OpenedWebhook) String() string { return redactedWebhook }

// GoString covers %#v, which does not consult String.
func (OpenedWebhook) GoString() string { return redactedWebhook }

// Format covers every other verb.
func (OpenedWebhook) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedWebhook)
}

// MarshalJSON renders the redaction.
func (OpenedWebhook) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedWebhook + `"`), nil }

// MarshalText renders the redaction, for encoders that prefer it.
func (OpenedWebhook) MarshalText() ([]byte, error) { return []byte(redactedWebhook), nil }

// LogValue is the slog-safe rendering.
func (OpenedWebhook) LogValue() slog.Value { return slog.StringValue(redactedWebhook) }

// sealedValueRefused says whether a sealed value's open failed on a proof that this value
// never opens: it does not authenticate for its place, or is not one billet sealed. A
// fault of the host's keys (a key file absent or not this deployment's, a key-management
// key disabled) is the host's, not the webhook's, and like a service that did not answer
// counts no try: every application's backlog waits for the key rather than being given up
// on, and the retention bounds what waits.
func sealedValueRefused(err error) bool {
	for _, proved := range []error{sealing.ErrWrongKey, sealing.ErrMalformed, sealing.ErrBadPlace} {
		if errors.Is(err, proved) {
			return true
		}
	}

	return false
}

// errWebhookUnopened is a webhook whose sealed values did not open as billet sealed them:
// its data key is not the one they name, or they are not what billet wrote.
var errWebhookUnopened = errors.New("app: the application's webhook could not be opened")

// OpenApplicationWebhook opens an application's webhook at now: its address, held to
// alerts.ParseURL again, and its secrets, the prior one only while its grace runs.
// alloc.ErrApplicationWebhookNotFound is an application with none.
func OpenApplicationWebhook(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, applicationID string,
	now time.Time,
) (OpenedWebhook, error) {
	w, err := a.ReadApplicationWebhook(ctx, applicationID)
	if err != nil {
		return OpenedWebhook{}, err
	}

	return openWebhookRow(ctx, a, ring, &w, now)
}

// openWebhookRow opens the webhook row w, as it was read: what failed to open is that
// row, by its version and data key, whatever stands by the time it is answered.
func openWebhookRow(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, w *alloc.ApplicationWebhook,
	now time.Time,
) (OpenedWebhook, error) {
	applicationID := w.ApplicationID

	dk, err := a.ExistingDataKey(ctx, string(sealing.DomainApplicationWebhooks), applicationID)

	switch {
	case errors.Is(err, alloc.ErrNoDataKey):
		// A WEBHOOK WHOSE DATA KEY IS GONE never opens: read, and absent.
		return OpenedWebhook{}, fmt.Errorf("%w: its data key is gone", errWebhookUnopened)
	case err != nil:
		return OpenedWebhook{}, err
	}

	if dk.ID != w.DataKeyID {
		return OpenedWebhook{}, fmt.Errorf("%w: its data key is not the one it names", errWebhookUnopened)
	}

	open := func(field, sealed string) (string, error) {
		v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped,
			webhookPlace(dk, applicationID, w.Version, field), sealed)

		switch {
		case err == nil:
			return string(v.Reveal()), nil
		case sealedValueRefused(err):
			return "", fmt.Errorf("%w: its %s: %w", errWebhookUnopened, field, err)
		default:
			// COULD NOT TELL (a key-management service not answering) is no webhook that
			// does not open.
			return "", fmt.Errorf("app: open application %s's webhook's %s: %w", applicationID, field, err)
		}
	}

	raw, err := open(webhookFieldURL, w.SealedURL)
	if err != nil {
		return OpenedWebhook{}, err
	}

	// THE ADDRESS IS HELD TO ITS RULES AGAIN, never sent because it was sealed.
	address, err := alerts.ParseURL(raw)
	if err != nil {
		return OpenedWebhook{}, fmt.Errorf("%w: its address: %w", errWebhookUnopened, err)
	}

	var secrets []appevent.Secret

	for _, s := range []struct {
		field, sealed string
		until         time.Time
	}{{webhookFieldSecret, w.SealedSecret, time.Time{}}, {webhookFieldPriorSecret, w.SealedPriorSecret, w.PriorUntil}} {
		if s.sealed == "" || (!s.until.IsZero() && !now.Before(s.until)) {
			continue
		}

		text, err := open(s.field, s.sealed)
		if err != nil {
			return OpenedWebhook{}, err
		}

		secret, err := appevent.ParseSecret(text)
		if err != nil {
			return OpenedWebhook{}, fmt.Errorf("%w: its %s: %w", errWebhookUnopened, s.field, err)
		}

		secrets = append(secrets, secret)
	}

	return newOpenedWebhook(address, secrets, w.Version, dk), nil
}

// webhookDeliverer sends applications' events to their webhooks: the controller's alone,
// since a delivery is a ledger write the claim's fence holds.
type webhookDeliverer struct {
	a    *alloc.Allocator
	ring func(context.Context) sealing.Ring
	log  *slog.Logger
	// now is the clock a delivery is due by and signed at.
	now   func() time.Time
	every time.Duration
	// turn bounds one application's turn, measured on the monotonic clock.
	turn time.Duration
	// send delivers one body to an address, the alerts' sender unless a test says otherwise.
	send func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error

	// mu guards running, the applications whose turn is under way: a look starts no second
	// turn of one, and none past webhookApplicationsAtOnce. turns joins them all.
	mu      sync.Mutex
	running map[string]bool
	turns   sync.WaitGroup
}

// newWebhookDeliverer is the controller's deliverer over its ledger and sealing keys.
func newWebhookDeliverer(cfg *config.Config, a *alloc.Allocator, deployment string) *webhookDeliverer {
	return &webhookDeliverer{a: a, ring: func(ctx context.Context) sealing.Ring {
		return SealingRing(ctx, cfg, deployment, a)
	}, log: slog.Default(), now: a.Now, every: webhookEvery, turn: webhookTurn, send: sendWebhook,
		running: map[string]bool{}}
}

// sendWebhook is one delivery through the alerts' sender.
func sendWebhook(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
	return alerts.NewSender(name, address).SendWith(ctx, body, header)
}

// Run delivers what is owed until ctx ends, and returns once every turn it started has.
func (d *webhookDeliverer) Run(ctx context.Context) {
	defer d.turns.Wait()

	tick := time.NewTicker(d.every)
	defer tick.Stop()

	for {
		d.pass(ctx)

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pass starts a turn for each application owed a delivery now, the one owed longest first,
// that has no turn under way, while a place is free, and waits for none of them: an
// application whose destination is slow holds its own turn and one place, never the next
// look or anyone else's turn.
func (d *webhookDeliverer) pass(ctx context.Context) {
	owed, err := d.a.ApplicationsOwedDeliveries(ctx, d.now(), webhookApplicationsAPass)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("could not read which applications are owed a webhook delivery; trying again", "error", err)
		}

		return
	}

	for _, id := range owed {
		if ctx.Err() != nil {
			return
		}

		d.mu.Lock()
		if d.running[id] || len(d.running) >= webhookApplicationsAtOnce {
			d.mu.Unlock()

			continue
		}

		d.running[id] = true
		d.mu.Unlock()

		d.turns.Go(func() {
			defer func() {
				d.mu.Lock()
				delete(d.running, id)
				d.mu.Unlock()
			}()

			d.deliverTo(ctx, id)
		})
	}
}

// deliverTo is one application's turn: what is due to it now, in its stream's order, a
// page at a time until nothing is due or its turn's bound. A try that fails is counted
// against everything its webhook is owed and ends the turn, so a destination that does
// not answer is asked at most once a look, never once for each event it is owed.
func (d *webhookDeliverer) deliverTo(ctx context.Context, applicationID string) {
	began := time.Now()

	var (
		hook   OpenedWebhook
		opened bool
	)

	for ctx.Err() == nil && time.Since(began) < d.turn {
		due, err := d.a.DueWebhookDeliveries(ctx, applicationID, d.now(), webhookDeliveriesATurn)
		if err != nil || len(due) == 0 {
			if err != nil && ctx.Err() == nil {
				d.log.Warn("could not read what an application's webhook is owed; trying again",
					"application", applicationID, "error", err)
			}

			return
		}

		if !opened {
			if hook, opened = d.open(ctx, applicationID, due); !opened {
				return
			}
		}

		for i := range due {
			if ctx.Err() != nil || time.Since(began) >= d.turn {
				return
			}

			if !d.deliver(ctx, &hook, &due[i]) {
				return
			}
		}

		if len(due) < webhookDeliveriesATurn {
			return
		}
	}
}

// open opens applicationID's webhook for a turn, and says whether the turn goes on;
// due is what the turn read it is owed.
func (d *webhookDeliverer) open(ctx context.Context, applicationID string, due []alloc.WebhookDelivery,
) (OpenedWebhook, bool) {
	w, err := d.a.ReadApplicationWebhook(ctx, applicationID)

	switch {
	case ctx.Err() != nil:
		return OpenedWebhook{}, false
	case errors.Is(err, alloc.ErrApplicationWebhookNotFound):
		// NO WEBHOOK: a removal settles what its webhook was owed in its own transaction, so
		// only what this turn read is given up on, never a delivery owed to a webhook set
		// since, and no try is counted, since none was made.
		for i := range due {
			if err := d.a.GiveUpWebhookDelivery(ctx, due[i].EventID, "its webhook was removed"); err != nil {
				if ctx.Err() == nil {
					d.log.Warn("could not give up on a webhook delivery; it is read again", "application",
						applicationID, "event", due[i].EventID, "error", err)
				}

				break
			}
		}

		return OpenedWebhook{}, false
	case err != nil:
		d.log.Warn("could not read an application's webhook; its deliveries wait", "application",
			applicationID, "error", err)

		return OpenedWebhook{}, false
	}

	hook, err := openWebhookRow(ctx, d.a, d.ring(ctx), &w, d.now())

	switch {
	case err == nil:
		return hook, true
	case ctx.Err() != nil:
		return OpenedWebhook{}, false
	case !errors.Is(err, errWebhookUnopened):
		// COULD NOT TELL (a key service, the host's keys) counts against nothing, and waits
		// a little behind those that can be sent, so applications whose webhooks cannot be
		// told open never hold the head of every look, nor ask the key service at each one.
		d.log.Warn("could not open an application's webhook; its deliveries wait", "application",
			applicationID, "error", err)

		if err := d.a.PostponeWebhookDeliveries(ctx, alloc.WebhookTry{ApplicationID: applicationID, Version: w.Version,
			DataKeyID: w.DataKeyID}, d.now().Add(webhookUnreadWait)); err != nil &&
			ctx.Err() == nil {
			d.log.Warn("could not postpone an application's webhook deliveries", "application", applicationID,
				"error", err)
		}

		return OpenedWebhook{}, false
	}

	// A WEBHOOK WHOSE VALUES DO NOT OPEN counts as a failed try of what it is owed, so one
	// that never opens is given up on after its tries and reported, never owed for ever,
	// and one that opens again (a key file put back) is delivered. It is the row that was
	// read and failed, by its version and data key, that is charged: a webhook set since
	// is owed nothing of it.
	d.log.Warn("an application's webhook could not be opened; its deliveries wait", "application",
		applicationID, "error", err)

	d.retry(ctx, alloc.WebhookTry{ApplicationID: applicationID, Version: w.Version, DataKeyID: w.DataKeyID},
		&due[0], "its webhook could not be opened")

	return OpenedWebhook{}, false
}

// deliver sends one delivery and records what became of it, and says whether the next of
// its application's may be sent this turn.
func (d *webhookDeliverer) deliver(ctx context.Context, hook *OpenedWebhook, w *alloc.WebhookDelivery) bool {
	if w.Payload == "" {
		// AN EVENT THE LOG NO LONGER HOLDS has nothing to send, and is given up on rather
		// than owed for ever, counting no try.
		if err := d.a.GiveUpWebhookDelivery(ctx, w.EventID, "its event is no longer kept"); err != nil {
			if ctx.Err() == nil {
				d.log.Warn("could not give up on a webhook delivery; it is read again", "application",
					w.ApplicationID, "event", w.EventID, "error", err)
			}

			return false
		}

		return true
	}

	// STILL OWED TO THE WEBHOOK THIS TURN OPENED, asked before each send: a webhook removed
	// or replaced while the turn ran is sent nothing more of it, and what it is owed is read
	// again, with whatever webhook stands, at the next look. Could not tell ends the turn.
	owed, err := d.a.WebhookDeliveryStillOwed(ctx, w.EventID, hook.Version(), hook.DataKeyID())
	if err != nil || !owed {
		if err != nil && ctx.Err() == nil {
			d.log.Warn("could not read whether a webhook delivery is still owed; trying again", "application",
				w.ApplicationID, "event", w.EventID, "error", err)
		}

		return false
	}

	try := alloc.WebhookTry{ApplicationID: w.ApplicationID, Version: hook.Version(), DataKeyID: hook.DataKeyID()}
	at := d.now()

	signature, err := appevent.Sign(hook.Secrets(), w.EventID, at, []byte(w.Payload))
	if err != nil {
		return d.settle(ctx, try, w, false, "its webhook has no secret to sign with")
	}

	header := http.Header{}
	header.Set(appevent.HeaderID, w.EventID)
	header.Set(appevent.HeaderTimestamp, appevent.Timestamp(at))
	header.Set(appevent.HeaderSignature, signature)

	// ONE SEND MAY STILL REACH A WEBHOOK REMOVED OR REPLACED WHILE IT IS UNDER WAY, which no
	// ledger write can hold back; its answer is recorded only while that webhook stands.
	err = d.send(ctx, "application "+w.ApplicationID, hook.URL(), []byte(w.Payload), header)

	switch {
	case err == nil:
		return d.settle(ctx, try, w, true, "")
	case ctx.Err() != nil:
		return false
	case errors.Is(err, alerts.ErrPermanent):
		return d.settle(ctx, try, w, false, webhookFailureText(err))
	default:
		d.retry(ctx, try, w, webhookFailureText(err))

		return false
	}
}

// retry records a failed try of webhook made with w: counted against everything it is owed
// now, tried again after w's wait, and given up on where its tries are spent.
func (d *webhookDeliverer) retry(ctx context.Context, webhook alloc.WebhookTry, w *alloc.WebhookDelivery, why string) {
	now := d.now()

	gaveUp, err := d.a.RetryWebhookDeliveries(ctx, webhook, now, now.Add(webhookRetryAfter(w.Attempts)), why,
		webhookMaxAttempts)

	switch {
	case err != nil && ctx.Err() == nil:
		d.log.Warn("could not record a failed webhook delivery; it is tried again", "application",
			webhook.ApplicationID, "event", w.EventID, "error", err)
	case gaveUp > 0:
		d.log.Warn("gave up on an application's webhook deliveries; they are reported, and never sent again",
			"application", webhook.ApplicationID, "deliveries", gaveUp, "why", why)
	}
}

// settle ends w by its try's answer, delivered or given up on, while webhook stands, and
// says whether its answer was recorded: a turn whose answers are not recorded ends, never
// sending the same deliveries again while it lasts. An answer the fence refused, the
// webhook having moved, is recorded as nothing to record.
func (d *webhookDeliverer) settle(ctx context.Context, webhook alloc.WebhookTry, w *alloc.WebhookDelivery,
	delivered bool, why string,
) bool {
	ended, err := d.a.SettleWebhookDelivery(ctx, webhook, w.EventID, delivered, why)

	switch {
	case err != nil:
		if ctx.Err() == nil {
			// DELIVERED AND NOT RECORDED: a later look sends it again, and the receiver
			// deduplicates it by its webhook-id.
			d.log.Warn("could not record a webhook delivery's end; it may be sent again", "application",
				w.ApplicationID, "event", w.EventID, "error", err)
		}

		return false
	case ended && !delivered:
		d.log.Warn("gave up on an application's webhook delivery; it is reported, and never sent again",
			"application", w.ApplicationID, "event", w.EventID, "why", why)
	}

	return true
}

// webhookRetryAfter is the wait after a delivery's attempts-th failed try: the first
// doubled for each before it, at most webhookRetryMost.
func webhookRetryAfter(attempts int64) time.Duration {
	wait := webhookRetryFirst

	for range attempts {
		if wait >= webhookRetryMost {
			break
		}

		wait *= 2
	}

	return min(wait, webhookRetryMost)
}

// webhookFailureText is what a failed delivery records. The sender's errors are built
// from fixed words and quote nothing of the address or the answer, so this bounds rather
// than scrubs.
func webhookFailureText(err error) string {
	text := err.Error()
	if len(text) > webhookFailureBytes {
		return text[:webhookFailureBytes]
	}

	return text
}
