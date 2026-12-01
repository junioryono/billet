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
	// stands reads one id's row at now: false with no error for a row that no longer
	// stands or does not exist, and an error for a read that could not tell.
	stands func(ctx context.Context, id string, now time.Time) (bool, error)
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
// and ends those that no longer stand: an end committed later than the watch's
// overlap, or stamped by a clock further behind, is still seen. A read that
// fails ends nothing. It answers the ids its budget left unread, which the next
// pass reads first, or nil when it read them all.
func (s *Server) reconcileHeld(ctx context.Context, src heldSource, now time.Time, ids []string) []string {
	for i, id := range ids {
		if ctx.Err() != nil {
			return ids[i:]
		}

		// EACH ROW BOUNDED, so one that keeps running long is moved behind the rows
		// not yet read rather than read first on every pass.
		row, cancel := context.WithTimeout(ctx, retryCallBudget)
		stands, err := src.stands(row, id, now)
		ranLong := err != nil && errors.Is(row.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if ranLong {
			// The rows not yet read go first next pass; a row left alone is not
			// carried, so it never stands between the pass and its end.
			s.opts.Log.Warn("a "+src.what+" in use took too long to read", src.what, id)
			if i+1 < len(ids) {
				return append(append([]string(nil), ids[i+1:]...), id)
			}

			continue
		}

		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ids[i:]
			}
			s.opts.Log.Warn("a "+src.what+" in use could not be read", src.what, id, "error", err)
		case !stands:
			src.set.end(id)
		}
	}

	return nil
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
		if p.pass.after(s.reconcileHeld(ctx, src, now, p.pass.next(src.set.ids()))) {
			p.reconciled = s.opts.Now()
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
