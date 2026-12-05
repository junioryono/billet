package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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

// deliverer is the controller's deliverer, built as the controller builds it, its log
// quiet; its clock is the rig's, through the allocator's.
func (r *webhookRig) deliverer() *webhookDeliverer {
	d := newWebhookDeliverer(r.cfg, r.a, kmsDeployment)
	d.log = slog.New(slog.DiscardHandler)

	return d
}

// passed runs one look of d and waits for every turn it started.
func passed(t *testing.T, d *webhookDeliverer) {
	t.Helper()

	d.pass(t.Context())
	d.turns.Wait()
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
	if err != nil || string(opened.URL()) != address || len(opened.Secrets()) != 1 ||
		opened.Secrets()[0].Text() != first.Text() || opened.Version() != 1 {
		t.Fatalf("the webhook opened as %d secrets, version %d, %v", len(opened.Secrets()), opened.Version(), err)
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
	if err != nil || len(opened.Secrets()) != 2 || opened.Secrets()[0].Text() != second.Text() ||
		opened.Secrets()[1].Text() != first.Text() || string(opened.URL()) != address || opened.Version() != 2 {
		t.Fatalf("a rotated webhook opened with %d secrets, %v", len(opened.Secrets()), err)
	}

	r.advance(WebhookRotationGrace)

	opened, err = OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil || len(opened.Secrets()) != 1 || opened.Secrets()[0].Text() != second.Text() {
		t.Fatalf("past its grace the webhook opened with %d secrets, %v", len(opened.Secrets()), err)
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

	hook := newOpenedWebhook("https://hooks.example/s3cr3t", []appevent.Secret{secret}, 3,
		alloc.DataKey{ID: "k", Wrapped: "wrapped-s3cr3t"})

	type holder struct {
		Hook OpenedWebhook
	}

	for _, v := range []any{hook, &hook, holder{Hook: hook}, []OpenedWebhook{hook}} {
		var logged, text bytes.Buffer

		slog.New(slog.NewJSONHandler(&logged, nil)).Info("m", "v", v)
		slog.New(slog.NewTextHandler(&text, nil)).Info("m", "v", v)

		marshalled, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}

		outs := map[string]string{"json": string(marshalled), "slog json": logged.String(),
			"slog text": text.String()}

		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%t", "%q", "%p"} {
			outs[verb] = fmt.Sprintf(verb, v)
		}

		for how, out := range outs {
			if strings.Contains(out, "s3cr3t") || strings.Contains(out, "whsec_") {
				t.Errorf("%s rendered the webhook: %s", how, out)
			}
		}
	}

	if text, err := hook.MarshalText(); err != nil || strings.Contains(string(text), "s3cr3t") {
		t.Errorf("MarshalText rendered %s, %v", text, err)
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
	passed(t, r.deliverer())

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
	passed(t, r.deliverer())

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

	passed(t, d)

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
	passed(t, d)

	if got := rc.sent(); len(got) != 2 || got[1].id != second {
		t.Fatalf("the next pass sent %d requests", len(got))
	}

	// EACH TRY AT ITS WAIT, DOUBLED, UNTIL ITS TRIES ARE SPENT.
	for attempt := 1; attempt < webhookMaxAttempts; attempt++ {
		r.advance(webhookRetryAfter(int64(attempt - 1)))
		passed(t, d)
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
		passed(t, d)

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

	passed(t, r.deliverer())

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
	passed(t, r.deliverer())

	if d := r.delivery(t, id); d.State != alloc.DeliveryFailed || d.LastError != "its webhook was removed" {
		t.Fatalf("a delivery whose webhook went reads %+v", d)
	}
}

// A DESTINATION THAT HANGS HOLDS NO TRANSACTION AND NO LOOK: events are told, and other
// ledger writes made, while a delivery to it waits, so a session's change never waits on a
// webhook; and the look that started its turn returned without waiting for it.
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

	// EVERY TURN IS LET GO AND JOINED BEFORE THE RIG'S LEDGER CLOSES, whatever the test ends
	// on.
	var once sync.Once

	letGo := func() { once.Do(func() { close(release) }) }

	t.Cleanup(func() {
		letGo()
		d.turns.Wait()
	})

	// THE LOOK RETURNS WHILE ITS TURN HANGS.
	d.pass(t.Context())

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the hanging destination was never sent to")
	}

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

	// A SECOND LOOK STARTS NO SECOND TURN OF THE APPLICATION WHOSE TURN IS UNDER WAY.
	d.pass(t.Context())

	select {
	case <-entered:
		t.Fatal("a second turn of an application already being sent to was started")
	case <-time.After(100 * time.Millisecond):
	}

	letGo()
	d.turns.Wait()
}

// A SLOW DESTINATION HOLDS UP NO OTHER APPLICATION: its turn holds its own place while the
// other's events are delivered.
func TestASlowDestinationHoldsUpNoOtherApplication(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)

	other, err := r.a.CreateApplication(t.Context(), alloc.NewApplication{Name: "other",
		Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		By:       "operator test"})
	if err != nil {
		t.Fatal(err)
	}

	r.set(t, "http://127.0.0.1:1/slow")

	if _, err := SetApplicationWebhook(t.Context(), r.a, r.ring, other.ID, "http://127.0.0.1:1/fast",
		"operator test"); err != nil {
		t.Fatal(err)
	}

	r.tell(t)

	fast, err := r.a.QueueWebhookTest(t.Context(), other.ID, "operator test")
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})

	var once sync.Once

	letGo := func() { once.Do(func() { close(release) }) }

	d := r.deliverer()
	d.send = func(ctx context.Context, _ string, address alerts.URL, _ []byte, _ http.Header) error {
		if strings.HasSuffix(string(address), "/fast") {
			return nil
		}

		select {
		case <-release:
		case <-ctx.Done():
		}

		return nil
	}

	t.Cleanup(func() {
		letGo()
		d.turns.Wait()
	})

	d.pass(t.Context())

	deadline := time.Now().Add(10 * time.Second)

	for r.delivery(t, fast).State != alloc.DeliveryDelivered {
		if time.Now().After(deadline) {
			t.Fatal("the other application's event waited on the slow destination")
		}

		time.Sleep(10 * time.Millisecond)
	}

	letGo()
	d.turns.Wait()
}

// A WEBHOOK REMOVED OR REPLACED DURING A TURN IS SENT NOTHING MORE OF IT: each send asks
// first that its delivery is still owed to the webhook the turn opened.
func TestAWebhookReplacedMidTurnIsSentNothingMore(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/old")

	first, second := r.tell(t), r.tell(t)

	replaced := newReceiver(t, http.StatusOK)

	d := r.deliverer()
	d.send = func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
		err := sendWebhook(ctx, name, address, body, header)

		// THE OPERATOR SETS ANOTHER ADDRESS RIGHT AFTER THE FIRST SEND.
		if _, setErr := SetApplicationWebhook(ctx, r.a, r.ring, r.app.ID, alerts.URL(replaced.srv.URL+"/new"),
			"operator test"); setErr != nil {
			t.Errorf("SetApplicationWebhook: %v", setErr)
		}

		return err
	}

	passed(t, d)

	if got := rc.sent(); len(got) != 1 || got[0].id != first {
		t.Fatalf("the old address was sent %d requests", len(got))
	}

	if s := r.delivery(t, second); s.State != alloc.DeliveryPending || s.Attempts != 0 {
		t.Fatalf("the second delivery reads %+v after the webhook moved", s)
	}

	// THE NEXT LOOK SENDS IT TO THE WEBHOOK THAT STANDS.
	passed(t, r.deliverer())

	if got := replaced.sent(); len(got) != 1 || got[0].id != second || got[0].path != "/new" {
		t.Fatalf("the new address was sent %+v", got)
	}
}

// A ROTATION OF A WEBHOOK REMOVED AND SET AGAIN SINCE IT WAS OPENED IS REFUSED, and never
// writes back the address the removal took away: it seals under the key it opened under.
func TestARotationOfAWebhookReplacedSinceIsRefused(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	r.set(t, "https://hooks.example/old-s3cr3t")

	opened, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil {
		t.Fatal(err)
	}

	if removed, err := r.a.RemoveApplicationWebhook(t.Context(), r.app.ID, "operator test"); err != nil || !removed {
		t.Fatalf("RemoveApplicationWebhook: %v, %v", removed, err)
	}

	r.set(t, "https://hooks.example/new")

	if _, err := rotateFrom(t.Context(), r.a, r.ring, r.app.ID, &opened, "operator test"); !errors.Is(err,
		alloc.ErrWebhookMoved) {
		t.Fatalf("a rotation of a webhook replaced since = %v", err)
	}

	now, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock())
	if err != nil || string(now.URL()) != "https://hooks.example/new" || len(now.Secrets()) != 1 || now.Version() != 1 {
		t.Fatalf("the webhook reads version %d with %d secrets, %v", now.Version(), len(now.Secrets()), err)
	}
}

// THE RETRY SCHEDULE IS ABOUT THREE HOURS, as the documentation says: the waits between a
// delivery's tries, summed.
func TestTheRetryScheduleIsAboutThreeHours(t *testing.T) {
	t.Parallel()

	var total time.Duration
	for attempt := range int64(webhookMaxAttempts - 1) {
		total += webhookRetryAfter(attempt)
	}

	if total < 2*time.Hour+45*time.Minute || total > 3*time.Hour+15*time.Minute {
		t.Fatalf("a delivery is given up on after %v of waits; the documentation says about three hours", total)
	}
}

// THE CONTROLLER STARTS THE DELIVERER, built by newWebhookDeliverer, on its loops: read
// from the source, since what a controller runs is otherwise unobservable here.
func TestTheControllerRunsTheWebhookDeliverer(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "controlplane.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	found := false

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}

		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Background" {
			return true
		}

		run, ok := call.Args[1].(*ast.SelectorExpr)
		if !ok || run.Sel.Name != "Run" {
			return true
		}

		if made, ok := run.X.(*ast.CallExpr); ok {
			if name, ok := made.Fun.(*ast.Ident); ok && name.Name == "newWebhookDeliverer" {
				found = true
			}
		}

		return true
	})

	if !found {
		t.Fatal("controlplane.go starts no newWebhookDeliverer(...).Run on the controller's loops")
	}
}

// THE LEDGER'S GAUGE COUNTS THE DELIVERIES BY STATE, every application's, and is a family
// the source declares, so the registry serves it.
func TestTheWebhookGaugeCountsDeliveriesByState(t *testing.T) {
	t.Parallel()

	declared := false

	for _, f := range ledgerFamilies {
		if f.Name == familyWebhooks && len(f.Labels) == 1 && f.Labels[0] == "state" {
			declared = true
		}
	}

	if !declared {
		t.Fatalf("%s is not declared with its one label, so the registry would drop it", familyWebhooks)
	}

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
	passed(t, r.deliverer())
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
