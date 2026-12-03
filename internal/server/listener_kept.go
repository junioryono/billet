package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/dispatch"
)

// KeptAssignmentUrgency is how long after billet received a direct assignment no runner
// has taken that its tier buys a runner for it ahead of the admission order (#950,
// ADR-048). GitHub cancels such an assignment five minutes after it made it
// (assignment-protocol.md U4), a runner must register before then to be given it
// (U9), and GitHub took a median 37 s and a p90 of 121 s from a runner's registration
// to giving it a job on the reference deployment's week to 2026-11-30, behind a
// launch of 30 to 65 s on a busy node (#708). Two minutes leaves three for the
// purchase, the launch and the pairing.
const KeptAssignmentUrgency = 2 * time.Minute

// keptBook is what the listener knows of its tier's kept assignments: the ledger's
// rows (migration 108), the first received first, and the timer that wakes the loop
// when the next of them turns urgent.
//
// THE POLL GOROUTINE'S ALONE: handle and reconcilePool are the only readers and
// writers, and both run only there, so it takes no lock. The timer's callback only
// wakes the loop.
type keptBook struct {
	// loaded says rows hold the ledger's; until it does, nothing is urgent, which
	// costs a turn out of order and never a purchase too many.
	loaded bool
	rows   []alloc.KeptAssignment
	// answeredAt is when the poll that delivered the message being handled returned,
	// which a kept assignment is dated by; zero outside Run, where the clock dates it.
	answeredAt time.Time
	// wake and wakeAt are the armed timer and when it fires.
	wake   *time.Timer
	wakeAt time.Time
	// coverReads counts the ledger reads of what covers the rows, which a tier keeping
	// none makes none of.
	coverReads int
}

// keptCover is what a tier's runners and GitHub's count say of its kept assignments,
// read once a reconciliation: active is every runner GitHub can route a job to,
// claimed those of them busy with a job or being retired, so the rest take the oldest
// assignments waiting, busy those running a job, and desired is GitHub's count of what
// the tier is assigned, running included. known says the runners could be read; a
// cover that could not be read makes nothing urgent and tells the order this tier's
// debt is unknown.
type keptCover struct {
	known                          bool
	active, claimed, busy, desired int
}

// keptSet is the scale set this listener's kept assignments are keyed by: its target's
// GitHub path and its scale set's id (WithScaleSetID). A listener built with neither,
// as a test's is, keys them by the empty path and id zero.
func (l *Listener) keptSet() alloc.KeptSet {
	return alloc.KeptSet{Target: l.githubTarget, ScaleSetID: l.scaleSetID}
}

// readKeptCover reads what covers the tier's kept assignments against GitHub's count of
// what it is assigned, desired: unknown, and said, when it cannot be read.
//
// NOTHING KEPT, NOTHING READ: with the rows read and none of them, no runner can leave
// one uncovered, so the cover is known without asking the ledger. It is read up to
// three times a reconciliation, which runs before every poll, and a deployment on
// offers, or a tier whose assignments were all taken, keeps none (#950's replay suite
// ran 26 to 36% slower in the race suite while it read it regardless, 2026-12-02).
func (l *Listener) readKeptCover(ctx context.Context, desired int) keptCover {
	cover := keptCover{desired: desired}

	if l.kept.loaded && len(l.kept.rows) == 0 {
		cover.known = true

		return cover
	}

	l.kept.coverReads++

	read, err := l.alloc.KeptCover(ctx, l.tier)
	if err != nil {
		l.log.Warn("could not count what covers this tier's kept assignments; none buys out of turn "+
			"until it is counted", "tier", l.tier, "error", err)

		return cover
	}

	cover.known, cover.active, cover.claimed, cover.busy = true, read.Active, read.Claimed, read.Busy

	return cover
}

// refreshKept reads again what covers the tier's kept assignments and publishes the
// debt, after the runners that cover it may have changed since this pass published
// published. After a retirement may have happened (retired) it also arms the wake, and
// wakes the loop at once if more assignments are urgent and uncovered than the pass
// published, which no timer would, their two minutes past (Codex review, 2026-12-02).
// Only MORE: what the pass already published it already tried to buy for, and a wake
// for it would spin the loop on a refusal that persists.
func (l *Listener) refreshKept(ctx context.Context, published keptCover, retired bool) {
	cover := l.readKeptCover(ctx, published.desired)

	l.publishKept(cover)

	if !retired {
		return
	}

	l.armKeptWake(cover, l.clock())

	if l.urgentUncovered(cover) > l.urgentUncovered(published) {
		l.wakeLoop()
	}
}

// urgentUncovered counts the kept assignments cover leaves uncovered that are urgent
// now.
func (l *Listener) urgentUncovered(cover keptCover) int {
	now := l.clock()
	n := 0

	for _, r := range l.uncoveredKept(cover) {
		if now.Sub(r.ReceivedAt) >= KeptAssignmentUrgency {
			n++
		}
	}

	return n
}

// loadKept reads the tier's kept assignments once, which is how a restart or a promoted
// standby honours those an earlier process kept. A read that fails is said and tried
// again on the next use.
func (l *Listener) loadKept(ctx context.Context) {
	if l.kept.loaded || l.alloc == nil {
		return
	}

	rows, err := l.alloc.KeptAssignments(ctx, l.keptSet())
	if err != nil {
		l.log.Warn("could not read this tier's kept assignments; none buys out of turn until they "+
			"are read", "tier", l.tier, "error", err)

		return
	}

	l.kept.rows, l.kept.loaded = rows, true
}

// keepAssignments records the direct assignments of a message before it is
// acknowledged: billet owes each a runner from then, and GitHub takes none back.
// An assignment already kept keeps its first receipt.
//
// ONLY A DIRECT ASSIGNMENT, which arrives with runner request id 0: an offer's
// assignment is one billet acquired against escrow it already holds. A job id a
// record cannot carry is said and not kept, since a row only decides a turn, and a
// message refused for it would be redelivered and refused for ever.
func (l *Listener) keepAssignments(ctx context.Context, assigned []resolvedJob) error {
	if l.alloc == nil || len(assigned) == 0 {
		return nil
	}

	received := l.clock()
	if answered := l.kept.answeredAt; !answered.IsZero() && answered.Before(received) {
		received = answered
	}

	var kept []alloc.KeptAssignment

	for i := range assigned {
		entry := &assigned[i]
		if entry.protocolID != 0 || entry.job.RequestID >= 0 {
			continue
		}

		if err := alloc.ValidKeptJobID(entry.job.JobID); err != nil {
			l.log.Warn("not keeping an assignment whose job id a kept assignment cannot carry; it waits "+
				"its tier's turn", "tier", l.tier, "request", entry.job.RequestID, "error", err)

			continue
		}

		if slices.ContainsFunc(kept, func(k alloc.KeptAssignment) bool { return k.JobID == entry.job.JobID }) {
			continue
		}

		kept = append(kept, alloc.KeptAssignment{JobID: entry.job.JobID, RunID: entry.job.RunID,
			RequestID: entry.job.RequestID, ReceivedAt: received})
	}

	if len(kept) == 0 {
		return nil
	}

	if err := l.alloc.KeepAssignments(ctx, l.keptSet(), kept); err != nil {
		return err
	}

	if !l.kept.loaded {
		return nil
	}

	added := 0

	for _, k := range kept {
		if slices.ContainsFunc(l.kept.rows, func(r alloc.KeptAssignment) bool { return r.JobID == k.JobID }) {
			continue
		}

		l.kept.rows = append(l.kept.rows, k)
		added++
	}

	l.timings.keptAssignments(l.tier, added)

	return nil
}

// endKept ends the kept assignments a message's starts and completions name: a runner
// took each, or GitHub ended it. A completion with no runner is GitHub's cancellation
// of one no runner took, at its pickup deadline or by a person, and is said as such.
//
// ONLY WHAT IS KEPT, ONCE THE ROWS ARE READ: most starts and completions name a job
// whose row a start already ended, or one a runner took at once, and a write a message
// for nothing is the writer slot spent for nothing. Before the rows are read every id
// is asked, since a row may be there. AND NEVER ACROSS RUNS: an event naming another
// run than the one a row records is not that row's, whatever its job id says.
func (l *Listener) endKept(ctx context.Context, msg *Message) error {
	if l.alloc == nil {
		return nil
	}

	var ends []alloc.KeptEnd

	for _, group := range [][]dispatch.Job{msg.Started, msg.Completed} {
		for i := range group {
			// A NEGATIVE RUN IS NO RUN AT ALL, and names nothing: read as none, it would end
			// a row of any run (Codex review, 2026-12-02).
			end := alloc.KeptEnd{JobID: group[i].JobID, RunID: group[i].RunID}
			if end.RunID < 0 || slices.Contains(ends, end) || alloc.ValidKeptJobID(end.JobID) != nil {
				continue
			}

			if l.kept.loaded && !slices.ContainsFunc(l.kept.rows, func(r alloc.KeptAssignment) bool {
				return endsKept(end, r)
			}) {
				continue
			}

			ends = append(ends, end)
		}
	}

	if len(ends) == 0 {
		return nil
	}

	if _, err := l.alloc.EndKeptAssignments(ctx, l.keptSet(), ends); err != nil {
		return err
	}

	ended := func(r alloc.KeptAssignment) bool {
		return slices.ContainsFunc(ends, func(end alloc.KeptEnd) bool { return endsKept(end, r) })
	}

	now := l.clock()

	counted := map[string]bool{}

	for i := range msg.Completed {
		job := &msg.Completed[i]
		if job.RunnerName != "" || job.RunnerID != 0 || job.RunID < 0 ||
			!strings.EqualFold(job.Result, resultCanceled) {
			continue
		}

		// THE ROW THIS CANCELLATION NAMES, each once.
		at := slices.IndexFunc(l.kept.rows, func(r alloc.KeptAssignment) bool {
			return !counted[r.JobID] && endsKept(alloc.KeptEnd{JobID: job.JobID, RunID: job.RunID}, r)
		})
		if at < 0 {
			continue
		}

		// AND NOT ONE A START IN THE SAME MESSAGE NAMES: a runner took it, and its pickup
		// was not missed; a start of another run names another row (Codex review,
		// 2026-12-02).
		if slices.ContainsFunc(msg.Started, func(s dispatch.Job) bool {
			return s.RunID >= 0 && endsKept(alloc.KeptEnd{JobID: s.JobID, RunID: s.RunID}, l.kept.rows[at])
		}) {
			continue
		}

		counted[l.kept.rows[at].JobID] = true

		l.timings.keptCancelled(l.tier)
		l.log.Info("GitHub cancelled a kept assignment no runner took; it assigns the job again",
			"tier", l.tier, "job", job.JobID, "run", job.RunID,
			"kept_for", now.Sub(l.kept.rows[at].ReceivedAt).Round(time.Second))
	}

	l.kept.rows = slices.DeleteFunc(l.kept.rows, ended)

	return nil
}

// endsKept says whether an end names a kept row: the same job id, and never another
// run, as the statement that ends it judges (EndKeptAssignments).
func endsKept(end alloc.KeptEnd, r alloc.KeptAssignment) bool {
	return end.JobID == r.JobID && (end.RunID == 0 || r.RunID == 0 || end.RunID == r.RunID)
}

// uncoveredKept is the kept assignments no runner of the tier will take, the oldest
// first.
//
// A RUNNER TAKES THE OLDEST ASSIGNMENT WAITING (U8, six of six), so each runner bound
// to no job yet, launching or idle, will take one of the oldest kept assignments, and
// the ones no runner will take are the rest. Counted against the kept rows alone,
// never against GitHub's count of what waits: a count running ahead of the rows (an
// assignment kept before migration 108, or one whose job id a row cannot carry) would
// otherwise leave one row uncovered however many runners were bought for it (Codex
// review, 2026-12-02). If an assignment billet never kept is older than the rows, a
// runner takes it instead and a kept one waits one more turn: the safe direction.
//
// AND ONLY AS MANY AS GITHUB'S COUNT SAYS WAIT, the newest of them: a row whose end
// billet never heard is beyond the count, and among the oldest, so it is left out
// rather than kept uncovered for ever. Left in, the runner bought for it took a real
// assignment, the row was uncovered again at the next pass, and its tier bought out of
// turn on every job while it had a backlog (Opus review, 2026-12-02).
func (l *Listener) uncoveredKept(cover keptCover) []alloc.KeptAssignment {
	if !cover.known || !l.kept.loaded {
		return nil
	}

	waiting := max(cover.desired-cover.busy, 0)
	rows := l.kept.rows[max(len(l.kept.rows)-waiting, 0):]
	covered := min(max(cover.active-cover.claimed, 0), len(rows))

	return rows[covered:]
}

// urgentKept is the oldest kept assignment no runner will take that has waited
// KeptAssignmentUrgency, and whether there is one.
func (l *Listener) urgentKept(cover keptCover) (alloc.KeptAssignment, bool) {
	uncovered := l.uncoveredKept(cover)
	if len(uncovered) == 0 || l.clock().Sub(uncovered[0].ReceivedAt) < KeptAssignmentUrgency {
		return alloc.KeptAssignment{}, false
	}

	return uncovered[0], true
}

// publishKept tells the admission order when this tier's oldest kept assignment no
// runner will take was received, which another tier's urgent one is weighed against;
// or that it cannot tell, which no other tier's urgent assignment goes past (Codex
// review, 2026-12-02): a tier whose rows or runners could not be read may owe the
// oldest debt of all.
func (l *Listener) publishKept(cover keptCover) {
	if !cover.known || !l.kept.loaded {
		l.order.keeps(l.tier, keptUnknown)

		return
	}

	var oldest time.Time
	if uncovered := l.uncoveredKept(cover); len(uncovered) > 0 {
		oldest = uncovered[0].ReceivedAt
	}

	l.order.keeps(l.tier, oldest)
}

// armKeptWake wakes the loop when the next kept assignment no runner will take turns
// urgent, so its purchase does not wait for the next poll. One that turned urgent since
// checked, the instant this reconciliation judged them, wakes it now: armed only for a
// time still ahead, it would have been lost (Codex review, 2026-12-02). One already
// urgent when checked wakes nothing, or a purchase the allocator refuses would wake the
// loop for ever. ON THE WALL CLOCK ONLY: a harness that steers the listener's clock
// wakes the listener itself.
func (l *Listener) armKeptWake(cover keptCover, checked time.Time) {
	if l.now != nil {
		return
	}

	var next time.Time

	for _, r := range l.uncoveredKept(cover) {
		due := r.ReceivedAt.Add(KeptAssignmentUrgency)
		if due.After(checked) && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}

	if next.IsZero() {
		return
	}

	if l.kept.wake != nil && l.kept.wakeAt.After(time.Now()) && !l.kept.wakeAt.After(next) {
		return
	}

	l.stopKeptWake()
	l.kept.wake, l.kept.wakeAt = time.AfterFunc(time.Until(next), l.wakeLoop), next
}

// stopKeptWake stops the timer armKeptWake armed.
func (l *Listener) stopKeptWake() {
	if l.kept.wake != nil {
		l.kept.wake.Stop()
		l.kept.wake = nil
	}
}
