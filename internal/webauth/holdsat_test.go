package webauth

import (
	"context"
	"testing"
	"time"
)

// A GRANT HOLDS AT A TIME ONLY BEFORE ITS DEADLINE, its own expiry or the earlier end of
// what it was made under, whatever its timer has yet to say; and never once it ended.
func TestAGrantHoldsAtATimeOnlyBeforeItsDeadline(t *testing.T) {
	t.Parallel()

	now := time.Now()
	expires := now.Add(time.Hour)

	g := NewGrant(t.Context(), Principal{Kind: KindGitHub}, Scope{}, expires)
	t.Cleanup(g.End)

	if !g.HoldsAt(now) || !g.HoldsAt(expires.Add(-time.Second)) {
		t.Error("a grant does not hold before its expiry")
	}

	if g.HoldsAt(expires) || g.HoldsAt(expires.Add(time.Second)) {
		t.Error("a grant holds at or past its expiry")
	}

	if !g.Holds() {
		t.Fatal("the grant ended; the times above were judged by its timer, not the clock")
	}

	// AN EARLIER END OF WHAT IT WAS MADE UNDER is its deadline too.
	parentEnds := now.Add(time.Minute)

	parent, cancel := context.WithDeadline(t.Context(), parentEnds)
	defer cancel()

	under := NewGrant(parent, Principal{Kind: KindGitHub}, Scope{}, expires)
	t.Cleanup(under.End)

	if under.HoldsAt(parentEnds) || !under.HoldsAt(parentEnds.Add(-time.Second)) {
		t.Error("a grant made under an earlier end does not take that end as its deadline")
	}

	g.End()

	if g.HoldsAt(now) {
		t.Error("an ended grant holds")
	}
}
