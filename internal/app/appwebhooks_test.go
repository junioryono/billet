package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alerts"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// webhookRig is a ledger with a sealing key, one application and a deliverer over them on
// a clock the test moves.
type webhookRig struct {
	db   *state.DB
	a    *alloc.Allocator
	cfg  *config.Config
	app  alloc.Application
	mu   sync.Mutex
	now  time.Time
	ring sealing.Ring
}

func newWebhookRig(t *testing.T) *webhookRig {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	r := &webhookRig{db: db, now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	r.a, err = alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier},
		alloc.WithClock(r.clock))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	r.cfg = &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}

	if _, _, _, err := MintSealingKey(t.Context(), r.a, r.cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	r.ring = SealingRing(t.Context(), r.cfg, kmsDeployment, r.a)

	r.app, err = r.a.CreateApplication(t.Context(), alloc.NewApplication{Name: "backend",
		Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		By:       "operator test"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return r
}

func (r *webhookRig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.now
}

func (r *webhookRig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.now = r.now.Add(d)
}

func (r *webhookRig) deliverer() *webhookDeliverer {
	return &webhookDeliverer{a: r.a, ring: func(context.Context) sealing.Ring { return r.ring },
		log: slog.New(slog.DiscardHandler), now: r.clock, every: time.Hour, send: sendWebhook}
}

// set sets the application's webhook to address, answering its secret.
func (r *webhookRig) set(t *testing.T, address string) appevent.Secret {
	t.Helper()

	secret, err := SetApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, alerts.URL(address), "operator test")
	if err != nil {
		t.Fatalf("SetApplicationWebhook: %v", err)
	}

	return secret
}

// tell queues a webhook.test event, answering its id.
func (r *webhookRig) tell(t *testing.T) string {
	t.Helper()

	id, err := r.a.QueueWebhookTest(t.Context(), r.app.ID, "operator test")
	if err != nil {
		t.Fatalf("QueueWebhookTest: %v", err)
	}

	return id
}

func (r *webhookRig) delivery(t *testing.T, id string) alloc.WebhookDelivery {
	t.Helper()

	d, err := r.a.WebhookDeliveryOf(t.Context(), id)
	if err != nil {
		t.Fatalf("WebhookDeliveryOf: %v", err)
	}

	return d
}

// received is what a receiver was sent.
type received struct {
	id, timestamp, signature, body, path string
}

// receiver answers each request with the next status of answers (the last repeated),
// recording what it was sent.
type receiver struct {
	mu      sync.Mutex
	got     []received
	answers []int
	srv     *httptest.Server
}

func newReceiver(t *testing.T, answers ...int) *receiver {
	t.Helper()

	rc := &receiver{answers: answers}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)

		rc.mu.Lock()
		rc.got = append(rc.got, received{id: req.Header.Get("webhook-id"),
			timestamp: req.Header.Get("webhook-timestamp"), signature: req.Header.Get("webhook-signature"),
			body: string(body), path: req.URL.Path})
		status := rc.answers[min(len(rc.got)-1, len(rc.answers)-1)]
		rc.mu.Unlock()

		if status == http.StatusFound {
			http.Redirect(w, req, "http://127.0.0.1:1/elsewhere", http.StatusFound)

			return
		}

		w.WriteHeader(status)
		_, _ = io.WriteString(w, "receiver says: secret-path-echo")
	}))
	t.Cleanup(rc.srv.Close)

	return rc
}

func (rc *receiver) sent() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	return append([]received(nil), rc.got...)
}

// verified says signature is a valid v1 signature of id, timestamp and body under the
// secret's text, computed here as a receiver would, never by the sender's own code.
func verified(t *testing.T, secret appevent.Secret, id, timestamp, body, signature string) bool {
	t.Helper()

	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret.Text(), "whsec_"))
	if err != nil {
		t.Fatalf("the secret's text: %v", err)
	}

	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "." + body))
	want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	for _, part := range strings.Fields(signature) {
		if hmac.Equal([]byte(part), []byte(want)) {
			return true
		}
	}

	return false
}

// A WEBHOOK'S ADDRESS AND SECRET ARE SEALED UNDER ITS APPLICATION'S DATA KEY, OPEN AS THEY
// WERE SET, AND A ROTATION SIGNS WITH BOTH SECRETS FOR ITS GRACE AND THEN THE NEW ONE ALONE.
func TestAWebhookIsSealedAndOpensAsItWasSet(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	address := "https://hooks.example/path/s3cr3t-segment?token=t0k3n"

	first := r.set(t, address)

	opened, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil || string(opened.URL) != address || len(opened.Secrets) != 1 ||
		opened.Secrets[0].Text() != first.Text() || opened.Version != 1 {
		t.Fatalf("the webhook opened as %d secrets, version %d, %v", len(opened.Secrets), opened.Version, err)
	}

	// THE LEDGER HOLDS NEITHER IN THE CLEAR.
	w, err := r.a.ReadApplicationWebhook(t.Context(), r.app.ID)
	if err != nil {
		t.Fatal(err)
	}

	for _, sealed := range []string{w.SealedURL, w.SealedSecret} {
		if strings.Contains(sealed, "s3cr3t") || strings.Contains(sealed, "t0k3n") ||
			strings.Contains(sealed, strings.TrimPrefix(first.Text(), "whsec_")) {
			t.Fatal("the ledger holds the webhook's address or secret in the clear")
		}
	}

	second, err := RotateApplicationWebhookSecret(t.Context(), r.a, r.ring, r.app.ID, "operator test")
	if err != nil {
		t.Fatalf("RotateApplicationWebhookSecret: %v", err)
	}

	opened, err = OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil || len(opened.Secrets) != 2 || opened.Secrets[0].Text() != second.Text() ||
		opened.Secrets[1].Text() != first.Text() || string(opened.URL) != address || opened.Version != 2 {
		t.Fatalf("a rotated webhook opened with %d secrets, %v", len(opened.Secrets), err)
	}

	r.advance(WebhookRotationGrace)

	opened, err = OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil || len(opened.Secrets) != 1 || opened.Secrets[0].Text() != second.Text() {
		t.Fatalf("past its grace the webhook opened with %d secrets, %v", len(opened.Secrets), err)
	}

	// A VALUE SEALED FOR ONE VERSION DOES NOT OPEN AS ANOTHER: the ledger's row put back a
	// version opens nothing.
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE application_webhooks SET version = 1 WHERE application_id = $1`,
			r.app.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock()); !errors.Is(err,
		errWebhookUnopened) {
		t.Fatalf("a webhook whose version moved under it opened: %v", err)
	}

	if _, err := DataKeyFor(t.Context(), r.a, r.ring, sealing.DomainApplicationWebhooks, r.app.ID); err == nil {
		t.Fatal("DataKeyFor made a webhook's data key, which only its own path makes")
	}
}

// AN OPENED WEBHOOK IS NEVER RENDERED, itself, through a pointer or as a field. Through an
// unexported field of a struct that does not redact itself it is the residual every
// credential type has (the security skill's secrets reference), and nothing holds one so.
func TestAnOpenedWebhookIsNeverRendered(t *testing.T) {
	t.Parallel()

	secret, err := appevent.NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	hook := OpenedWebhook{URL: "https://hooks.example/s3cr3t", Secrets: []appevent.Secret{secret}, Version: 3}

	type holder struct {
		Hook OpenedWebhook
	}

	for _, v := range []any{hook, &hook, holder{Hook: hook}, []OpenedWebhook{hook}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%t", "%q"} {
			if out := fmt.Sprintf(verb, v); strings.Contains(out, "s3cr3t") || strings.Contains(out, "whsec_") {
				t.Errorf("%s rendered the webhook: %s", verb, out)
			}
		}
	}
}

// AN EVENT IS DELIVERED TO ITS APPLICATION'S WEBHOOK, SIGNED AS A RECEIVER VERIFIES IT, AND
// SETTLED: its id, the send's time and a signature of the three under the webhook's secret.
func TestAnEventIsDeliveredSigned(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusNoContent)
	secret := r.set(t, rc.srv.URL+"/hooks/billet")

	id := r.tell(t)
	r.deliverer().pass(t.Context())

	got := rc.sent()
	if len(got) != 1 {
		t.Fatalf("the receiver was sent %d requests", len(got))
	}

	s := got[0]
	if s.id != id || s.path != "/hooks/billet" || s.timestamp != strconv.FormatInt(r.clock().Unix(), 10) ||
		!strings.Contains(s.body, `"type":"webhook.test"`) || !verified(t, secret, s.id, s.timestamp, s.body,
		s.signature) {
		t.Fatalf("the receiver was sent %+v", s)
	}

	if d := r.delivery(t, id); d.State != alloc.DeliveryDelivered || d.Attempts != 1 {
		t.Fatalf("a delivered event reads %+v", d)
	}

	// SETTLED, NEVER SENT AGAIN.
	r.deliverer().pass(t.Context())

	if len(rc.sent()) != 1 {
		t.Fatal("a delivered event was sent again")
	}
}

// A DESTINATION THAT FAILS IS TRIED AGAIN AFTER A WAIT THAT DOUBLES, ONE TRY A PASS, AND
// GIVEN UP ON AND REPORTED AFTER ITS TRIES; one that refuses outright, or answers with a
// redirect, is given up on at once; nothing it wrote reaches a record.
func TestAFailingDestinationIsRetriedThenReported(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusInternalServerError)
	r.set(t, rc.srv.URL+"/hooks")

	first, second := r.tell(t), r.tell(t)
	d := r.deliverer()

	d.pass(t.Context())

	// THE FIRST FAILED AND ENDED THE APPLICATION'S PASS: the second was not asked in it.
	if got := rc.sent(); len(got) != 1 || got[0].id != first {
		t.Fatalf("a failing destination was sent %d requests in a pass", len(got))
	}

	if s := r.delivery(t, second); s.Attempts != 0 {
		t.Fatalf("the second delivery was tried in the pass the first failed: %+v", s)
	}

	f := r.delivery(t, first)
	if f.State != alloc.DeliveryPending || f.Attempts != 1 || !f.NextAt.Equal(r.clock().Add(webhookRetryFirst)) ||
		strings.Contains(f.LastError, "receiver says") || strings.Contains(f.LastError, rc.srv.URL) {
		t.Fatalf("after one failed try the delivery reads %+v", f)
	}

	// THE NEXT PASS TRIES THE SECOND, never the first before its wait.
	d.pass(t.Context())

	if got := rc.sent(); len(got) != 2 || got[1].id != second {
		t.Fatalf("the next pass sent %d requests", len(got))
	}

	// EACH TRY AT ITS WAIT, DOUBLED, UNTIL ITS TRIES ARE SPENT.
	for attempt := 1; attempt < webhookMaxAttempts; attempt++ {
		r.advance(webhookRetryAfter(int64(attempt - 1)))
		d.pass(t.Context())
	}

	if f := r.delivery(t, first); f.State != alloc.DeliveryFailed || f.Attempts != webhookMaxAttempts ||
		!strings.Contains(f.LastError, "500") {
		t.Fatalf("after its tries the delivery reads %+v", f)
	}

	tries := 0
	for _, s := range rc.sent() {
		if s.id == first {
			tries++
		}
	}

	if tries != webhookMaxAttempts {
		t.Fatalf("the first event was sent %d times, want %d", tries, webhookMaxAttempts)
	}

	if waits := []time.Duration{webhookRetryAfter(0), webhookRetryAfter(1), webhookRetryAfter(7),
		webhookRetryAfter(20)}; waits[0] != 30*time.Second || waits[1] != time.Minute || waits[2] != time.Hour ||
		waits[3] != time.Hour {
		t.Fatalf("the waits are %v; want 30s doubling, at most an hour", waits)
	}

	// REFUSED OUTRIGHT, AND A REDIRECT NEVER FOLLOWED: each given up on at once.
	for _, status := range []int{http.StatusGone, http.StatusFound} {
		rc2 := newReceiver(t, status)
		r.set(t, rc2.srv.URL+"/hooks")

		id := r.tell(t)

		r.advance(time.Hour)
		d.pass(t.Context())

		if got := r.delivery(t, id); got.State != alloc.DeliveryFailed || got.Attempts != 1 ||
			!strings.Contains(got.LastError, strconv.Itoa(status)) {
			t.Errorf("a destination answering %d left the delivery %+v", status, got)
		}
	}
}

// A WEBHOOK THAT CANNOT BE OPENED COUNTS AS A FAILED TRY OF WHAT IS DUE, so it is
// reported after its tries and never owed for ever; and one removed under a delivery is
// given up on at once. Neither stops the pass for anyone else.
func TestAWebhookThatCannotBeOpenedIsReported(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")

	id := r.tell(t)

	// ITS DATA KEY DESTROYED UNDER IT, as no path of billet's does but a removal.
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM sealing_data_keys WHERE domain = 'application-webhooks'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	r.deliverer().pass(t.Context())

	if d := r.delivery(t, id); d.State != alloc.DeliveryPending || d.Attempts != 1 ||
		d.LastError != "its webhook could not be opened" {
		t.Fatalf("a webhook that cannot be opened left the delivery %+v", d)
	}

	if len(rc.sent()) != 0 {
		t.Fatal("a webhook that cannot be opened was sent something")
	}

	// THE ROW GONE UNDER A DELIVERY OWED: given up on, whole.
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM application_webhooks WHERE application_id = $1`, r.app.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	r.advance(time.Hour)
	r.deliverer().pass(t.Context())

	if d := r.delivery(t, id); d.State != alloc.DeliveryFailed || d.LastError != "its webhook was removed" {
		t.Fatalf("a delivery whose webhook went reads %+v", d)
	}
}

// A DESTINATION THAT HANGS HOLDS NO TRANSACTION: events are told, and other ledger writes
// made, while a delivery to it waits, so a session's change never waits on a webhook.
func TestAHangingDestinationHoldsUpNoWrite(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)

	release := make(chan struct{})
	entered := make(chan struct{}, 1)

	r.set(t, "http://127.0.0.1:1/hooks")
	r.tell(t)

	d := r.deliverer()
	d.send = func(ctx context.Context, _ string, _ alerts.URL, _ []byte, _ http.Header) error {
		entered <- struct{}{}

		select {
		case <-release:
		case <-ctx.Done():
		}

		return errors.New("alerts: the request failed: it timed out")
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		d.pass(t.Context())
	}()

	<-entered

	// WHILE THE DELIVERY WAITS, AN EVENT IS TOLD AND COMMITTED.
	written := make(chan error, 1)

	go func() {
		_, err := r.a.QueueWebhookTest(t.Context(), r.app.ID, "operator test")
		written <- err
	}()

	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("an event told while a delivery hung: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an event's write waited on a hanging delivery")
	}

	close(release)
	<-done
}

// THE LEDGER'S GAUGE COUNTS THE DELIVERIES BY STATE, every application's.
func TestTheWebhookGaugeCountsDeliveriesByState(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")

	read := ledgerSnapshot(r.a, nil, time.Now)

	snap, err := read(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if got := snap[familyWebhooks]; len(got) != 0 {
		t.Fatalf("samples with nothing owed: %+v", got)
	}

	r.tell(t)
	r.deliverer().pass(t.Context())
	r.tell(t)

	snap, err = read(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]float64{}

	for _, sample := range snap[familyWebhooks] {
		if len(sample.Labels) != 1 {
			t.Fatalf("sample %+v", sample)
		}

		got[sample.Labels[0]] = sample.Value
	}

	if len(got) != 2 || got["pending"] != 1 || got["delivered"] != 1 {
		t.Errorf("by state = %v, want one pending and one delivered", got)
	}
}
