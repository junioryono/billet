package e2e

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/workspace"
)

// guestCheckout is a workspace guest's checkout as the real service's protocol serves it
// (#1039): what a report says, what a report under a freeze says, and every freeze and
// thaw.
type guestCheckout struct {
	mu sync.Mutex
	// report is what the checkout holds, and frozenReport what it holds once frozen, when
	// set: a write landed between the API's read and the removal's.
	report, frozenReport *guestcheckout.Report
	frozen, thawed       int
	holding              bool
}

func (g *guestCheckout) Report(context.Context) guestcheckout.Report {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.holding && g.frozenReport != nil {
		return *g.frozenReport
	}

	return *g.report
}

func (g *guestCheckout) Freeze() (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.frozen++
	g.holding = true

	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()

		g.thawed++
		g.holding = false
	}, nil
}

func (g *guestCheckout) set(rep guestcheckout.Report) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.report = &rep
}

func (g *guestCheckout) counts() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.frozen, g.thawed
}

// serveCheckout has the workspace's guest serve its checkout from g.
func (o *ownerStack) serveCheckout(t *testing.T, id string, g *guestCheckout) {
	t.Helper()

	// ONE SERVER FOR THE GUEST, as its service is: one freeze at a time across its
	// connections. Every exchange it answers is joined before the test ends.
	srv := &guestcheckout.Server{Checkout: g}

	var (
		mu        sync.Mutex
		stopped   bool
		answering sync.WaitGroup
	)

	// NOTHING IS ANSWERED ONCE THE TEST ENDS, and everything answered before it is joined:
	// an exchange registers under the same lock that stops new ones.
	t.Cleanup(func() {
		mu.Lock()
		stopped = true
		mu.Unlock()

		answering.Wait()
	})

	o.host.ServeGuest(id, guestcheckout.Port, func(conn net.Conn) {
		mu.Lock()
		if stopped {
			mu.Unlock()

			if err := conn.Close(); err != nil {
				return
			}

			return
		}

		answering.Add(1)
		mu.Unlock()

		// CLOSED BEFORE IT IS SAID DONE, so the join waits for the close too.
		defer answering.Done()
		defer conn.Close()

		// ITS ERROR IS THE ASKER'S CLOSE, which every exchange ends on: what the test
		// asserts is what g counted.
		if err := srv.Answer(t.Context(), conn); err != nil {
			return
		}
	})
}

// A REMOVAL IS REFUSED NAMING WHAT ITS GUEST REPORTS, GOES AHEAD ONCE THE WORK IS PUSHED,
// AND IS BOUND TO THE CHECKOUT IT READ (#1039): through the real edge, relay, wire, node and
// controller, the removal without discard is refused naming an uncommitted file and an
// unpushed commit, carried out under a freeze once both are pushed, refused when the guest
// serves no checkout, and refused when it is carried out if the checkout changed after the
// read, the workspace left running.
func TestARemovalIsBoundToTheCheckoutItsGuestReports(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	_, _, env := o.signedInCLI(t)

	newWorkspace := func(name string) api.WorkspaceResponse {
		printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", name, "--wait", "--timeout", "2m",
			"--json")
		if err != nil {
			t.Fatalf("ws new %s: %v\n%s", name, err, printed)
		}

		var created api.WorkspaceResponse
		if err := json.Unmarshal([]byte(printed), &created); err != nil ||
			created.State != string(workspace.StateRunning) {
			t.Fatalf("ws new printed %s", printed)
		}

		return created
	}

	// REFUSED, NAMING WHAT IS NOWHERE ELSE AS THE GUEST REPORTS IT.
	pushed := newWorkspace("pushed-later")
	g := &guestCheckout{}
	g.set(guestcheckout.Report{State: guestcheckout.Unsaved, Uncommitted: []string{"notes.txt"},
		Unpushed: []string{"abc1234 work in progress"}})
	o.serveCheckout(t, pushed.ID, g)

	printed, err := wsRun(t, env, "rm", pushed.ID)
	if err == nil || !strings.Contains(err.Error(), `notes.txt`) ||
		!strings.Contains(err.Error(), `abc1234 work in progress`) ||
		!strings.Contains(err.Error(), "As its guest reports it") {
		t.Fatalf("ws rm of a checkout holding work: %v\n%s", err, printed)
	}

	if row := workspaceIn(t, o.stack, pushed.ID); row.State != workspace.StateRunning || row.Request != "" {
		t.Fatalf("a refused removal left the workspace %s with request %q", row.State, row.Request)
	}

	if frozen, _ := g.counts(); frozen != 0 {
		t.Fatalf("the API's read froze the checkout %d times", frozen)
	}

	// REMOVED ONCE IT IS PUSHED: the read is asked again under a freeze, and the VMM is
	// stopped while it holds.
	g.set(guestcheckout.Report{State: guestcheckout.Saved})

	if printed, err := wsRun(t, env, "rm", pushed.ID, "--wait", "--timeout", "2m"); err != nil ||
		!strings.Contains(printed, "destroyed") {
		t.Fatalf("ws rm of a pushed checkout: %v\n%s", err, printed)
	}

	// THE THAW FOLLOWS THE CONNECTION'S CLOSE, which the guest sees on its own time.
	waitUntil(t, "the removal's freeze let go", func() bool {
		frozen, thawed := g.counts()

		return frozen == 1 && thawed == 1
	})

	// REFUSED WHEN THE GUEST DOES NOT ANSWER.
	silent := newWorkspace("silent")

	if printed, err := wsRun(t, env, "rm", silent.ID); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("ws rm of a guest that serves no checkout: %v\n%s", err, printed)
	}

	// REFUSED WHEN IT IS CARRIED OUT, IF A WRITE LANDED AFTER THE READ: the workspace runs on
	// with its refusal said, and discard removes it.
	raced := newWorkspace("raced")
	r := &guestCheckout{frozenReport: &guestcheckout.Report{State: guestcheckout.Unsaved,
		Uncommitted: []string{"written-after.txt"}}}
	r.set(guestcheckout.Report{State: guestcheckout.Saved})
	o.serveCheckout(t, raced.ID, r)

	printed, err = wsRun(t, env, "rm", raced.ID, "--wait", "--timeout", "2m")
	if err == nil || !strings.Contains(err.Error(), "was not removed") {
		t.Fatalf("ws rm of a checkout written to after its read: %v\n%s", err, printed)
	}

	row := workspaceIn(t, o.stack, raced.ID)
	if row.State != workspace.StateRunning || row.Request != "" || row.RemovalRefusal != workspace.RemovalUnsaved {
		t.Fatalf("a removal refused when carried out left %s, request %q, refusal %q", row.State, row.Request,
			row.RemovalRefusal)
	}

	waitUntil(t, "the refused removal's freeze let go", func() bool {
		frozen, thawed := r.counts()

		return frozen == 1 && thawed == 1
	})

	if printed, err := wsRun(t, env, "rm", raced.ID, "--discard", "--wait", "--timeout", "2m"); err != nil ||
		!strings.Contains(printed, "destroyed") {
		t.Fatalf("ws rm --discard after a refusal: %v\n%s", err, printed)
	}
}
