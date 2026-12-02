package edge

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// inflight is the grants of bearer-authenticated requests still being served, by
// the id of what authenticated them (a token's grant, an application's key), so
// the watch can end what a revoked one is running: an attach stream, a long MCP
// call, a browser's CDP. A grant is dropped when its request ends.
type inflight struct {
	mu     sync.Mutex
	grants map[string]map[*webauth.Grant]struct{}
}

func (f *inflight) add(id string, g *webauth.Grant) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.grants == nil {
		f.grants = map[string]map[*webauth.Grant]struct{}{}
	}
	if f.grants[id] == nil {
		f.grants[id] = map[*webauth.Grant]struct{}{}
	}
	f.grants[id][g] = struct{}{}
}

func (f *inflight) remove(id string, g *webauth.Grant) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.grants[id], g)
	if len(f.grants[id]) == 0 {
		delete(f.grants, id)
	}
}

// endPerson ends every in-flight grant of one person's tokens.
func (f *inflight) endPerson(subjectID string) {
	f.mu.Lock()
	var held []*webauth.Grant
	for id, grants := range f.grants {
		for g := range grants {
			if g.Principal.SubjectID == subjectID {
				held = append(held, g)
				delete(grants, g)
			}
		}
		if len(grants) == 0 {
			delete(f.grants, id)
		}
	}
	f.mu.Unlock()

	for _, g := range held {
		g.End()
	}
}

// end ends every in-flight grant held under id.
func (f *inflight) end(id string) {
	f.mu.Lock()
	held := f.grants[id]
	delete(f.grants, id)
	f.mu.Unlock()

	for g := range held {
		g.End()
	}
}

// ids is the ids with a request in flight.
func (f *inflight) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, 0, len(f.grants))
	for id := range f.grants {
		out = append(out, id)
	}

	return out
}

// heldSource is one kind of bearer credential whose in-flight grants the watch
// ends: where it learns which ended, and how it reads one row again. Tokens
// (#517) and application keys (#1025) are each one, so a revocation of either
// reaches what it authorised by the same two reads.
type heldSource struct {
	// what names the credential in the watch's log.
	what string
	set  *inflight
	// endedSince is the ids ended after the cursor (since, after), oldest first, at
	// most limit.
	endedSince func(ctx context.Context, since time.Time, after string, limit int) ([]EndedSession, error)
	// standing reads a batch of ids' rows together at now (#1114): true for each
	// that stands, and an id that does not or names no row is false or absent; an
	// error is could-not-tell for the whole batch.
	standing func(ctx context.Context, ids []string, now time.Time) (map[string]bool, error)
}

// lookHeld reads the ids ended after the cursor, a page at a time, ending each
// one's in-flight requests, and answers where the next look starts, as look
// does for sessions.
func (s *Server) lookHeld(ctx context.Context, src heldSource, since time.Time, after string, now time.Time,
) (time.Time, string) {
	for range watchPages {
		ended, err := src.endedSince(ctx, since, after, watchBatch)
		if err != nil {
			s.opts.Log.Warn("the "+src.what+"s ended since the last look could not be read", "error", err)

			return since, after
		}

		for _, e := range ended {
			src.set.end(e.ID)
			since, after = e.EndedAt, e.ID
		}

		if len(ended) < watchBatch {
			return now.Add(-watchOverlap), ""
		}
	}

	return since, after
}

// reconcileHeld reads the row of each id in ids, those with a request in flight,
// size ids a statement, and ends those that no longer stand: an end committed
// later than the watch's overlap, or stamped by a clock further behind, is still
// seen. A read that fails ends nothing. It answers the ids its budget left unread,
// in the order it would have read them, then the ids whose own reads failed,
// which the next pass reads first, or nil when it read them all; and whether a
// batch of more than one id failed.
//
// ONE READ A BATCH, never one a row (#1114): a pass costs a read for every size
// ids in use, so its time, and the bound on ending a stream the look missed, do
// not grow a row at a time with how many are held. A BATCH THAT FAILS IS READ A ROW
// AT A TIME, within the tick, and so is everything after it, in this tick and the
// rest of the pass (tokenPass), as every pass was read before batches: a ledger
// that cannot answer a batch is read as it always was, for one batch's try. NOR
// IS A BATCH TRIED WITHOUT A ROW'S READ TO SPARE after it: with less of the budget
// left, its ids are read a row at a time. A ROW THAT RUNS PAST ITS OWN TWO SECONDS
// YIELDS, as one always did: the tick ends with the rows not yet read first and it
// after them, so one slow row never takes more than its own read from the rest. A
// row the ledger refuses at once is carried behind every other.
func (s *Server) reconcileHeld(ctx context.Context, src heldSource, now time.Time, ids []string, size int,
) ([]string, bool) {
	size = max(size, 1)
	var failed []string
	batchFailed := false
	// left is what the tick answers having read up to ids[next], with the row at
	// slow, if any, behind the rest.
	left := func(next int, slow []string) []string {
		return append(append(append([]string(nil), ids[next:]...), slow...), failed...)
	}
	// row reads one id; it answers whether the tick goes on.
	row := func(at int) bool {
		id := ids[at]
		standing, ranLong, err := s.readHeld(ctx, src, []string{id}, now)
		switch {
		case err != nil && (ranLong || ctx.Err() != nil):
			return false
		case err != nil:
			failed = append(failed, id)
		case !standing[id]:
			src.set.end(id)
		}

		return true
	}

	for start := 0; start < len(ids); start += size {
		if ctx.Err() != nil {
			return left(start, nil), batchFailed
		}
		batch := ids[start:min(start+size, len(ids))]

		if len(batch) > 1 && !batchFailed && spare(ctx) {
			standing, _, err := s.readHeld(ctx, src, batch, now)
			switch {
			case err != nil && ctx.Err() != nil:
				return left(start, nil), batchFailed
			case err == nil:
				for _, id := range batch {
					if !standing[id] {
						src.set.end(id)
					}
				}

				continue
			}
			batchFailed = true
			s.opts.Log.Warn("the "+src.what+"s in use could not be read together; reading them a row at a time",
				"count", len(batch), "error", err)
		}

		// A ROW AT A TIME: a batch of one, a batch with no row to spare after it, or
		// any batch once one failed.
		for at := start; at < start+len(batch); at++ {
			if ctx.Err() != nil {
				return left(at, nil), batchFailed
			}
			if !row(at) {
				if ctx.Err() != nil {
					return left(at, nil), batchFailed
				}
				s.opts.Log.Warn("a " + src.what + " in use took too long to read; the others go first")

				return append(append(append([]string(nil), ids[at+1:]...), ids[at]), failed...), batchFailed
			}
		}
	}

	// A ROW THE LEDGER REFUSED IS CARRIED, even when nothing else is left: the pass
	// is done only when every id in use was read.
	if len(failed) > 0 {
		s.opts.Log.Warn("some "+src.what+"s in use could not be read; they are read first next", "count",
			len(failed))

		return failed, batchFailed
	}

	return nil, batchFailed
}

// spare says ctx leaves a batch's read and a row's read after it; a context with
// no deadline always does.
func spare(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()

	return !ok || time.Until(deadline) >= 2*retryCallBudget
}

// readHeld is one read of ids' rows, within retryCallBudget, and whether it ran
// past that budget while ctx still stood.
func (s *Server) readHeld(ctx context.Context, src heldSource, ids []string, now time.Time,
) (map[string]bool, bool, error) {
	read, cancel := context.WithTimeout(ctx, retryCallBudget)
	defer cancel()

	standing, err := src.standing(read, ids, now)
	ranLong := err != nil && errors.Is(read.Err(), context.DeadlineExceeded) && ctx.Err() == nil

	return standing, ranLong, err
}

// heldPhase is one held source's watch: its ended-since cursor, and its
// reconciliation across the watch's ticks.
type heldPhase struct {
	since      time.Time
	after      string
	reconciled time.Time
	pass       tokenPass
}

// newHeldPhase is a phase that begins at start, the overlap behind it.
func newHeldPhase(start time.Time) heldPhase {
	return heldPhase{since: start.Add(-watchOverlap), reconciled: start}
}

// tick is one watch pass of a held source: nothing read while nothing is held,
// else the ended-since look, and a reconciliation every reconcileEvery or while
// one goes on.
func (s *Server) tick(ctx context.Context, src heldSource, p *heldPhase, now time.Time) {
	if len(src.set.ids()) == 0 {
		*p = heldPhase{since: now.Add(-watchOverlap), reconciled: p.reconciled}

		return
	}

	// A RECONCILIATION DUE IS KNOWN BEFORE THE LOOK, and the look then has half of what
	// is left of the phase (the tokens' retries may have spent some of it), the
	// reconciliation the rest: a look that keeps stalling would otherwise spend the
	// whole budget every pass, and the one check that does not depend on it would
	// never run. A pass with no reconciliation due gives the look all of it.
	// DUE BY THE CLOCK NOW, after whatever this phase spent before it, and counting
	// what is left of the phase: one that falls due before the phase ends has its
	// time kept too. So a held id's row is read every twenty to thirty seconds (the
	// interval less what is left of a phase), which bounds an end the look missed
	// by the interval itself and costs one read of a few rows.
	due := p.pass.underway() || s.opts.Now().Add(2*halfLeft(ctx)).Sub(p.reconciled) >= reconcileEvery
	look, endLook := ctx, context.CancelFunc(func() {})
	if due {
		look, endLook = context.WithTimeout(ctx, halfLeft(ctx))
	}
	p.since, p.after = s.lookHeld(look, src, p.since, p.after, now)
	endLook()

	// ONE THAT FELL DUE WHILE THE LOOK RAN is taken in this pass, with what is left,
	// rather than a pass later behind another look.
	if !due && s.opts.Now().Sub(p.reconciled) >= reconcileEvery {
		due = true
	}
	if due {
		ids := p.pass.next(src.set.ids(), s.opts.Now())
		size := s.heldBatch
		if p.pass.byRows {
			size = 1
		}
		left, batchFailed := s.reconcileHeld(ctx, src, now, ids, size)
		// A PASS IS RECONCILED AS OF WHEN IT BEGAN, never when it ended: an id read
		// at its start is read again an interval later, however long the rest took.
		began := p.pass.began
		p.pass.byRows = p.pass.byRows || batchFailed
		if p.pass.after(left) {
			p.reconciled = began
		}
	}
}

// halfLeft is half of what is left of ctx's deadline, half the phase's budget for
// a context with none.
func halfLeft(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return watchPhaseBudget / 2
	}

	return time.Until(deadline) / 2
}
