package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/state"
)

// These are #248: a purchase that buys nothing says why, the order or the
// allocator, and the status report names the waiter that holds the line.

// logLines is a JSON log a test can read back by message.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

// with returns every record whose message starts with msg.
func (l *logLines) with(t *testing.T, msg string) []map[string]any {
	t.Helper()

	l.mu.Lock()
	defer l.mu.Unlock()

	var out []map[string]any

	scanner := bufio.NewScanner(bytes.NewReader(l.buf.Bytes()))
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("a log line is not JSON: %v: %s", err, scanner.Text())
		}

		if strings.HasPrefix(stringAttr(record, "msg"), msg) {
			out = append(out, record)
		}
	}

	return out
}

// stringAttr is a record's string attribute, or "" when it has none.
func stringAttr(record map[string]any, key string) string {
	s, ok := record[key].(string)
	if !ok {
		return ""
	}

	return s
}

// loggedListeners is orderedListeners with a log the test reads.
func loggedListeners(t *testing.T, tiers []config.Tier, vcpu int, order config.AdmissionOrder,
) (*alloc.Allocator, *logLines, []*Listener) {
	t.Helper()

	a, err := alloc.New(openState(t), alloc.Limits{MaxVCPU: vcpu, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	registerHost(t, a)

	lines := &logLines{}
	logger := slog.New(slog.NewJSONHandler(lines, &slog.HandlerOptions{Level: slog.LevelInfo}))

	s := New(a, nil, tiers, "refusal-test", logger, WithNodeRunner(&launchLog{}), WithAdmissionOrder(order))

	listeners := make([]*Listener, 0, len(tiers))
	for i := range tiers {
		listeners = append(listeners, NewListener(a, tiers[i].Label, &fakeSession{}, s.listenerOpts(nil)...))
	}

	return a, lines, listeners
}

const declineMessage = "assigned a request with no escrow to back it; keeping it for its tier's turn"

// A DECLINE THE ORDER CAUSED NAMES THE WAITER THAT HOLDS THE LINE.
//
// The 2026-09-25 incident logged 224 of these with no reason, and could not
// tell the order holding room for another tier from the allocator refusing.
func TestADeclineTheOrderCausedNamesTheWaiter(t *testing.T) {
	t.Parallel()

	a, lines, listeners := loggedListeners(t, contenders(), 8, config.AdmissionFair)
	small, large := listeners[0], listeners[1]

	if err := small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	if err := large.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("large tier reconcile: %v", err)
	}

	freeOneLease(t, a)

	if err := small.handle(t.Context(), directlyAssigned(1, "J-small", 3)); err != nil {
		t.Fatalf("small tier handle: %v", err)
	}

	declines := lines.with(t, declineMessage)
	if len(declines) != 1 {
		t.Fatalf("logged %d declines, want the one the order caused: %v", len(declines), declines)
	}

	if got := declines[0]["held_by"]; got != "b-large" {
		t.Errorf("the decline names held_by %v, want the waiting large tier: %v", got, declines[0])
	}

	if reason := stringAttr(declines[0], "reason"); !strings.Contains(reason, "admission order") {
		t.Errorf("the decline's reason %q does not say the admission order refused it", reason)
	}
}

// A DECLINE THE ALLOCATOR CAUSED SAYS WHAT IT HAS NO ROOM IN, and names no
// waiter: under fill nothing waits in line, so every refusal is the allocator's.
func TestADeclineTheAllocatorCausedSaysWhy(t *testing.T) {
	t.Parallel()

	_, lines, listeners := loggedListeners(t, contenders(), 8, config.AdmissionFill)
	small := listeners[0]

	if err := small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	if err := small.handle(t.Context(), directlyAssigned(1, "J-small", 3)); err != nil {
		t.Fatalf("small tier handle: %v", err)
	}

	declines := lines.with(t, declineMessage)
	if len(declines) != 1 {
		t.Fatalf("logged %d declines, want one: %v", len(declines), declines)
	}

	if got, named := declines[0]["held_by"]; named {
		t.Errorf("an allocator refusal named a waiter %v: %v", got, declines[0])
	}

	reason := stringAttr(declines[0], "reason")
	if !strings.Contains(reason, "the allocator has no room") || !strings.Contains(reason, "deployment ceiling") {
		t.Errorf("the decline's reason %q does not say the allocator refused it for the ceiling", reason)
	}
}

// THE POOL PATH SAYS IT ONCE, not on every poll: a waiting tier reconciles
// before every poll, and a line each time would bury everything else.
func TestThePoolPathSaysWhyOncePerReason(t *testing.T) {
	t.Parallel()

	_, lines, listeners := loggedListeners(t, contenders(), 8, config.AdmissionFair)
	small, large := listeners[0], listeners[1]

	if err := small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	for range 3 {
		if err := large.reconcilePool(t.Context(), 1); err != nil {
			t.Fatalf("large tier reconcile: %v", err)
		}
	}

	said := lines.with(t, "assigned work is waiting")
	if len(said) != 1 {
		t.Fatalf("the refused tier said why %d times over three polls, want once: %v", len(said), said)
	}

	if said[0]["tier"] != "b-large" {
		t.Errorf("the line names tier %v, want b-large: %v", said[0]["tier"], said[0])
	}

	if reason := stringAttr(said[0], "reason"); !strings.Contains(reason, "deployment ceiling") {
		t.Errorf("the reason %q does not name the ceiling the small tier spent", reason)
	}
}

// A TIER AT ITS OWN CAP PUBLISHES WHY, THOUGH IT NEVER WAITS IN LINE: its
// refusal is its own max_concurrent, so the order leaves it out, and the
// report is then the only place its reason is said.
func TestATierAtItsCapPublishesItsRefusal(t *testing.T) {
	t.Parallel()

	capped := tierOf("a-capped", 4)
	capped.MaxConcurrent = 1

	a, _, listeners := loggedListeners(t, []config.Tier{capped}, 64, config.AdmissionFair)

	if err := listeners[0].reconcilePool(t.Context(), 3); err != nil {
		t.Fatalf("capped tier reconcile: %v", err)
	}

	listeners[0].reportCapacity(t.Context(), nil, "")

	got, err := a.CapacityReport(t.Context(), "a-capped")
	if err != nil {
		t.Fatalf("read the capped tier's report: %v", err)
	}

	if got.Listener.WaitingSince != "" {
		t.Fatalf("a tier at its own cap waits in line (%+v), so this case cannot show its reason outside it",
			got.Listener)
	}

	if !strings.Contains(got.Listener.Refusal, "max_concurrent of 1") {
		t.Errorf("the capped tier's report says its purchase was refused for %q, want its own cap",
			got.Listener.Refusal)
	}

	// AND GITHUB'S DEMAND IS PUBLISHED WHATEVER THE ORDER MADE OF IT: three
	// assigned, one started, so a drain can say two are waiting though the
	// tier holds no place in line (#140).
	if got.Listener.Unstarted == nil || *got.Listener.Unstarted != 2 {
		t.Errorf("the capped tier publishes %v unstarted jobs, want the 2 it could not buy for",
			got.Listener.Unstarted)
	}
}

// AN OFFER DECLINED PAST THE ESCROW ALREADY HELD SAYS WHY. One lease is held
// before two offers arrive and the allocator has no room for the second, so
// the refill buys nothing while the tier holds some escrow: the second offer's
// decline must still carry the allocator's reason.
func TestAnOfferDeclinedPastHeldEscrowSaysWhy(t *testing.T) {
	t.Parallel()

	_, lines, listeners := loggedListeners(t, []config.Tier{tierOf("a-work", 4)}, 4, config.AdmissionFair)
	l := listeners[0]

	if err := l.refillEscrow(t.Context()); err != nil {
		t.Fatalf("stage the one lease the ceiling allows: %v", err)
	}

	if err := l.handle(t.Context(), &Message{MessageID: 1, Available: []dispatch.Job{
		{RequestID: 11, RunID: 101}, {RequestID: 12, RunID: 102},
	}}); err != nil {
		t.Fatalf("handle two offers: %v", err)
	}

	declines := lines.with(t, "declining an offer with no escrow to back it")
	if len(declines) != 1 {
		t.Fatalf("logged %d offer declines, want the one past the held lease: %v", len(declines), declines)
	}

	if reason := stringAttr(declines[0], "reason"); !strings.Contains(reason, "deployment ceiling") {
		t.Errorf("the decline's reason %q does not name the ceiling that refused the second lease", reason)
	}
}

// refusingLaunch is a node that starts nothing it is asked to.
type refusingLaunch struct{}

func (refusingLaunch) Launch(context.Context, *alloc.Lease, dispatch.Job) error {
	return errors.New("the host refused the guest")
}

func (refusingLaunch) Destroy(context.Context, int64) error { return nil }

// A LAUNCH THAT FAILED COVERS NO DEMAND (#140). The count a drain reads goes up
// when a lease is bought; a launch that then fails releases the lease without
// an error, and a count left at "met" would tell a drain the one assigned job
// was running while it waited at GitHub.
func TestAFailedLaunchLeavesItsJobCountedAsWaiting(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tierOf("a-work", 4)}

	a, err := alloc.New(openState(t), alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	registerHost(t, a)

	s := New(a, nil, tiers, "failed-launch-test", slog.New(slog.DiscardHandler),
		WithNodeRunner(refusingLaunch{}), WithAdmissionOrder(config.AdmissionFair))
	l := NewListener(a, tiers[0].Label, &fakeSession{}, s.listenerOpts(nil)...)

	// GitHub's statistics as last confirmed an hour ago: the count must carry
	// that time, not the moment the arithmetic ran.
	observed := time.Now().Add(-time.Hour).UTC()
	l.observedAt = observed

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	l.reportCapacity(t.Context(), nil, "")

	got, err := a.CapacityReport(t.Context(), "a-work")
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}

	if got.Listener.Unstarted == nil || *got.Listener.Unstarted != 1 {
		t.Errorf("after its one launch failed the tier publishes %v jobs unstarted, want the 1 still waiting",
			got.Listener.Unstarted)
	}

	// DATED BY GITHUB'S LAST WORD, so a reconciliation on cached statistics
	// cannot make a count from before a seal look like one taken after it.
	if want := observed.Format(time.RFC3339Nano); got.Listener.UnstartedAt != want {
		t.Errorf("the count is dated %q, want %q, when GitHub last confirmed the statistics",
			got.Listener.UnstartedAt, want)
	}

	// AND A RUNNER RETIRED AFTERWARDS IS COUNTED AGAIN: a count of none that
	// lost the runner covering its job is made a count of one.
	l.mu.Lock()
	l.waitingFor = 0
	l.mu.Unlock()

	l.recountDemand(t.Context(), 1)

	l.mu.Lock()
	recounted := l.waitingFor
	l.mu.Unlock()

	if recounted != 1 {
		t.Errorf("a recount with no runner for the one assigned job says %d waiting, want 1", recounted)
	}
}

// ONLY A POLL SENT WITH THE ADVERTISEMENT WITHDRAWN DATES THE COUNT (#140). A
// listener of an open deployment polls advertising its ceiling, and GitHub may
// assign against that advertisement after the poll returns empty, so its count
// stays undated, which a drain reads as from before any seal. Under a seal it
// advertises only committed work, and an exchange that returns empty dates the
// count with when it did. A delivery changes what GitHub has assigned, so one
// whose statistics are not adopted leaves the count undated however many empty
// exchanges follow it; one whose statistics are adopted is dated by the next.
func TestOnlyAWithdrawnPollDatesTheCount(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, sealed bool, first *Message) (alloc.ListenerCapacity, time.Time) {
		t.Helper()

		tiers := []config.Tier{tierOf("a-work", 4)}

		db := openState(t)

		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)
		if err != nil {
			t.Fatal(err)
		}

		registerHost(t, a)

		var sealedAt time.Time

		if sealed {
			sealedAt = time.Now()

			if _, err := db.Seal(t.Context(), state.SealRequest{Provenance: state.ProvenanceOperator, Actor: "ops"}); err != nil {
				t.Fatalf("Seal: %v", err)
			}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		var polls atomic.Int32

		session := &fakeSession{stats: &Statistics{}, onPoll: func(int) {
			if polls.Add(1) >= 4 {
				cancel()
			}
		}, onGet: func() (*Message, error) {
			if first != nil && polls.Load() == 1 {
				return first, nil
			}

			return nil, ErrNoMessage
		}}

		l := NewListener(a, tiers[0].Label, session, WithRunner(&launchLog{}),
			WithLogger(slog.New(slog.DiscardHandler)))

		if err := l.Run(ctx); err != nil && ctx.Err() == nil {
			t.Fatalf("Run: %v", err)
		}

		if polls.Load() < 4 {
			t.Fatalf("the listener stopped after %d polls, before the case played out", polls.Load())
		}

		got, err := a.CapacityReport(t.Context(), tiers[0].Label)
		if err != nil {
			t.Fatalf("CapacityReport: %v", err)
		}

		return got.Listener, sealedAt
	}

	open, _ := run(t, false, nil)
	if open.Unstarted == nil || *open.Unstarted != 0 {
		t.Errorf("an open listener published %v unstarted jobs, want a counted none", open.Unstarted)
	}

	if open.UnstartedAt != "" {
		t.Errorf("an open listener's count is dated %q; polls advertising its ceiling vouch for nothing",
			open.UnstartedAt)
	}

	datedAfter := func(t *testing.T, name string, got alloc.ListenerCapacity, sealedAt time.Time) {
		t.Helper()

		counted, err := time.Parse(time.RFC3339Nano, got.UnstartedAt)
		if err != nil || counted.Before(sealedAt) {
			t.Errorf("%s: the count is dated %q (%v), want a time after the seal at %s",
				name, got.UnstartedAt, err, sealedAt.UTC())
		}
	}

	closed, sealedAt := run(t, true, nil)
	datedAfter(t, "a sealed listener", closed, sealedAt)

	// AN ASSIGNMENT DELIVERED WITHOUT STATISTICS: the zero in hand predates it,
	// and the sealed listener declines it, so the job still waits at GitHub.
	blind, _ := run(t, true, &Message{MessageID: 1, Assigned: []dispatch.Job{{JobID: "J-pre-seal"}}})
	if blind.UnstartedAt != "" || blind.Unstarted == nil || *blind.Unstarted != 0 {
		t.Errorf("after an assignment delivered without statistics the count is %v dated %q, want the "+
			"stale none undated", blind.Unstarted, blind.UnstartedAt)
	}

	counted, sealedAt := run(t, true, directlyAssigned(1, "J-pre-seal", 1))
	datedAfter(t, "a delivery whose statistics were adopted", counted, sealedAt)

	if counted.Unstarted == nil || *counted.Unstarted != 1 {
		t.Errorf("the adopted statistics count %v waiting, want the one assignment the seal declined",
			counted.Unstarted)
	}
}

// THE STATUS REPORT NAMES WHO HOLDS THE LINE. A tier waiting behind another is
// published with that tier's label, asked of the queue when the report is
// written, so `billet status` can say which waiter holds it.
func TestTheReportNamesTheWaiterThatHoldsTheLine(t *testing.T) {
	t.Parallel()

	// A third tier, which can grow once the small tier's jobs end and so waits
	// in line behind the large one; the small tier, at the most the ceiling
	// lets it hold, never waits at all.
	a, _, listeners := loggedListeners(t, append(contenders(), tierOf("c-medium", 4)), 8,
		config.AdmissionFair)
	small, large, medium := listeners[0], listeners[1], listeners[2]

	if err := small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	if err := large.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("large tier reconcile: %v", err)
	}

	if err := medium.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("medium tier reconcile: %v", err)
	}

	medium.reportCapacity(t.Context(), nil, "")
	large.reportCapacity(t.Context(), nil, "")

	behind, err := a.CapacityReport(t.Context(), "c-medium")
	if err != nil {
		t.Fatalf("read the medium tier's report: %v", err)
	}

	if behind.Listener.WaitingSince == "" {
		t.Fatalf("the medium tier is not waiting, so this case cannot show who holds it: %+v", behind.Listener)
	}

	if behind.Listener.HeldBy != "b-large" || behind.Listener.HeldBySince == "" {
		t.Errorf("the medium tier's report says held by %q since %q, want the large tier and when it began waiting",
			behind.Listener.HeldBy, behind.Listener.HeldBySince)
	}

	head, err := a.CapacityReport(t.Context(), "b-large")
	if err != nil {
		t.Fatalf("read the large tier's report: %v", err)
	}

	if head.Listener.HeldBy != "" {
		t.Errorf("the waiter at the head of the line reports being held by %q", head.Listener.HeldBy)
	}

	if !strings.Contains(head.Listener.Refusal, "deployment ceiling") {
		t.Errorf("the head's report says its last purchase was refused for %q, want the ceiling",
			head.Listener.Refusal)
	}
}

// A TIER NO HOST CAN PLACE PUBLISHES A HOST SHORTAGE, though it never waits in line and
// so publishes no Waiting, and so does one whose hosts are full; a tier refused at its own
// cap does not, because more hosts would not buy it anything, and neither does a tier
// whose work has gone, whatever refusal it last kept (ADR-030: the pool's demand).
func TestATierNoHostCanPlacePublishesAHostShortage(t *testing.T) {
	t.Parallel()

	arm := tierOf("a-arm", 4)
	arm.Arch = config.ArchARM64 // the registered hosts report no architecture
	capped := tierOf("b-capped", 4)
	capped.MaxConcurrent = 1
	capped.Arch = config.ArchX64
	full := tierOf("c-full", 4)
	full.Arch = config.ArchX64

	a, _, listeners := loggedListeners(t, []config.Tier{arm, capped, full}, 64, config.AdmissionFair)
	// ONE LEASE FILLS THE x64 HOST, so the capped tier is at its cap and its hosts are
	// full at once: only the cap says more hosts would not have bought it anything.
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "x64-host", Provider: config.ProviderFirecracker, VCPU: capped.VCPU, Memory: 64 * config.GiB,
		Architectures: []config.Arch{config.ArchX64},
	}); err != nil {
		t.Fatalf("register an x64 host: %v", err)
	}
	for _, l := range listeners {
		if err := l.reconcilePool(t.Context(), 3); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		l.reportCapacity(t.Context(), nil, "")
	}

	got, err := a.CapacityReport(t.Context(), "a-arm")
	if err != nil {
		t.Fatalf("read the arm tier's report: %v", err)
	}
	if !got.Listener.HostShortage || got.Listener.Waiting != 0 {
		t.Errorf("a tier no host can place: shortage %t, waiting %d (%+v); want a shortage and no wait in line",
			got.Listener.HostShortage, got.Listener.Waiting, got.Listener)
	}
	if !strings.Contains(got.Listener.Refusal, "no live host can place its shape") {
		t.Errorf("the arm tier's refusal is %q, want no host", got.Listener.Refusal)
	}

	got, err = a.CapacityReport(t.Context(), "b-capped")
	if err != nil {
		t.Fatalf("read the capped tier's report: %v", err)
	}
	if got.Listener.HostShortage {
		t.Errorf("a tier at its own cap published a host shortage: %+v", got.Listener)
	}
	for _, want := range []string{"max_concurrent of 1", "no room on its hosts (x64-host)"} {
		if !strings.Contains(got.Listener.Refusal, want) {
			t.Errorf("the capped tier's refusal is %q, want %q in it", got.Listener.Refusal, want)
		}
	}

	got, err = a.CapacityReport(t.Context(), "c-full")
	if err != nil {
		t.Fatalf("read the full tier's report: %v", err)
	}
	if !got.Listener.HostShortage || !strings.Contains(got.Listener.Refusal, "no room on its hosts (x64-host)") {
		t.Errorf("a tier whose hosts are full: shortage %t, refusal %q; want a shortage for no room",
			got.Listener.HostShortage, got.Listener.Refusal)
	}

	// ITS COUNT MADE UNKNOWN, as a recovered session makes it, and then the tier
	// draining: the refusal it kept survives each, and neither is a shortage.
	fullTier := listeners[2]
	fullTier.undate()
	fullTier.reportCapacity(t.Context(), nil, "")
	if got, err = a.CapacityReport(t.Context(), "c-full"); err != nil || got.Listener.HostShortage {
		t.Errorf("a tier whose count is unknown: %+v, %v; want no shortage", got.Listener, err)
	}
	if err := fullTier.reconcilePool(t.Context(), 3); err != nil {
		t.Fatalf("recount: %v", err)
	}
	fullTier.reportCapacity(t.Context(), nil, "")
	if got, err = a.CapacityReport(t.Context(), "c-full"); err != nil || !got.Listener.HostShortage {
		t.Fatalf("a tier counted again: %+v, %v; want its shortage back", got.Listener, err)
	}
	fullTier.mu.Lock()
	fullTier.draining = true
	fullTier.mu.Unlock()
	fullTier.reportCapacity(t.Context(), nil, "")
	if got, err = a.CapacityReport(t.Context(), "c-full"); err != nil || got.Listener.HostShortage {
		t.Errorf("a draining tier: %+v, %v; want no shortage", got.Listener, err)
	}

	// THE ARM TIER'S WORK GOES: a count of none, under whatever refusal it last kept,
	// is no shortage. A reconcile to nothing clears the refusal itself today; the
	// count is held here with the refusal kept, which is the state the guard is for.
	arms := listeners[0]
	arms.mu.Lock()
	kept := arms.refused
	arms.mu.Unlock()
	if kept.room == nil || !kept.room.NoHost {
		t.Fatalf("the arm tier kept no host refusal to stage with: %+v", kept)
	}
	if err := arms.reconcilePool(t.Context(), 0); err != nil {
		t.Fatalf("reconcile to nothing: %v", err)
	}
	arms.mu.Lock()
	arms.refused = kept
	arms.mu.Unlock()
	arms.reportCapacity(t.Context(), nil, "")
	got, err = a.CapacityReport(t.Context(), "a-arm")
	if err != nil {
		t.Fatalf("read the arm tier's report: %v", err)
	}
	if got.Listener.HostShortage {
		t.Errorf("a tier with no work waiting published a host shortage: %+v", got.Listener)
	}
}
