package guestcheckout

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeWorkloads records what a suspend and a wake ask of the workloads in the same log as
// its agent, so a test reads the order across both.
type fakeWorkloads struct {
	log                            *fakeAgent
	freezeErr, thawErr, unmountErr error
	clockErr, remountErr           error
	clock                          time.Time
}

func (f *fakeWorkloads) Freeze(context.Context) error {
	f.log.note("freeze")

	return f.freezeErr
}

func (f *fakeWorkloads) Thaw(context.Context) error {
	f.log.note("thaw")

	return f.thawErr
}

func (f *fakeWorkloads) UnmountHome(context.Context) error {
	f.log.note("unmount")

	return f.unmountErr
}

func (f *fakeWorkloads) RemountHome(context.Context) error {
	f.log.note("remount")

	return f.remountErr
}

func (f *fakeWorkloads) SetClock(t time.Time) error {
	f.log.note("clock")
	f.clock = t

	return f.clockErr
}

// guestNow is the guest's clock in a wake's test: the node's time a wake carries is set
// apart from it by exactly what a case says, whatever the machine running it is doing.
var guestNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// A SUSPEND ENDS THE AGENT, FREEZES THE APPLICATIONS, SYNCS AND UNMOUNTS THE HOME, in that
// order, and is Suspended only once all four were done (#514, ADR-017). A refusal after the
// freeze and before the unmount thaws what it froze, so the workspace runs on; the agent's
// end, and a failed unmount's held applications, are the node's unsuspend to put back.
func TestASuspendFreezesBehindTheAgentAndUnmountsTheHomeLast(t *testing.T) {
	t.Parallel()

	failed := errors.New("failed")

	for _, tc := range []struct {
		name      string
		agent     *fakeAgent
		workloads fakeWorkloads
		want      Report
		acts      string
	}{
		{"all done", &fakeAgent{}, fakeWorkloads{}, Report{State: Suspended}, "end,freeze,sync,unmount"},
		{"the agent did not end", &fakeAgent{endErr: failed}, fakeWorkloads{},
			Report{State: Unsettled, Why: WhyAgent}, "end"},
		{"the applications were not frozen", &fakeAgent{}, fakeWorkloads{freezeErr: failed},
			Report{State: Unsettled, Why: WhyApps}, "end,freeze,thaw"},
		{"the sync failed", &fakeAgent{syncErr: failed}, fakeWorkloads{},
			Report{State: Unsettled, Why: WhySync}, "end,freeze,sync,thaw"},
		// AN UNMOUNT THAT FAILED MAY HAVE DETACHED THE HOME, so nothing is thawed onto the bare
		// directory: the node's unsuspend mounts it again first.
		{"the home is held", &fakeAgent{}, fakeWorkloads{unmountErr: failed},
			Report{State: Unsettled, Why: WhyHome}, "end,freeze,sync,unmount"},
		{"a refusal's thaw failed", &fakeAgent{syncErr: failed}, fakeWorkloads{thawErr: failed},
			Report{State: Unsettled, Why: WhyApps}, "end,freeze,sync,thaw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := tc.workloads
			w.log = tc.agent

			conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
				Agent: tc.agent, Workloads: &w})

			if got := ask(t, conn, RequestSuspend); got.State != tc.want.State || got.Why != tc.want.Why {
				t.Fatalf("a suspend answered %+v, want %+v", got, tc.want)
			}

			if got := tc.agent.acts(); got != tc.acts {
				t.Fatalf("a suspend asked %q, want %q", got, tc.acts)
			}
		})
	}
}

// A WAKE SETS THE CLOCK WHEN IT IS OFF, STARTS THE AGENT AND THAWS THE APPLICATIONS LAST,
// each only once the one before was done: a refusal leaves the applications held. A guest
// whose suspend found no agent starts none and is woken all the same.
func TestAWakeReleasesTheApplicationsOnlyOnceTheClockAndTheAgentAreBack(t *testing.T) {
	t.Parallel()

	failed := errors.New("failed")

	for _, tc := range []struct {
		name      string
		agent     *fakeAgent
		workloads fakeWorkloads
		offBy     time.Duration
		want      Report
		acts      string
	}{
		{"the clock right", &fakeAgent{}, fakeWorkloads{}, 0, Report{State: Woken}, "start,thaw"},
		{"the clock off", &fakeAgent{}, fakeWorkloads{}, time.Hour, Report{State: Woken}, "clock,start,thaw"},
		{"the guest's clock ahead", &fakeAgent{}, fakeWorkloads{}, -time.Hour, Report{State: Woken},
			"clock,start,thaw"},
		{"the clock within its tolerance", &fakeAgent{}, fakeWorkloads{}, WakeClockTolerance, Report{State: Woken},
			"start,thaw"},
		{"the clock not set", &fakeAgent{}, fakeWorkloads{clockErr: failed}, time.Hour,
			Report{State: Unsettled, Why: WhyClock}, "clock"},
		{"the agent did not start", &fakeAgent{startErr: failed}, fakeWorkloads{}, 0,
			Report{State: Unsettled, Why: WhyAgent}, "start"},
		{"no agent ran", &fakeAgent{startErr: ErrNotEnded}, fakeWorkloads{}, 0, Report{State: Woken}, "start,thaw"},
		{"the applications not thawed", &fakeAgent{}, fakeWorkloads{thawErr: failed}, 0,
			Report{State: Unsettled, Why: WhyApps}, "start,thaw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := tc.workloads
			w.log = tc.agent

			conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
				Agent: tc.agent, Workloads: &w, Clock: func() time.Time { return guestNow }})

			at := guestNow.Add(tc.offBy)
			if got := ask(t, conn, RequestWake+" "+strconv.FormatInt(at.UnixNano(), 10)); got.State != tc.want.State ||
				got.Why != tc.want.Why {
				t.Fatalf("a wake answered %+v, want %+v", got, tc.want)
			}

			if got := tc.agent.acts(); got != tc.acts {
				t.Fatalf("a wake asked %q, want %q", got, tc.acts)
			}

			if strings.HasPrefix(tc.acts, "clock") && !w.clock.Equal(time.Unix(0, at.UnixNano())) {
				t.Errorf("the clock was set to %s, want the node's %s", w.clock, at)
			}
		})
	}
}

// AN UNSUSPEND MOUNTS THE HOME AGAIN AFTER THE CLOCK AND BEFORE THE AGENT (#514): an
// aborted suspend's guest runs on the compute and the key it had, so the receiver's
// document mounts it; a home that will not mount leaves the applications held, and a wake,
// whose node pushes its new compute's home, never mounts the old one.
func TestAnUnsuspendMountsTheHomeBeforeTheAgentAndAWakeNever(t *testing.T) {
	t.Parallel()

	failed := errors.New("failed")

	for _, tc := range []struct {
		name      string
		request   string
		workloads fakeWorkloads
		offBy     time.Duration
		want      Report
		acts      string
	}{
		{"an unsuspend", RequestUnsuspend, fakeWorkloads{}, 0, Report{State: Woken}, "remount,start,thaw"},
		{"an unsuspend, the clock off", RequestUnsuspend, fakeWorkloads{}, time.Hour, Report{State: Woken},
			"clock,remount,start,thaw"},
		{"an unsuspend whose home does not mount", RequestUnsuspend, fakeWorkloads{remountErr: failed}, 0,
			Report{State: Unsettled, Why: WhyHome}, "remount"},
		{"a wake", RequestWake, fakeWorkloads{remountErr: failed}, 0, Report{State: Woken}, "start,thaw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			agent := &fakeAgent{}
			w := tc.workloads
			w.log = agent

			conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
				Agent: agent, Workloads: &w, Clock: func() time.Time { return guestNow }})

			at := guestNow.Add(tc.offBy)
			if got := ask(t, conn, tc.request+" "+strconv.FormatInt(at.UnixNano(), 10)); got.State != tc.want.State ||
				got.Why != tc.want.Why {
				t.Fatalf("%s answered %+v, want %+v", tc.request, got, tc.want)
			}

			if got := agent.acts(); got != tc.acts {
				t.Fatalf("%s asked %q, want %q", tc.request, got, tc.acts)
			}
		})
	}
}

// A WAKE CARRIES THE NODE'S TIME AND NOTHING ELSE, as an unsuspend does: anything else after
// the word is neither, and asks nothing of the agent, the home or the applications.
func TestAWakeWithoutAWholeTimeIsNoWake(t *testing.T) {
	t.Parallel()

	for _, line := range []string{"wake", "wake ", "wake abc", "wake 0", "wake -5", "wake 0123", "wake 12 34",
		"unsuspend", "unsuspend 0", "unsuspend 12 34", "unsuspend12"} {
		agent := &fakeAgent{}
		w := &fakeWorkloads{log: agent}

		conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
			Agent: agent, Workloads: w})

		if got := ask(t, conn, line); got.State != Unread || got.Why != WhyRequest {
			t.Errorf("%q answered %+v, want unread for the request", line, got)
		}

		if got := agent.acts(); got != "" {
			t.Errorf("%q asked %q of the guest", line, got)
		}
	}
}

// A GUEST WITH NO WORKLOADS SUSPENDS NOTHING AND WAKES NOTHING.
func TestAGuestWithNoWorkloadsSuspendsNothing(t *testing.T) {
	t.Parallel()

	agent := &fakeAgent{}

	for _, line := range []string{RequestSuspend, RequestWake + " 1764763200000000000",
		RequestUnsuspend + " 1764763200000000000"} {
		conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Agent: agent})

		if got := ask(t, conn, line); got.State != Unsettled || got.Why != WhyNoAgent {
			t.Fatalf("%q with no workloads answered %+v", line, got)
		}
	}

	if got := agent.acts(); got != "" {
		t.Fatalf("a guest with no workloads was asked %q", got)
	}
}
