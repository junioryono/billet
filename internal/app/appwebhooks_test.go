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
	"go/printer"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alerts"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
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
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("the receiver read its request: %v", err)
		}

		rc.mu.Lock()
		rc.got = append(rc.got, received{id: req.Header.Get(appevent.HeaderID),
			timestamp: req.Header.Get(appevent.HeaderTimestamp), signature: req.Header.Get(appevent.HeaderSignature),
			body: string(body), path: req.URL.Path})
		status := rc.answers[min(len(rc.got)-1, len(rc.answers)-1)]
		rc.mu.Unlock()

		if status == http.StatusFound {
			http.Redirect(w, req, "http://127.0.0.1:1/elsewhere", http.StatusFound)

			return
		}

		w.WriteHeader(status)
		if !bodyAllowedForStatus(status) {
			return
		}

		if _, err := io.WriteString(w, "receiver says: secret-path-echo"); err != nil {
			t.Errorf("the receiver answered: %v", err)
		}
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

	if _, err := DataKeyFor(t.Context(), r.a, r.ring, sealing.DomainApplicationWebhooks, r.app.ID); err == nil ||
		!strings.Contains(err.Error(), "made with its webhook, never here") {
		t.Fatalf("DataKeyFor of a webhook's data key answered %v", err)
	}
}

// A WEBHOOK'S VALUE SEALED AS ONE FIELD DOES NOT OPEN AS ANOTHER: its address and its
// secret swapped in the ledger's row open nothing.
func TestAWebhooksValuesAreBoundToTheirFields(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	r.set(t, "https://hooks.example/a")

	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE application_webhooks SET sealed_url = sealed_secret,
			sealed_secret = sealed_url WHERE application_id = $1`, r.app.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock()); !errors.Is(err,
		errWebhookUnopened) || !errors.Is(err, sealing.ErrWrongKey) {
		t.Fatalf("a webhook whose fields were swapped opened: %v; want its place refused", err)
	}

	// ONE THAT IS NOT A VALUE BILLET SEALED NEVER OPENS EITHER, and is no could-not-tell.
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE application_webhooks SET sealed_url = 'not base64!'
			WHERE application_id = $1`, r.app.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, r.clock()); !errors.Is(err,
		errWebhookUnopened) || !errors.Is(err, sealing.ErrMalformed) {
		t.Fatalf("a webhook whose address is not one billet sealed answered %v", err)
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

			// AND IT SAYS SO, where a rendering reaches its methods at all: a struct printed
			// field by field, or as {}, is not a redaction.
			if how != "%p" && !strings.Contains(out, redactedWebhook) {
				t.Errorf("%s rendered the webhook without its redaction: %s", how, out)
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

	// THE FIRST FAILED AND ENDED THE APPLICATION'S TURN: the second was not sent in it, and
	// the try counts against both, since its destination is what failed.
	if got := rc.sent(); len(got) != 1 || got[0].id != first {
		t.Fatalf("a failing destination was sent %d requests in a pass", len(got))
	}

	for _, id := range []string{first, second} {
		f := r.delivery(t, id)
		if f.State != alloc.DeliveryPending || f.Attempts != 1 || !f.NextAt.Equal(r.clock().Add(webhookRetryFirst)) ||
			strings.Contains(f.LastError, "receiver says") || strings.Contains(f.LastError, rc.srv.URL) {
			t.Fatalf("after one failed try a delivery reads %+v", f)
		}
	}

	// NOTHING IS ASKED BEFORE ITS WAIT.
	passed(t, d)

	if got := rc.sent(); len(got) != 1 {
		t.Fatalf("a pass before the wait sent %d requests", len(got))
	}

	// EACH TRY AT ITS WAIT, DOUBLED, UNTIL ITS TRIES ARE SPENT, the destination asked once
	// a try whatever it is owed.
	for attempt := 1; attempt < webhookMaxAttempts; attempt++ {
		r.advance(webhookRetryAfter(int64(attempt - 1)))
		passed(t, d)

		if attempt == webhookMaxAttempts-1 {
			break
		}

		if f := r.delivery(t, second); f.Attempts != int64(attempt+1) ||
			!f.NextAt.Equal(r.clock().Add(webhookRetryAfter(int64(attempt)))) {
			t.Fatalf("after try %d the second delivery reads %+v", attempt+1, f)
		}
	}

	for _, id := range []string{first, second} {
		if f := r.delivery(t, id); f.State != alloc.DeliveryFailed || f.Attempts != webhookMaxAttempts ||
			!strings.Contains(f.LastError, "500") {
			t.Fatalf("after its tries a delivery reads %+v", f)
		}
	}

	if got := rc.sent(); len(got) != webhookMaxAttempts {
		t.Fatalf("the destination was asked %d times, want once a try, %d", len(got), webhookMaxAttempts)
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

	if d := r.delivery(t, id); d.State != alloc.DeliveryFailed || d.LastError != "its webhook was removed" ||
		d.Attempts != 1 {
		t.Fatalf("a delivery whose webhook went reads %+v; want the one try it had, and no more", d)
	}
}

// A DESTINATION THAT HANGS HOLDS NO TRANSACTION AND NO LOOK: events are told, and other
// ledger writes made, while a delivery to it waits, so a session's change never waits on a
// webhook; and the look that started its turn returned without waiting for it.
func TestAHangingDestinationHoldsUpNoWrite(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)

	release := make(chan struct{})
	entered := make(chan struct{}, 4)

	r.set(t, "http://127.0.0.1:1/hooks")
	r.tell(t)

	var (
		sendsMu sync.Mutex
		sends   int
	)

	d := r.deliverer()
	d.send = func(ctx context.Context, _ string, _ alerts.URL, _ []byte, _ http.Header) error {
		sendsMu.Lock()
		sends++
		sendsMu.Unlock()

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
		joined(t, &d.turns)
	})

	// THE LOOK RETURNS WHILE ITS TURN HANGS, asked on a goroutine so a look that waited
	// fails here rather than hanging the test.
	looked := make(chan struct{})

	go func() {
		d.pass(t.Context())
		close(looked)
	}()

	select {
	case <-looked:
	case <-time.After(10 * time.Second):
		t.Fatal("the look waited on the turn it started")
	}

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

	letGo()
	d.turns.Wait()

	sendsMu.Lock()
	defer sendsMu.Unlock()

	if sends != 1 {
		t.Fatalf("the hanging destination was asked %d times", sends)
	}
}

// A LOOK STARTS NO SECOND TURN OF AN APPLICATION WHOSE TURN IS UNDER WAY, whatever it is
// owed: the one under way is staged as the deliverer records it.
func TestALookStartsNoSecondTurnOfAnApplication(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")
	id := r.tell(t)

	d := r.deliverer()
	d.running[r.app.ID] = true

	passed(t, d)

	if got := rc.sent(); len(got) != 0 {
		t.Fatalf("an application whose turn was under way was sent %d", len(got))
	}

	if dl := r.delivery(t, id); dl.State != alloc.DeliveryPending || dl.Attempts != 0 {
		t.Fatalf("its delivery reads %+v", dl)
	}

	delete(d.running, r.app.ID)
	passed(t, d)

	if got := rc.sent(); len(got) != 1 {
		t.Fatalf("once its turn ended it was sent %d", len(got))
	}
}

// A SLOW DESTINATION HOLDS UP NO OTHER APPLICATION: the slow one is owed longest, so its
// turn starts first and holds its own place while the other's events are delivered.
func TestASlowDestinationHoldsUpNoOtherApplication(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	other := r.another(t, "other")

	r.set(t, "http://127.0.0.1:1/slow")

	if _, err := SetApplicationWebhook(t.Context(), r.a, r.ring, other.ID, "http://127.0.0.1:1/fast",
		"operator test"); err != nil {
		t.Fatal(err)
	}

	r.tell(t)
	r.advance(time.Second)

	fast, err := r.a.QueueWebhookTest(t.Context(), other.ID, "operator test")
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	slowEntered := make(chan struct{})

	var once, entered sync.Once

	letGo := func() { once.Do(func() { close(release) }) }

	d := r.deliverer()
	d.send = func(ctx context.Context, _ string, address alerts.URL, _ []byte, _ http.Header) error {
		if strings.HasSuffix(string(address), "/fast") {
			return nil
		}

		entered.Do(func() { close(slowEntered) })

		select {
		case <-release:
		case <-ctx.Done():
		}

		return nil
	}

	t.Cleanup(func() {
		letGo()
		joined(t, &d.turns)
	})

	looked := make(chan struct{})

	go func() {
		d.pass(t.Context())
		close(looked)
	}()

	select {
	case <-slowEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the application owed longest was never sent to")
	}

	deadline := time.Now().Add(10 * time.Second)

	for r.delivery(t, fast).State != alloc.DeliveryDelivered {
		if time.Now().After(deadline) {
			t.Fatal("the other application's event waited on the slow destination")
		}

		time.Sleep(10 * time.Millisecond)
	}

	letGo()
	<-looked
	d.turns.Wait()
}

// ANOTHER APPLICATION'S TURNS ARE THEIR OWN: no more than webhookApplicationsAtOnce run at
// once, and the rest wait for the next look.
func TestNoMoreThanItsPlacesOfApplicationsAreSentToAtOnce(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)

	for i := range webhookApplicationsAtOnce {
		a := r.another(t, fmt.Sprintf("app-%d", i))

		if _, err := SetApplicationWebhook(t.Context(), r.a, r.ring, a.ID, "http://127.0.0.1:1/hooks",
			"operator test"); err != nil {
			t.Fatal(err)
		}

		if _, err := r.a.QueueWebhookTest(t.Context(), a.ID, "operator test"); err != nil {
			t.Fatal(err)
		}
	}

	r.set(t, "http://127.0.0.1:1/hooks")
	r.tell(t)

	release := make(chan struct{})

	var (
		once      sync.Once
		mu        sync.Mutex
		inFlight  int
		mostAtTop int
		sent      int
	)

	letGo := func() { once.Do(func() { close(release) }) }

	d := r.deliverer()
	d.send = func(ctx context.Context, _ string, _ alerts.URL, _ []byte, _ http.Header) error {
		mu.Lock()
		inFlight++
		sent++
		mostAtTop = max(mostAtTop, inFlight)
		mu.Unlock()

		select {
		case <-release:
		case <-ctx.Done():
		}

		mu.Lock()
		inFlight--
		mu.Unlock()

		return nil
	}

	t.Cleanup(func() {
		letGo()
		joined(t, &d.turns)
	})

	d.pass(t.Context())

	deadline := time.Now().Add(10 * time.Second)

	for {
		mu.Lock()
		n := inFlight
		mu.Unlock()

		if n == webhookApplicationsAtOnce {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d sends under way; want every place, %d, taken", n, webhookApplicationsAtOnce)
		}

		time.Sleep(10 * time.Millisecond)
	}

	letGo()
	d.turns.Wait()

	mu.Lock()
	most, all := mostAtTop, sent
	mu.Unlock()

	if most != webhookApplicationsAtOnce || all != webhookApplicationsAtOnce {
		t.Fatalf("%d applications were sent to at once, %d in all; want %d", most, all, webhookApplicationsAtOnce)
	}

	// ONE WAS LEFT OUT OF THE LOOK, AND IS SENT TO AT THE NEXT.
	if owed, err := r.a.ApplicationsOwedDeliveries(t.Context(), r.clock(), 100); err != nil || len(owed) != 1 {
		t.Fatalf("after the look, owed: %v, %v; want the one left out", owed, err)
	}

	passed(t, d)

	if owed, err := r.a.ApplicationsOwedDeliveries(t.Context(), r.clock(), 100); err != nil || len(owed) != 0 {
		t.Fatalf("after the next look, still owed: %v, %v", owed, err)
	}
}

// A TURN SENDS WHAT IS DUE A PAGE AT A TIME UNTIL NOTHING IS, WITHIN ITS BOUND: more than a
// page is delivered in one turn, and a turn with no time sends nothing.
func TestATurnSendsEveryPageWithinItsBound(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")

	for range webhookDeliveriesATurn + 1 {
		r.tell(t)
	}

	spent := r.deliverer()
	spent.turn = 0
	passed(t, spent)

	if got := rc.sent(); len(got) != 0 {
		t.Fatalf("a turn with no time sent %d", len(got))
	}

	passed(t, r.deliverer())

	if got := rc.sent(); len(got) != webhookDeliveriesATurn+1 {
		t.Fatalf("one turn sent %d of %d due", len(got), webhookDeliveriesATurn+1)
	}
}

// THE DELIVERER RUNS UNTIL ITS CONTEXT ENDS, looking again every tick, and returns only
// once every turn it started has: a turn never outlives the controller's stop.
func TestTheDelivererRunsUntilStoppedAndJoinsItsTurns(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")

	d := r.deliverer()
	d.every = 10 * time.Millisecond

	hold := make(chan struct{})
	held := make(chan struct{})

	var (
		holding            atomic.Bool
		heldOnce, freeOnce sync.Once
	)

	free := func() { freeOnce.Do(func() { close(hold) }) }

	send := d.send
	d.send = func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
		if holding.Load() {
			heldOnce.Do(func() { close(held) })
			<-hold

			return errors.New("alerts: the request failed: it was stopped")
		}

		return send(ctx, name, address, body, header)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	ran := make(chan struct{})

	go func() {
		d.Run(ctx)
		close(ran)
	}()

	// NEVER OUTLIVING THE TEST, whatever it ends on: the rig's ledger closes after.
	t.Cleanup(func() {
		stop()
		free()

		select {
		case <-ran:
		case <-time.After(time.Minute):
			t.Error("the deliverer outlived its test")
		}
	})

	// AN EVENT TOLD AFTER IT STARTED IS DELIVERED BY A LATER TICK.
	first := r.tell(t)

	deadline := time.Now().Add(10 * time.Second)

	for r.delivery(t, first).State != alloc.DeliveryDelivered {
		if time.Now().After(deadline) {
			t.Fatal("an event told while the deliverer ran was never delivered")
		}

		time.Sleep(10 * time.Millisecond)
	}

	// A SEND UNDER WAY AT THE STOP HOLDS THE RETURN UNTIL IT ENDS.
	holding.Store(true)
	r.tell(t)

	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the second event was never sent")
	}

	stop()

	select {
	case <-ran:
		t.Fatal("the deliverer returned while a turn it started was still sending")
	case <-time.After(200 * time.Millisecond):
	}

	free()

	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the deliverer never returned once its turn ended")
	}
}

// A ROTATED WEBHOOK'S DELIVERIES ARE SIGNED WITH BOTH SECRETS FOR ITS GRACE, each
// verifying as a receiver checks it, and with the new one alone after it.
func TestARotatedWebhookSignsWithBothSecretsForItsGrace(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	old := r.set(t, rc.srv.URL+"/hooks")

	current, err := RotateApplicationWebhookSecret(t.Context(), r.a, r.ring, r.app.ID, "operator test")
	if err != nil {
		t.Fatalf("RotateApplicationWebhookSecret: %v", err)
	}

	r.tell(t)
	passed(t, r.deliverer())

	r.advance(WebhookRotationGrace)
	r.tell(t)
	passed(t, r.deliverer())

	got := rc.sent()
	if len(got) != 2 {
		t.Fatalf("the receiver was sent %d", len(got))
	}

	in, past := got[0], got[1]

	if len(strings.Fields(in.signature)) != 2 || !verified(t, current, in.id, in.timestamp, in.body, in.signature) ||
		!verified(t, old, in.id, in.timestamp, in.body, in.signature) {
		t.Errorf("within the grace the delivery was signed %q", in.signature)
	}

	if len(strings.Fields(past.signature)) != 1 ||
		!verified(t, current, past.id, past.timestamp, past.body, past.signature) ||
		verified(t, old, past.id, past.timestamp, past.body, past.signature) {
		t.Errorf("past the grace the delivery was signed %q", past.signature)
	}
}

// A WEBHOOK REMOVED OR REPLACED DURING A TURN IS SENT NOTHING MORE OF IT: each send asks
// first that its delivery is still owed to the webhook the turn opened. And THE ANSWER OF
// THE ONE SEND UNDER WAY CHANGES NOTHING THE WEBHOOK THAT STANDS IS OWED, whatever it was:
// a delivery the old address took, or refused for good, is owed to the new one still.
func TestAWebhookReplacedMidTurnIsSentNothingMore(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer  int
		change  func(t *testing.T, r *webhookRig, to string)
		removes bool
	}{
		"set again, delivered":             {http.StatusOK, setTo, false},
		"set again, refused for good":      {http.StatusNotFound, setTo, false},
		"set again, failing":               {http.StatusInternalServerError, setTo, false},
		"removed and set again, delivered": {http.StatusOK, removeThenSet, true},
		"removed":                          {http.StatusOK, nil, true},
	} {
		r := newWebhookRig(t)
		rc := newReceiver(t, c.answer)
		r.set(t, rc.srv.URL+"/old")

		first, second := r.tell(t), r.tell(t)

		replaced := newReceiver(t, http.StatusOK)

		d := r.deliverer()
		d.send = func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
			err := sendWebhook(ctx, name, address, body, header)

			// THE OPERATOR CHANGES THE WEBHOOK WHILE THE FIRST SEND IS UNDER WAY.
			if c.change != nil {
				c.change(t, r, replaced.srv.URL+"/new")
			} else if _, err := r.a.RemoveApplicationWebhook(ctx, r.app.ID, "operator test"); err != nil {
				t.Errorf("RemoveApplicationWebhook: %v", err)
			}

			return err
		}

		passed(t, d)

		if got := rc.sent(); len(got) != 1 || got[0].id != first {
			t.Fatalf("%s: the old address was sent %d requests", name, len(got))
		}

		if c.removes {
			// REMOVED: what it was owed is given up on by the removal, never by the send's
			// answer, which counts no try against it; a webhook set since is owed none of it.
			for _, id := range []string{first, second} {
				if s := r.delivery(t, id); s.State != alloc.DeliveryFailed || s.Attempts != 0 ||
					s.LastError != "its webhook was removed" {
					t.Errorf("%s: a delivery reads %+v after its webhook was removed", name, s)
				}
			}

			passed(t, r.deliverer())

			if got := replaced.sent(); len(got) != 0 {
				t.Errorf("%s: a webhook set after a removal was sent %d of what the removed one was owed", name,
					len(got))
			}

			continue
		}

		for _, id := range []string{first, second} {
			if s := r.delivery(t, id); s.State != alloc.DeliveryPending || s.Attempts != 0 {
				t.Errorf("%s: a delivery reads %+v after the webhook moved", name, s)
			}
		}

		// THE NEXT LOOK SENDS BOTH TO THE WEBHOOK THAT STANDS.
		passed(t, r.deliverer())

		got := replaced.sent()
		if len(got) != 2 || got[0].id != first || got[1].id != second || got[0].path != "/new" {
			t.Fatalf("%s: the new address was sent %+v", name, got)
		}
	}
}

// setTo sets r's application's webhook to address, over the one that stands.
func setTo(t *testing.T, r *webhookRig, address string) {
	t.Helper()

	if _, err := SetApplicationWebhook(t.Context(), r.a, r.ring, r.app.ID, alerts.URL(address),
		"operator test"); err != nil {
		t.Errorf("SetApplicationWebhook: %v", err)
	}
}

// removeThenSet removes r's application's webhook and sets it again at address, at its
// first version again under a new data key.
func removeThenSet(t *testing.T, r *webhookRig, address string) {
	t.Helper()

	if _, err := r.a.RemoveApplicationWebhook(t.Context(), r.app.ID, "operator test"); err != nil {
		t.Errorf("RemoveApplicationWebhook: %v", err)
	}

	setTo(t, r, address)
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

// bodyAllowedForStatus says whether an answer of status may carry a body.
func bodyAllowedForStatus(status int) bool {
	return status != http.StatusNoContent && status != http.StatusNotModified && status >= http.StatusOK
}

// another creates another application of r's ledger, named name.
func (r *webhookRig) another(t *testing.T, name string) alloc.Application {
	t.Helper()

	a, err := r.a.CreateApplication(t.Context(), alloc.NewApplication{Name: name,
		Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		By:       "operator test"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return a
}

// A WEBHOOK BILLET COULD NOT TELL OPENS COUNTS NO TRY: its key file absent from this host
// (a controller restored or promoted before its keys arrived), or there and unreadable (as
// a key service that does not answer would be), is the host's fault and proves nothing
// about the webhook's values, so what it is owed waits a little, untouched, and is
// delivered once the key reads again.
func TestAWebhookThatCouldNotBeOpenedCountsNoTry(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		root        bool
		fault, mend func(path string) error
	}{
		"its key file absent": {true, func(path string) error { return os.Rename(path, path+".away") },
			func(path string) error { return os.Rename(path+".away", path) }},
		"its key file unreadable": {false, func(path string) error { return os.Chmod(path, 0) },
			func(path string) error { return os.Chmod(path, 0o600) }},
	} {
		if !c.root && os.Geteuid() == 0 {
			t.Logf("%s: root reads a file whatever its mode, so it cannot be staged", name)

			continue
		}

		r := newWebhookRig(t)
		rc := newReceiver(t, http.StatusOK)
		r.set(t, rc.srv.URL+"/hooks")

		id := r.tell(t)

		keys, err := r.a.SealingKeys(t.Context())
		if err != nil || len(keys) != 1 {
			t.Fatalf("%s: SealingKeys: %d, %v", name, len(keys), err)
		}

		path := filepath.Join(sealing.Dir(r.cfg.Server.IdentityDir), sealing.FileName(keys[0].ID))

		if err := c.fault(path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		mended := false

		t.Cleanup(func() {
			if !mended {
				if err := c.mend(path); err != nil {
					t.Errorf("%s: put the key file back: %v", name, err)
				}
			}
		})

		passed(t, r.deliverer())

		// IT WAITS A LITTLE, behind what can be sent, counting no try.
		if d := r.delivery(t, id); d.State != alloc.DeliveryPending || d.Attempts != 0 || d.LastError != "" ||
			!d.NextAt.Equal(r.clock().Add(webhookUnreadWait)) {
			t.Fatalf("%s: a webhook that could not be told opened left the delivery %+v", name, d)
		}

		if len(rc.sent()) != 0 {
			t.Fatalf("%s: a webhook that could not be opened was sent something", name)
		}

		if err := c.mend(path); err != nil {
			t.Fatal(err)
		}

		mended = true

		r.advance(webhookUnreadWait)
		passed(t, r.deliverer())

		if d := r.delivery(t, id); d.State != alloc.DeliveryDelivered {
			t.Fatalf("%s: once its key read again the delivery reads %+v", name, d)
		}
	}
}

// A TURN WHOSE ANSWERS ARE NOT RECORDED ENDS: a ledger that reads and does not write is
// never sent the same deliveries again and again within one turn.
func TestATurnWhoseAnswersAreNotRecordedEnds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer    int
		forgotten bool
		want      int
	}{
		"delivered":        {http.StatusOK, false, 1},
		"refused for good": {http.StatusNotFound, false, 1},
		"no longer kept":   {http.StatusOK, true, 0},
	} {
		r := newWebhookRig(t)
		rc := newReceiver(t, c.answer)
		r.set(t, rc.srv.URL+"/hooks")

		for range webhookDeliveriesATurn + 1 {
			r.tell(t)
		}

		// EVERY WRITE OF A DELIVERY REFUSED, its reads answered; and, where its events are
		// no longer kept, nothing to send.
		if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
			if c.forgotten {
				if _, err := tx.ExecContext(t.Context(), `DELETE FROM application_event_log`); err != nil {
					return err
				}
			}

			_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER deliveries_refused BEFORE UPDATE ON
				application_webhook_deliveries BEGIN SELECT RAISE(ABORT, 'refused'); END`)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		// A TURN THAT WENT ON WOULD SEND ITS PAGE AGAIN AND AGAIN; a short bound fails it
		// fast.
		d := r.deliverer()
		d.turn = 2 * time.Second

		// EACH WRITE IT TRIED AND COULD NOT RECORD IS LOGGED: one, and then the turn ends.
		var logged lockedBuffer

		d.log = slog.New(slog.NewTextHandler(&logged, nil))
		passed(t, d)

		if got := rc.sent(); len(got) != c.want {
			t.Errorf("%s: a turn whose answer was not recorded sent %d, want %d", name, len(got), c.want)
		}

		if n := strings.Count(logged.String(), "level=WARN"); n != 1 {
			t.Errorf("%s: the turn tried %d writes it could not record, want one", name, n)
		}
	}
}

// A WEBHOOK THAT DOES NOT OPEN IS CHARGED AS THE ROW THAT WAS READ: one removed and set
// again while it was being opened is owed nothing of the old one's failure. The row read
// is the old one, and the data key the open reads is the new one's, which is not the one
// the row names: the open fails, and is charged to the old row alone.
func TestAWebhookThatDoesNotOpenIsChargedAsTheRowRead(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/old")
	first := r.tell(t)

	var told string

	d := r.deliverer()
	ring := d.ring
	d.ring = func(ctx context.Context) sealing.Ring {
		// THE OPERATOR REMOVES AND SETS IT AGAIN BETWEEN THE ROW'S READ AND ITS OPEN, and an
		// event is told to the new one.
		if told == "" {
			removeThenSet(t, r, rc.srv.URL+"/new")
			told = tellOrError(t, r)
		}

		return ring(ctx)
	}

	passed(t, d)

	if told == "" {
		t.Fatal("the webhook was never opened, so the test proves nothing")
	}

	if dl := r.delivery(t, told); dl.State != alloc.DeliveryPending || dl.Attempts != 0 || dl.LastError != "" {
		t.Fatalf("the new webhook's delivery was charged the old one's failure: %+v", dl)
	}

	if dl := r.delivery(t, first); dl.State != alloc.DeliveryFailed || dl.LastError != "its webhook was removed" {
		t.Fatalf("the old webhook's delivery reads %+v", dl)
	}
}

// A TRY OF A WEBHOOK REMOVED AND SET AGAIN WHILE IT WAS UNDER WAY CHARGES THE NEW ONE
// NOTHING: the new one is at its first version again, under a new data key, and only the
// data key tells the two apart.
func TestAFailedTryOfAReplacedWebhookChargesTheNewOneNothing(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusInternalServerError)
	r.set(t, rc.srv.URL+"/old")
	r.tell(t)

	var told string

	d := r.deliverer()
	d.send = func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
		err := sendWebhook(ctx, name, address, body, header)

		removeThenSet(t, r, rc.srv.URL+"/new")
		told = tellOrError(t, r)

		return err
	}

	passed(t, d)

	if w, err := r.a.ReadApplicationWebhook(t.Context(), r.app.ID); err != nil || w.Version != 1 {
		t.Fatalf("the new webhook reads %+v, %v; the test needs it at its first version", w, err)
	}

	if dl := r.delivery(t, told); dl.State != alloc.DeliveryPending || dl.Attempts != 0 || dl.LastError != "" ||
		!dl.NextAt.Equal(r.clock()) {
		t.Fatalf("the new webhook's delivery was charged the old one's try: %+v", dl)
	}
}

// AN OPERATOR'S TEST ASKS A DESTINATION WAITING OUT A FAILED TRY AT THE NEXT LOOK, alone,
// and its answer wakes what waited: a destination fixed while it waited is delivered at
// the look after, not at the end of its wait.
func TestAnOperatorsTestAsksAWaitingDestinationNow(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusInternalServerError, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")
	first := r.tell(t)

	d := r.deliverer()
	passed(t, d)

	if got := rc.sent(); len(got) != 1 {
		t.Fatalf("the first look asked %d times", len(got))
	}

	// NOTHING IS ASKED DURING THE WAIT, until the operator tests it.
	r.advance(time.Second)
	passed(t, d)

	if got := rc.sent(); len(got) != 1 {
		t.Fatalf("a destination waiting out a failed try was asked %d times", len(got))
	}

	// THE TEST IS ASKED ALONE, and its answer wakes what waited.
	test := r.tell(t)
	passed(t, d)

	if dl := r.delivery(t, test); dl.State != alloc.DeliveryDelivered {
		t.Fatalf("an operator's test reads %+v", dl)
	}

	if dl := r.delivery(t, first); dl.State != alloc.DeliveryPending || dl.Attempts != 1 ||
		!dl.NextAt.Equal(r.clock()) {
		t.Fatalf("after the test was delivered, what waited reads %+v; want it due now", dl)
	}

	passed(t, d)

	if dl := r.delivery(t, first); dl.State != alloc.DeliveryDelivered {
		t.Fatalf("at the next look what waited reads %+v", dl)
	}
}

// AN OPERATOR'S TEST OF A DESTINATION STILL FAILING IS ITS OWN TRY, never the backlog's:
// testing it again and again while it is being mended spends none of what it is owed.
func TestAFailedTestIsItsOwnTry(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusInternalServerError)
	r.set(t, rc.srv.URL+"/hooks")
	first := r.tell(t)

	d := r.deliverer()
	passed(t, d)

	for range 5 {
		r.advance(time.Second)
		r.tell(t)
		passed(t, d)
	}

	if got := rc.sent(); len(got) != 6 {
		t.Fatalf("the destination was asked %d times; want the first and each test", len(got))
	}

	if dl := r.delivery(t, first); dl.State != alloc.DeliveryPending || dl.Attempts != 1 {
		t.Fatalf("five failed tests left the first delivery %+v; want its one try alone", dl)
	}
}

// AN EVENT THE LOG NO LONGER HOLDS IS GIVEN UP ON, never sent, counting no try.
func TestAnEventNoLongerKeptIsGivenUpOn(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusOK)
	r.set(t, rc.srv.URL+"/hooks")
	id := r.tell(t)

	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM application_event_log WHERE id = $1`, id)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	passed(t, r.deliverer())

	if got := rc.sent(); len(got) != 0 {
		t.Fatalf("an event no longer kept was sent %d times", len(got))
	}

	if dl := r.delivery(t, id); dl.State != alloc.DeliveryFailed || dl.Attempts != 0 ||
		dl.LastError != "its event is no longer kept" {
		t.Fatalf("an event no longer kept left its delivery %+v", dl)
	}
}

// THE API'S EVENTS AND WEBHOOK VIEW ARE READ FROM THE LEDGER as the edge reads them: the
// stream a page after a place, each event with its row's id, and where the webhook's
// deliveries stand only for a key that reads events, its counts and its last failure.
func TestTheEdgeReadsAnApplicationsEventsAndWebhookFromTheLedger(t *testing.T) {
	t.Parallel()

	r := newWebhookRig(t)
	rc := newReceiver(t, http.StatusNotFound)
	r.set(t, rc.srv.URL+"/hooks")

	first, second, third := r.tell(t), r.tell(t), r.tell(t)

	// THE FIRST REFUSED FOR GOOD, the rest still owed.
	d := r.deliverer()
	d.send = func(ctx context.Context, name string, address alerts.URL, body []byte, header http.Header) error {
		if header.Get(appevent.HeaderID) != first {
			return errors.New("alerts: the request failed: it was stopped")
		}

		return sendWebhook(ctx, name, address, body, header)
	}

	passed(t, d)

	e := edgeApplications{a: r.a, now: r.clock}

	page, err := e.After(t.Context(), r.app.ID, 1, 10)
	if err != nil || len(page) != 2 || page[0].Seq != 2 || page[0].ID != second || page[1].ID != third ||
		!strings.Contains(string(page[0].Payload), second) {
		t.Fatalf("the page after 1 is %+v, %v", page, err)
	}

	key := func(name string, scopes ...string) string {
		k, err := r.a.CreateApplicationKey(t.Context(), alloc.NewApplicationKey{ApplicationID: r.app.ID,
			Hash: strings.Repeat(name[:1], 64), Prefix: "bak_" + strings.Repeat(name[:1], 8), Label: name,
			Scopes: scopes, By: "operator test"})
		if err != nil {
			t.Fatalf("CreateApplicationKey: %v", err)
		}

		return k.ID
	}

	reads := key("a", "events:read")
	sessions := key("b", "browser:sessions")

	v, err := e.Application(t.Context(), r.app.ID, reads)
	if w := v.Webhook; err != nil || !w.Configured || w.Pending != 2 || w.Failed != 1 ||
		!strings.Contains(w.LastFailure, "404") || w.LastFailureAt.IsZero() {
		t.Fatalf("a key reading events was shown %+v, %v", v.Webhook, err)
	}

	if v, err := e.Application(t.Context(), r.app.ID, sessions); err != nil || v.Webhook != (api.WebhookView{}) {
		t.Fatalf("a key that does not read events was shown %+v, %v", v.Webhook, err)
	}
}

// THE EDGE OFFERS AN APPLICATION'S EVENTS WHEREVER IT TAKES APPLICATIONS' KEYS, browsers
// or not: its API's options gain api.WithEvents(edgeApplications{...}) under exactly that
// condition, and those options are the ones its API is built with. Read from the source,
// since what an edge's API is built with is otherwise unobservable here.
func TestTheEdgeOffersTheEventStream(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "edge.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	render := func(n ast.Node) string {
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}

		return b.String()
	}

	offered, built := false, false

	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.IfStmt:
			if render(n.Cond) != "e.Applications != nil" || n.Init != nil || n.Else != nil {
				return true
			}

			for _, st := range n.Body.List {
				if render(st) == "apiOpts = append(apiOpts, api.WithEvents(edgeApplications{a: a, now: time.Now}))" {
					offered = true
				}
			}
		case *ast.CallExpr:
			if strings.HasPrefix(render(n.Fun), "api.New") && n.Ellipsis.IsValid() &&
				render(n.Args[len(n.Args)-1]) == "apiOpts" {
				built = true
			}
		}

		return true
	})

	if !offered || !built {
		t.Fatalf("edge.go offers the stream %v under `e.Applications != nil` alone, and builds its API with "+
			"those options %v", offered, built)
	}
}

// tellOrError is r.tell for a hook that runs off the test's goroutine, where a failure is
// an error the test reads, never a Goexit of the turn that ran it.
func tellOrError(t *testing.T, r *webhookRig) string {
	t.Helper()

	id, err := r.a.QueueWebhookTest(t.Context(), r.app.ID, "operator test")
	if err != nil {
		t.Errorf("QueueWebhookTest: %v", err)
	}

	return id
}

// joined waits for every turn of a deliverer to end, failing the test, rather than
// hanging it, past a minute.
func joined(t *testing.T, turns *sync.WaitGroup) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		turns.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Error("a turn outlived its test")
	}
}

// lockedBuffer is a buffer the deliverer's turns may log to at once.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}
