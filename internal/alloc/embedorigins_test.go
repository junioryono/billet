package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
)

// AN APPLICATION'S EMBED ORIGINS ARE REPLACED WHOLE AND RECORDED (#1026): the list is
// kept in its one sorted form, read back with the application and as its sessions'
// frame-ancestors, each change an event in the transaction that made it; a list the
// parser refuses writes nothing, and none frames nowhere.
func TestAnApplicationsEmbedOriginsAreReplacedWholeAndRecorded(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); got.EmbedOrigins == nil ||
		len(got.EmbedOrigins) != 0 {
		t.Fatalf("a new application's embed origins read %#v, want an empty list", got.EmbedOrigins)
	}

	// EACH WRITE A SECOND LATER, so the newest event is told apart by its time.
	*r.now = r.now.Add(time.Second)

	set, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://b.example", "https://A.example:8443"},
		"operator ops")
	want := []string{"https://a.example:8443", "https://b.example"}

	if err != nil || !slices.Equal(set, want) {
		t.Fatalf("SetApplicationEmbedOrigins = %q, %v; want %q", set, err, want)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins, want) {
		t.Errorf("the application reads %q, want %q", got.EmbedOrigins, want)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); !slices.Equal(got, want) {
		t.Errorf("the session's embed origins read %q, want its application's %q", got, want)
	}

	events := mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventEmbedOrigins ||
		events[0].Detail != "https://a.example:8443 https://b.example" || events[0].Actor != "operator ops" {
		t.Errorf("the change recorded %+v", events)
	}

	// A REFUSED LIST WRITES NOTHING, and says which origin.
	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://c.example", "http://d.example"},
		"operator ops"); !errors.Is(err, ErrEmbedOrigins) {
		t.Errorf("a list holding an http origin answered %v, want ErrEmbedOrigins", err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins, want) {
		t.Errorf("a refused list wrote %q", got.EmbedOrigins)
	}

	// NONE REPLACES THEM ALL, and is recorded as none.
	*r.now = r.now.Add(time.Second)

	if set, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, nil, "application "+r.app.ID); err != nil ||
		len(set) != 0 {
		t.Fatalf("clearing the embed origins answered %q, %v", set, err)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); len(got) != 0 {
		t.Errorf("a session of an application with none reads %q", got)
	}

	events = mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventEmbedOrigins || events[0].Detail != "none" {
		t.Errorf("the clearing recorded %+v", events)
	}
}

// A REMOVED APPLICATION'S SESSIONS FRAME NOWHERE, and its origins are written no more;
// a session that does not exist, or an id of no session's shape, frames nowhere and is
// never an error.
func TestARemovedApplicationsSessionsFrameNowhere(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://a.example"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.RemoveApplication(ctx, r.app.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); len(got) != 0 {
		t.Errorf("a removed application's session reads embed origins %q", got)
	}

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://b.example"},
		"operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Errorf("a removed application's embed origins answered %v, want ErrApplicationRemoved", err)
	}

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, "0123456789abcdef0123456789abcdef", nil,
		"operator ops"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("an application never registered answered %v, want ErrApplicationNotFound", err)
	}

	for _, id := range []string{"0123456789abcdef0123456789abcdef", "not a session", ""} {
		if got, err := r.a.BrowserSessionEmbedOrigins(ctx, id); err != nil || got == nil || len(got) != 0 {
			t.Errorf("session %q's embed origins read %#v, %v; want an empty list", id, got, err)
		}
	}
}

// AN APPLICATION'S KEYS CHANGE ITS ORIGINS A FEW TIMES A MINUTE: each change is an event
// the ledger keeps, so the next past the bound is refused, naming when it would be taken;
// an unchanged list and an operator's change are never refused by it.
func TestAnApplicationsKeysChangeItsOriginsAFewTimesAMinute(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	first := r.now.Add(time.Second)

	for i := range application.EmbedOriginChangesPerMinute {
		*r.now = first.Add(time.Duration(i) * time.Second)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://a%d.example", i)}, "application"); err != nil {
			t.Fatalf("change %d of %d: %v", i+1, application.EmbedOriginChangesPerMinute, err)
		}
	}

	*r.now = r.now.Add(time.Second)

	_, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://next.example"},
		"application")

	var exceeded *application.Exceeded
	if !errors.As(err, &exceeded) || exceeded.Which != application.QuotaEmbedOriginChanges ||
		exceeded.RetryAfter != first.Add(time.Minute).Sub(*r.now) {
		t.Fatalf("the change past the bound answered %v (%+v), want it refused until the first leaves the minute",
			err, exceeded)
	}

	last := fmt.Sprintf("https://a%d.example", application.EmbedOriginChangesPerMinute-1)
	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins,
		[]string{last}) {
		t.Errorf("the refused change wrote %q", got.EmbedOrigins)
	}

	if events := mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 100)); countKind(events,
		application.EventEmbedOrigins) != application.EmbedOriginChangesPerMinute {
		t.Errorf("the refused change recorded an event: %d embed origins events, want %d",
			countKind(events, application.EventEmbedOrigins), application.EmbedOriginChangesPerMinute)
	}

	// THE LIST KEPT, AGAIN, IS ANSWERED; an operator's change is taken.
	if got, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{last},
		"application"); err != nil || !slices.Equal(got, []string{last}) {
		t.Errorf("the unchanged list past the bound answered %q, %v", got, err)
	}

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://ops.example"},
		"operator ops"); err != nil {
		t.Errorf("an operator's change past the bound: %v", err)
	}

	// AT EXACTLY THE MOMENT RETRY-AFTER NAMED, the first has left the minute and the key's
	// next is taken; the operator's change in between counted nothing.
	*r.now = first.Add(time.Minute)

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://later.example"},
		"application"); err != nil {
		t.Errorf("a change at the moment the first left the minute: %v", err)
	}
}

// AN OPERATOR'S CHANGES ARE NOT AN APPLICATION'S: however many an operator makes in a
// minute, the application's own keys still have their whole bound.
func TestAnOperatorsEmbedOriginsChangesCountNothingAgainstTheApplication(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	for i := range application.EmbedOriginChangesPerMinute + 2 {
		*r.now = r.now.Add(time.Second)

		if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{fmt.Sprintf("https://ops%d.example", i)},
			"operator ops"); err != nil {
			t.Fatalf("operator change %d: %v", i+1, err)
		}
	}

	for i := range application.EmbedOriginChangesPerMinute {
		*r.now = r.now.Add(time.Second)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://key%d.example", i)}, "application"); err != nil {
			t.Fatalf("the key's change %d after the operator's: %v", i+1, err)
		}
	}
}

// THE WINDOW IS THE MINUTE, NO SHORTER: changes spread over most of it still count, and
// the refusal names when the oldest leaves it.
func TestAKeysChangesAreCountedOverTheWholeMinute(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	first := r.now.Add(time.Second)

	for i, at := range []time.Duration{0, 50 * time.Second, 51 * time.Second, 52 * time.Second, 53 * time.Second,
		54 * time.Second} {
		*r.now = first.Add(at)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://w%d.example", i)}, "application"); err != nil {
			t.Fatalf("change %d: %v", i+1, err)
		}
	}

	*r.now = first.Add(55 * time.Second)

	_, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://next.example"},
		"application")

	var exceeded *application.Exceeded
	if !errors.As(err, &exceeded) || exceeded.RetryAfter != 5*time.Second {
		t.Errorf("a change 55 s after the first of six answered %v (%+v), want it refused for 5 s", err, exceeded)
	}
}

// A CLOCK STEPPED BACK DOES NOT HOLD A KEY'S CHANGES REFUSED: changes stamped after now
// count nothing, and a refusal never names more than the minute.
func TestAClockSteppedBackCountsNoChangeFromTheFuture(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	for i := range application.EmbedOriginChangesPerMinute {
		*r.now = r.now.Add(time.Second)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://a%d.example", i)}, "application"); err != nil {
			t.Fatalf("change %d: %v", i+1, err)
		}
	}

	*r.now = r.now.Add(-time.Hour)

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://back.example"},
		"application"); err != nil {
		t.Errorf("a change after the clock stepped back an hour: %v", err)
	}

	if got := retryAfter(ts(r.now.Add(time.Hour)), *r.now); got != time.Minute {
		t.Errorf("a change stamped an hour ahead asks a wait of %s, want the minute at most", got)
	}
}

// WITH MORE THAN THE BOUND'S WORTH IN THE MINUTE (a change a clock stepped back let in),
// THE REFUSAL NAMES WHEN ONE MORE FITS: the oldest of the newest six leaving, not the
// oldest of all.
func TestARefusalPastTheBoundNamesWhenOneMoreFits(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	first := r.now.Add(time.Minute)

	for i := range application.EmbedOriginChangesPerMinute {
		*r.now = first.Add(time.Duration(i) * time.Second)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://a%d.example", i)}, "application"); err != nil {
			t.Fatalf("change %d: %v", i+1, err)
		}
	}

	// THE CLOCK STEPS BACK 30 S: the six are ahead of it, and a seventh is taken.
	*r.now = first.Add(-30 * time.Second)

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://back.example"},
		"application"); err != nil {
		t.Fatalf("a change with the clock stepped back: %v", err)
	}

	// CAUGHT UP: seven in the minute; one more fits once the first of the six has left.
	*r.now = first.Add(6 * time.Second)

	_, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://next.example"},
		"application")

	var exceeded *application.Exceeded
	if !errors.As(err, &exceeded) || exceeded.RetryAfter != 54*time.Second {
		t.Errorf("seven in the minute answered %v (%+v), want a refusal until the first of the newest six leaves",
			err, exceeded)
	}
}

// A CHANGE READ BEFORE IT LEFT THE MINUTE COUNTS NOTHING ONCE IT HAS: the refusal is
// judged at the moment it is made, not when its changes were read.
func TestARefusalCountsOnlyChangesStillInTheMinute(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	changes := []string{ts(now.Add(-5 * time.Second)), ts(now.Add(-10 * time.Second)), ts(now.Add(-20 * time.Second)),
		ts(now.Add(-30 * time.Second)), ts(now.Add(-40 * time.Second)), ts(now.Add(-61 * time.Second))}

	if err := embedChangesExceeded(changes, now); err != nil {
		t.Errorf("five changes in the minute and one past it were refused: %v", err)
	}

	changes[5] = ts(now.Add(-50 * time.Second))

	if exceeded, ok := errors.AsType[*application.Exceeded](embedChangesExceeded(changes, now)); !ok ||
		exceeded.Which != application.QuotaEmbedOriginChanges {
		t.Error("six changes in the minute were not refused")
	}
}

// A KEY'S CHANGE WHOSE STAMP DOES NOT READ, AMONG THE MINUTE'S, COUNTS: it cannot be shown
// to have left the minute, so five changes and a damaged one leave no room for a sixth.
func TestAChangeWhoseStampDoesNotReadCounts(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	for i := range application.EmbedOriginChangesPerMinute - 1 {
		*r.now = r.now.Add(time.Second)

		if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID,
			[]string{fmt.Sprintf("https://a%d.example", i)}, "application"); err != nil {
			t.Fatalf("change %d: %v", i+1, err)
		}
	}

	// A STAMP IN THE MINUTE'S RANGE AS TEXT, that does not read as a time.
	stamp := ts(r.now.Add(-time.Second))
	stamp = stamp[:len(stamp)-1] + "X"

	if err := r.a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO application_events (id, at, kind, application_id, key_id, actor, `+
			`detail) VALUES ('damaged', $1, $2, $3, $4, 'application', 'x')`, stamp, application.EventEmbedOrigins,
			r.app.ID, r.key.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	*r.now = r.now.Add(time.Second)

	_, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://next.example"},
		"application")
	if exceeded, ok := errors.AsType[*application.Exceeded](err); !ok || exceeded.Which != application.QuotaEmbedOriginChanges {
		t.Errorf("five changes and one with a damaged stamp answered %v, want the bound's refusal", err)
	}
}

// countKind is how many of events are of kind.
func countKind(events []ApplicationEvent, kind string) int {
	n := 0

	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}

	return n
}

// AN APPLICATION'S OWN KEY CHANGES ITS ORIGINS ONLY WHILE IT STANDS, judged in the write's
// transaction: a key revoked while its request waited changes nothing, and a list equal
// to the one kept records nothing.
func TestAnEmbedOriginsWriteIsHeldToItsKeyAndRecordsOnlyAChange(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	*r.now = r.now.Add(time.Second)

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://a.example"}, "application"); err != nil {
		t.Fatalf("the application's own standing key: %v", err)
	}

	events := mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventEmbedOrigins || events[0].KeyID != r.key.ID {
		t.Errorf("the key's change recorded %+v, want its key named", events)
	}

	before := len(mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 100)))

	// THE SAME LIST AGAIN, in another case: nothing written, nothing recorded.
	*r.now = r.now.Add(time.Second)

	if got, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://A.example"}, "application"); err != nil || !slices.Equal(got, []string{"https://a.example"}) {
		t.Fatalf("an unchanged list answered %q, %v", got, err)
	}

	if after := len(mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 100))); after != before {
		t.Errorf("an unchanged list recorded an event: %d events, want %d", after, before)
	}

	other := newApp2(t, r.a)

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, other.ID, r.key.ID, []string{"https://b.example"}, "application"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("another application's key answered %v, want ErrApplicationNotFound", err)
	}

	// ANOTHER APPLICATION'S LIST AS IT IS KEPT, BY A KEY THAT STANDS but is not its own: the
	// answer that takes no writer still asks whose key it is.
	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, other.ID, r.key.ID, nil, "application"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a standing key sending another application's list kept answered %v, want ErrApplicationNotFound", err)
	}

	if _, err := r.a.RevokeApplicationKey(ctx, r.key.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://c.example"}, "application"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a revoked key answered %v, want ErrApplicationNotFound", err)
	}

	// THE LIST ALREADY KEPT, BY A KEY THAT NO LONGER STANDS OR IS ANOTHER'S, is refused
	// as any change is: the answer that takes no writer still asks the key first.
	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://a.example"}, "application"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a revoked key sending the list kept answered %v, want ErrApplicationNotFound", err)
	}

	if _, err := r.a.SetApplicationEmbedOriginsByKey(ctx, other.ID, r.key.ID, nil, "application"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("another application's key sending its list kept answered %v, want ErrApplicationNotFound", err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins,
		[]string{"https://a.example"}) {
		t.Errorf("a revoked key wrote %q", got.EmbedOrigins)
	}
}

// A ROW BILLET DID NOT WRITE FRAMES NOWHERE: origins kept in any form but the one the
// parser writes (a newline between them, here) are could-not-tell to the viewer, and none
// to a reader of the application.
func TestAStoredRowBilletDidNotWriteFramesNowhere(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	if err := r.a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE applications SET embed_origins = $1 WHERE application_id = $2`,
			"https://a.example\nhttps://b.example", r.app.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if got, err := r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID); !errors.Is(err, application.ErrStoredEmbedOrigins) {
		t.Errorf("the session's origins read %q, %v; want ErrStoredEmbedOrigins", got, err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); got.EmbedOrigins == nil ||
		len(got.EmbedOrigins) != 0 || !got.EmbedOriginsUnreadable {
		t.Errorf("the application reads %q, unreadable %t; want none, said unreadable", got.EmbedOrigins,
			got.EmbedOriginsUnreadable)
	}

	// AND IT IS SET AGAIN OVER THE DAMAGED ROW, which then reads.
	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://a.example"}, "operator ops"); err != nil {
		t.Fatalf("setting origins over a damaged row: %v", err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); got.EmbedOriginsUnreadable ||
		len(got.EmbedOrigins) != 1 {
		t.Errorf("after it was set again the application reads %q, unreadable %t", got.EmbedOrigins,
			got.EmbedOriginsUnreadable)
	}
}

// A KEY REVOKED WHILE ITS WRITE WAITS FOR THE WRITER CHANGES NOTHING: the revocation
// commits while the write is held behind it, so only a check inside the write's own
// transaction sees it.
func TestAKeyRevokedWhileItsWriteWaitsChangesNothing(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	holding, release := make(chan struct{}), make(chan struct{})
	revoked := make(chan error, 1)

	var releaseOnce sync.Once

	letGo := func() { releaseOnce.Do(func() { close(release) }) }

	var workers sync.WaitGroup

	// THE REVOKER LET GO, AND BOTH WORKERS JOINED, HOWEVER THE TEST ENDS: no worker outlives it.
	t.Cleanup(func() {
		letGo()
		workers.Wait()
	})

	workers.Go(func() {
		revoked <- r.a.db.Tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE application_keys SET revoked_at = $1, revoked_reason = 'revoked', `+
				`revoked_by = 'operator ops' WHERE key_id = $2`, ts(*r.now), r.key.ID); err != nil {
				return err
			}

			close(holding)
			<-release

			return nil
		})
	})

	select {
	case <-holding:
	case err := <-revoked:
		t.Fatalf("the revocation ended before it held the writer: %v", err)
	}

	wrote := make(chan error, 1)

	workers.Go(func() {
		_, err := r.a.SetApplicationEmbedOriginsByKey(ctx, r.app.ID, r.key.ID, []string{"https://a.example"}, "application")
		wrote <- err
	})

	// THE WRITE IS GIVEN TIME TO REACH THE WRITER AND WAIT THERE; a write that checked its
	// key before it began would have found it standing. The wait only makes such a write
	// likely to be caught: a correct one passes however long it is.
	time.Sleep(200 * time.Millisecond)

	select {
	case err := <-wrote:
		t.Fatalf("the write did not wait for the writer the revocation held: %v", err)
	default:
	}

	letGo()

	if err := <-revoked; err != nil {
		t.Fatalf("the revocation: %v", err)
	}

	if err := <-wrote; !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("the write behind the revocation answered %v, want ErrApplicationNotFound", err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); len(got.EmbedOrigins) != 0 {
		t.Errorf("a key revoked while its write waited wrote %q", got.EmbedOrigins)
	}
}

// AN APPLICATION'S CHANGE IS ALWAYS A KEY'S: an id of no key's shape (none, or a word an
// operator's change might once have used) is refused before anything is written, and no
// value of it is an operator's authority.
func TestAnEmbedOriginsChangeByNoKeyIsRefused(t *testing.T) {
	r := newViewRig(t)

	for _, keyID := range []string{"", "operator", "0123456789ABCDEF0123456789ABCDEF"} {
		if _, err := r.a.SetApplicationEmbedOriginsByKey(t.Context(), r.app.ID, keyID, []string{"https://a.example"},
			"somebody"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("a change by key %q answered %v, want ErrApplicationNotFound", keyID, err)
		}
	}

	if got := mustRead[Application](t)(r.a.Application(t.Context(), r.app.ID)); len(got.EmbedOrigins) != 0 {
		t.Errorf("a change by no key wrote %q", got.EmbedOrigins)
	}
}
