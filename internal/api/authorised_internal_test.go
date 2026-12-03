package api

import (
	"context"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// A SHOW'S LAST CHECK JUDGES EACH DEADLINE BY THE CLOCK, the request's and the grant's,
// while neither has yet been ended by its timer, and each end on its own.
func TestStillAuthorisedJudgesEachDeadlineByTheClock(t *testing.T) {
	t.Parallel()

	now := time.Now()
	p := webauth.Principal{Kind: webauth.KindGitHub}

	g := webauth.NewGrant(t.Context(), p, webauth.Scope{}, now.Add(time.Hour))
	t.Cleanup(g.End)

	ctx, cancel := context.WithDeadline(t.Context(), now.Add(time.Minute))
	defer cancel()

	if !stillAuthorised(ctx, g, now) {
		t.Fatal("a live request and grant are not authorised")
	}

	// THE REQUEST'S DEADLINE BY THE CLOCK, its context not yet ended.
	if stillAuthorised(ctx, g, now.Add(time.Minute)) || ctx.Err() != nil {
		t.Errorf("a request past its deadline is authorised (its context's error %v)", ctx.Err())
	}

	// THE GRANT'S EXPIRY BY THE CLOCK, the grant not yet ended and the request with no deadline.
	if stillAuthorised(t.Context(), g, now.Add(time.Hour)) || !g.Holds() {
		t.Errorf("a grant past its expiry is authorised (it holds: %t)", g.Holds())
	}

	// EACH END ON ITS OWN.
	ended, endRequest := context.WithCancel(t.Context())
	endRequest()

	if stillAuthorised(ended, g, now) {
		t.Error("an ended request is authorised")
	}

	g.End()

	if stillAuthorised(t.Context(), g, now) {
		t.Error("an ended grant is authorised")
	}
}
