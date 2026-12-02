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
// ADR-045). GitHub cancels such an assignment five minutes after it made it
// (assignment-protocol.md U4), a runner must register before then to be given it
// (U9), and GitHub took a median 37 s and a p90 of 121 s from a runner's registration
// to giving it a job on the reference deployment's week to 2026-11-30, behind a
// launch of 30 to 65 s on a busy node (#708). Two minutes leaves three for the
// purchase, the launch and the pairing.
const KeptAssignmentUrgency = 2 * time.Minute

// keptBook is what the listener knows of its tier's kept assignments: the ledger's
// rows (migration 102), the first received first, and the timer that wakes the loop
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
	// wake and wakeAt are the armed timer and when it fires.
	wake   *time.Timer
	wakeAt time.Time
}

// loadKept reads the tier's kept assignments once, which is how a restart or a promoted
// standby honours those an earlier process kept. A read that fails is said and tried
// again on the next use.
func (l *Listener) loadKept(ctx context.Context) {
	if l.kept.loaded || l.alloc == nil {
		return
	}

	rows, err := l.alloc.KeptAssignments(ctx, l.tier)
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
// assignment is one billet acquired against escrow it already holds.
func (l *Listener) keepAssignments(ctx context.Context, assigned []resolvedJob) error {
	if l.alloc == nil || len(assigned) == 0 {
		return nil
	}

	now := l.clock()

	var kept []alloc.KeptAssignment

	for i := range assigned {
		entry := &assigned[i]
		if entry.protocolID != 0 || entry.job.JobID == "" || entry.job.RequestID >= 0 {
			continue
		}

		if slices.ContainsFunc(kept, func(k alloc.KeptAssignment) bool { return k.JobID == entry.job.JobID }) {
			continue
		}

		kept = append(kept, alloc.KeptAssignment{JobID: entry.job.JobID, RunID: entry.job.RunID,
			RequestID: entry.job.RequestID, ReceivedAt: now})
	}

	if len(kept) == 0 {
		return nil
	}

	if err := l.alloc.KeepAssignments(ctx, l.tier, kept); err != nil {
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
func (l *Listener) endKept(ctx context.Context, msg *Message) error {
	if l.alloc == nil {
		return nil
	}

	var ids []string

	// ONLY WHAT IS KEPT, ONCE THE ROWS ARE READ: most starts and completions name a job
	// whose row a start already ended, or one a runner took at once, and a write a
	// message for nothing is the writer slot spent for nothing. Before the rows are read
	// every id is asked, since a row may be there.
	for _, group := range [][]dispatch.Job{msg.Started, msg.Completed} {
		for i := range group {
			id := group[i].JobID
			if id == "" || slices.Contains(ids, id) {
				continue
			}

			if l.kept.loaded && !slices.ContainsFunc(l.kept.rows, func(r alloc.KeptAssignment) bool {
				return r.JobID == id
			}) {
				continue
			}

			ids = append(ids, id)
		}
	}

	if len(ids) == 0 {
		return nil
	}

	if _, err := l.alloc.EndKeptAssignments(ctx, l.tier, ids); err != nil {
		return err
	}

	now := l.clock()

	for i := range msg.Completed {
		job := &msg.Completed[i]
		if job.RunnerName != "" || job.RunnerID != 0 || !strings.EqualFold(job.Result, resultCanceled) {
			continue
		}

		at := slices.IndexFunc(l.kept.rows, func(r alloc.KeptAssignment) bool { return r.JobID == job.JobID })
		if at < 0 {
			continue
		}

		l.timings.keptCancelled(l.tier)
		l.log.Info("GitHub cancelled a kept assignment no runner took; it assigns the job again",
			"tier", l.tier, "job", job.JobID, "run", job.RunID,
			"kept_for", now.Sub(l.kept.rows[at].ReceivedAt).Round(time.Second))
	}

	l.kept.rows = slices.DeleteFunc(l.kept.rows, func(r alloc.KeptAssignment) bool {
		return slices.Contains(ids, r.JobID)
	})

	return nil
}

// urgentKept is how many kept assignments no runner will take have waited
// KeptAssignmentUrgency, given what GitHub's count wants (desired) and the runners
// the tier has for it (active).
//
// A RUNNER TAKES THE OLDEST ASSIGNMENT WAITING (U8, six of six), so the runners already
// there will take the oldest kept assignments, and the ones no runner will take are
// the newest: as many as GitHub's count says wait for one. So a stale row can only
// ever be among the oldest, counted as taken, and nothing here buys past the demand
// GitHub counts.
func (l *Listener) urgentKept(desired, active int) int {
	urgent := 0

	for _, r := range l.uncoveredKept(desired, active) {
		if l.clock().Sub(r.ReceivedAt) >= KeptAssignmentUrgency {
			urgent++
		}
	}

	return urgent
}

// uncoveredKept is the kept assignments no runner of the tier will take: the newest,
// as many as GitHub's count says wait for one.
func (l *Listener) uncoveredKept(desired, active int) []alloc.KeptAssignment {
	waiting := max(desired-active, 0)
	covered := max(len(l.kept.rows)-waiting, 0)

	return l.kept.rows[covered:]
}

// armKeptWake wakes the loop when the next kept assignment no runner will take turns
// urgent, so its purchase does not wait for the next poll. ON THE WALL CLOCK ONLY: a
// harness that steers the listener's clock wakes the listener itself.
func (l *Listener) armKeptWake(desired, active int) {
	if l.now != nil {
		return
	}

	var next time.Time

	for _, r := range l.uncoveredKept(desired, active) {
		due := r.ReceivedAt.Add(KeptAssignmentUrgency)
		if due.After(time.Now()) && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}

	if next.IsZero() || (l.kept.wake != nil && !l.kept.wakeAt.After(next) && l.kept.wakeAt.After(time.Now())) {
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
