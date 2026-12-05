package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	// webhookApplicationsAPass and webhookApplicationsAtOnce bound a pass: so many
	// applications looked at, so many sent to at once, each one request in flight, so a
	// destination that hangs delays its own queue and nobody else's.
	webhookApplicationsAPass  = 64
	webhookApplicationsAtOnce = 8
	// webhookDeliveriesAPass bounds what one application is sent a pass.
	webhookDeliveriesAPass = 20
	// webhookRetryFirst is the wait after a failed try, doubled after each up to
	// webhookRetryMost; webhookMaxAttempts is how many tries a delivery gets before it is
	// given up on and reported: about three hours of a destination that never answers.
	webhookRetryFirst  = 30 * time.Second
	webhookRetryMost   = time.Hour
	webhookMaxAttempts = 8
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

// sealWebhook seals a webhook's values bound to version under dk: the address, the secret
// and, when it has one, the prior secret.
func sealWebhook(ctx context.Context, ring sealing.Ring, dk alloc.DataKey, applicationID string, version int64,
	address alerts.URL, secret, prior appevent.Secret,
) (url, current, priorSealed string, err error) {
	seal := func(field, text string) (string, error) {
		return ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, webhookPlace(dk, applicationID, version, field),
			sealing.NewValue([]byte(text)))
	}

	if url, err = seal(webhookFieldURL, string(address)); err != nil {
		return "", "", "", fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
	}

	if current, err = seal(webhookFieldSecret, secret.Text()); err != nil {
		return "", "", "", fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
	}

	if prior.Valid() {
		if priorSealed, err = seal(webhookFieldPriorSecret, prior.Text()); err != nil {
			return "", "", "", fmt.Errorf("seal application %s's webhook: %w", applicationID, err)
		}
	}

	return url, current, priorSealed, nil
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

		url, sealedSecret, _, err := sealWebhook(ctx, ring, dk, applicationID, prior+1, address, secret,
			appevent.Secret{})
		if err != nil {
			return appevent.Secret{}, err
		}

		_, err = a.PutApplicationWebhook(ctx, alloc.SealedWebhook{ApplicationID: applicationID, PriorVersion: prior,
			DataKeyID: dk.ID, SealedURL: url, SealedSecret: sealedSecret}, alloc.WebhookSet, by)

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

		if len(opened.Secrets) == 0 {
			return appevent.Secret{}, fmt.Errorf("%w: it has no secret", errWebhookUnopened)
		}

		dk, err := a.ExistingDataKey(ctx, string(sealing.DomainApplicationWebhooks), applicationID)
		if err != nil {
			return appevent.Secret{}, err
		}

		secret, err := appevent.NewSecret()
		if err != nil {
			return appevent.Secret{}, err
		}

		url, sealedSecret, sealedPrior, err := sealWebhook(ctx, ring, dk, applicationID, opened.Version+1,
			opened.URL, secret, opened.Secrets[0])
		if err != nil {
			return appevent.Secret{}, err
		}

		_, err = a.PutApplicationWebhook(ctx, alloc.SealedWebhook{ApplicationID: applicationID,
			PriorVersion: opened.Version, DataKeyID: dk.ID, SealedURL: url, SealedSecret: sealedSecret,
			SealedPriorSecret: sealedPrior, PriorUntil: a.Now().Add(WebhookRotationGrace)}, alloc.WebhookRotate, by)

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

// OpenedWebhook is an application's webhook opened: where it is sent, and the secrets a
// delivery is signed with, the current one first.
//
// IT HOLDS CREDENTIALS, so it redacts itself on every rendering, on value receivers, as
// its members do.
type OpenedWebhook struct {
	URL     alerts.URL
	Secrets []appevent.Secret
	Version int64
}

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

// LogValue is the slog-safe rendering.
func (OpenedWebhook) LogValue() slog.Value { return slog.StringValue(redactedWebhook) }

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

	dk, err := a.ExistingDataKey(ctx, string(sealing.DomainApplicationWebhooks), applicationID)
	if err != nil {
		return OpenedWebhook{}, err
	}

	if dk.ID != w.DataKeyID {
		return OpenedWebhook{}, fmt.Errorf("%w: its data key is not the one it names", errWebhookUnopened)
	}

	open := func(field, sealed string) (string, error) {
		v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped,
			webhookPlace(dk, applicationID, w.Version, field), sealed)
		if err != nil {
			return "", err
		}

		return string(v.Reveal()), nil
	}

	raw, err := open(webhookFieldURL, w.SealedURL)
	if err != nil {
		return OpenedWebhook{}, fmt.Errorf("%w: its address: %w", errWebhookUnopened, err)
	}

	// THE ADDRESS IS HELD TO ITS RULES AGAIN, never sent because it was sealed.
	address, err := alerts.ParseURL(raw)
	if err != nil {
		return OpenedWebhook{}, fmt.Errorf("%w: its address: %w", errWebhookUnopened, err)
	}

	out := OpenedWebhook{URL: address, Version: w.Version}

	for _, s := range []struct {
		field, sealed string
		until         time.Time
	}{{webhookFieldSecret, w.SealedSecret, time.Time{}}, {webhookFieldPriorSecret, w.SealedPriorSecret, w.PriorUntil}} {
		if s.sealed == "" || (!s.until.IsZero() && !now.Before(s.until)) {
			continue
		}

		text, err := open(s.field, s.sealed)
		if err != nil {
			return OpenedWebhook{}, fmt.Errorf("%w: its %s: %w", errWebhookUnopened, s.field, err)
		}

		secret, err := appevent.ParseSecret(text)
		if err != nil {
			return OpenedWebhook{}, fmt.Errorf("%w: its %s: %w", errWebhookUnopened, s.field, err)
		}

		out.Secrets = append(out.Secrets, secret)
	}

	return out, nil
}

// webhookDeliverer sends applications' events to their webhooks: the controller's alone,
// since a delivery is a ledger write the claim's fence holds.
type webhookDeliverer struct {
	a    *alloc.Allocator
	ring func(context.Context) sealing.Ring
	log  *slog.Logger
	// now is the clock a delivery is due by and signed at; elapsed measures a try.
	now   func() time.Time
	every time.Duration
	// send delivers one body to an address, the alerts' sender unless a test says otherwise.
	send func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error
}

// newWebhookDeliverer is the controller's deliverer over its ledger and sealing keys.
func newWebhookDeliverer(cfg *config.Config, a *alloc.Allocator, deployment string) *webhookDeliverer {
	return &webhookDeliverer{a: a, ring: func(ctx context.Context) sealing.Ring {
		return SealingRing(ctx, cfg, deployment, a)
	}, log: slog.Default(), now: a.Now, every: webhookEvery, send: sendWebhook}
}

// sendWebhook is one delivery through the alerts' sender.
func sendWebhook(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
	return alerts.NewSender(name, address).SendWith(ctx, body, header)
}

// Run delivers what is owed until ctx ends.
func (d *webhookDeliverer) Run(ctx context.Context) {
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

// pass sends what is due now to every application owed it, a few at once.
func (d *webhookDeliverer) pass(ctx context.Context) {
	owed, err := d.a.ApplicationsOwedDeliveries(ctx, d.now(), webhookApplicationsAPass)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("could not read which applications are owed a webhook delivery; trying again", "error", err)
		}

		return
	}

	slots := make(chan struct{}, webhookApplicationsAtOnce)

	var wg sync.WaitGroup

	for _, id := range owed {
		select {
		case <-ctx.Done():
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()

				d.deliverTo(ctx, id)
			})

			continue
		}

		break
	}

	wg.Wait()
}

// deliverTo sends one application what is due to it now, in its stream's order. A try
// that fails is tried again later and ends this application's pass: a destination that
// does not answer is not asked again at once for each event it is owed.
func (d *webhookDeliverer) deliverTo(ctx context.Context, applicationID string) {
	due, err := d.a.DueWebhookDeliveries(ctx, applicationID, d.now(), webhookDeliveriesAPass)
	if err != nil || len(due) == 0 {
		if err != nil && ctx.Err() == nil {
			d.log.Warn("could not read what an application's webhook is owed; trying again",
				"application", applicationID, "error", err)
		}

		return
	}

	hook, err := OpenApplicationWebhook(ctx, d.a, d.ring(ctx), applicationID, d.now())

	switch {
	case errors.Is(err, alloc.ErrApplicationWebhookNotFound):
		// NO WEBHOOK, NOTHING OWED: one removed between the event and now is given up on
		// whole, once.
		if _, err := d.a.FailWebhookDeliveriesOf(ctx, applicationID, "its webhook was removed"); err != nil &&
			ctx.Err() == nil {
			d.log.Warn("could not give up on a removed webhook's deliveries; trying again",
				"application", applicationID, "error", err)
		}

		return
	case err != nil:
		// A WEBHOOK THAT CANNOT BE OPENED NOW is a failed try of each delivery due, so one
		// that never opens is given up on after its attempts and reported, never owed for
		// ever, and one that opens again (a key file put back) is delivered.
		if ctx.Err() != nil {
			return
		}

		d.log.Warn("an application's webhook could not be opened; its deliveries wait", "application",
			applicationID, "error", err)

		for i := range due {
			d.failed(ctx, &due[i], "its webhook could not be opened", false)
		}

		return
	}

	for i := range due {
		if ctx.Err() != nil {
			return
		}

		if !d.deliver(ctx, hook, &due[i]) {
			return
		}
	}
}

// deliver sends one delivery and records what became of it, and says whether the next of
// its application's may be sent this pass.
func (d *webhookDeliverer) deliver(ctx context.Context, hook OpenedWebhook, w *alloc.WebhookDelivery) bool {
	if w.Payload == "" {
		// AN EVENT THE LOG NO LONGER HOLDS has nothing to send, and is settled rather than
		// owed for ever.
		d.settle(ctx, w, false, "its event is no longer kept")

		return true
	}

	at := d.now()

	signature, err := appevent.Sign(hook.Secrets, w.EventID, at, []byte(w.Payload))
	if err != nil {
		d.failed(ctx, w, "its webhook has no secret to sign with", true)

		return true
	}

	header := http.Header{}
	header.Set(appevent.HeaderID, w.EventID)
	header.Set(appevent.HeaderTimestamp, appevent.Timestamp(at))
	header.Set(appevent.HeaderSignature, signature)

	err = d.send(ctx, "application "+w.ApplicationID, hook.URL, []byte(w.Payload), header)

	switch {
	case err == nil:
		d.settle(ctx, w, true, "")

		return true
	case ctx.Err() != nil:
		return false
	case errors.Is(err, alerts.ErrPermanent):
		d.failed(ctx, w, webhookFailureText(err), true)

		return true
	default:
		d.failed(ctx, w, webhookFailureText(err), false)

		return false
	}
}

// failed records a failed try of w: given up on when permanent or its attempts are
// spent, and tried again after its wait otherwise.
func (d *webhookDeliverer) failed(ctx context.Context, w *alloc.WebhookDelivery, why string, permanent bool) {
	if permanent || w.Attempts+1 >= webhookMaxAttempts {
		d.log.Warn("gave up on an application's webhook delivery; it is reported, and never sent again",
			"application", w.ApplicationID, "event", w.EventID, "attempts", w.Attempts+1, "why", why)
		d.settle(ctx, w, false, why)

		return
	}

	if err := d.a.RetryWebhookDelivery(ctx, w.EventID, d.now().Add(webhookRetryAfter(w.Attempts)), why); err != nil &&
		ctx.Err() == nil {
		d.log.Warn("could not record a failed webhook delivery; it is tried again", "application", w.ApplicationID,
			"event", w.EventID, "error", err)
	}
}

// settle ends w, delivered or given up on.
func (d *webhookDeliverer) settle(ctx context.Context, w *alloc.WebhookDelivery, delivered bool, why string) {
	if err := d.a.SettleWebhookDelivery(ctx, w.EventID, delivered, why); err != nil && ctx.Err() == nil {
		// DELIVERED AND NOT RECORDED: the next pass sends it again, and the receiver
		// deduplicates it by its webhook-id.
		d.log.Warn("could not record a webhook delivery's end; it may be sent again", "application",
			w.ApplicationID, "event", w.EventID, "error", err)
	}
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
