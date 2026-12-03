package guestcheckout

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAgent is an agent a test scripts: what each of its acts answers, and the order they
// were asked in.
type fakeAgent struct {
	endErr, syncErr, startErr error
	// endBlocks holds End until its context ends.
	endBlocks bool

	mu    sync.Mutex
	asked []string
}

func (f *fakeAgent) note(act string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, act)
}

func (f *fakeAgent) acts() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return strings.Join(f.asked, ",")
}

func (f *fakeAgent) End(ctx context.Context) error {
	f.note("end")

	if f.endBlocks {
		<-ctx.Done()

		return ctx.Err()
	}

	return f.endErr
}

func (f *fakeAgent) Sync(context.Context) error {
	f.note("sync")

	return f.syncErr
}

func (f *fakeAgent) Start(context.Context) error {
	f.note("start")

	return f.startErr
}

// A SETTLE ENDS THE AGENT, THEN SYNCS, and is Settled only when both were done (#1316): an
// agent that did not end still has its home synced, since what it wrote before counts, and
// is answered Unsettled for it; a sync that failed is Unsettled for that.
func TestASettleEndsTheAgentThenSyncsTheHome(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		agent *fakeAgent
		want  Report
		acts  string
	}{
		{"both done", &fakeAgent{}, Report{State: Settled}, "end,sync"},
		{"the agent did not end", &fakeAgent{endErr: errors.New("still running")},
			Report{State: Unsettled, Why: WhyAgent}, "end,sync"},
		{"the sync failed", &fakeAgent{syncErr: errors.New("EIO")}, Report{State: Unsettled, Why: WhySync},
			"end,sync"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
				Agent: tc.agent})

			if got := ask(t, conn, RequestSettle); got.State != tc.want.State || got.Why != tc.want.Why {
				t.Fatalf("a settle answered %+v, want %+v", got, tc.want)
			}

			if got := tc.agent.acts(); got != tc.acts {
				t.Fatalf("a settle asked the agent %q, want %q", got, tc.acts)
			}
		})
	}
}

// AN AGENT THAT DOES NOT END IS NOT WAITED FOR PAST ITS BOUND, and the home is synced after
// it all the same.
func TestASettleWaitsForTheAgentNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	agent := &fakeAgent{endBlocks: true}
	conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Agent: agent})

	if got := ask(t, conn, RequestSettle); got.State != Unsettled || got.Why != WhyAgent {
		t.Fatalf("a settle whose agent never ended answered %+v, want unsettled for the agent", got)
	}

	if got := agent.acts(); got != "end,sync" {
		t.Fatalf("a settle whose agent never ended asked %q, want its home synced after the bound", got)
	}
}

// A SYNC ENDS NOTHING, for a suspend that keeps the agent running; A RESUME-AGENT STARTS IT
// AGAIN; and each says what failed.
func TestASyncEndsNothingAndAResumeStartsTheAgent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, request string
		agent         *fakeAgent
		want          Report
		acts          string
	}{
		{"sync", RequestSync, &fakeAgent{}, Report{State: Synced}, "sync"},
		{"sync failed", RequestSync, &fakeAgent{syncErr: errors.New("EIO")}, Report{State: Unsettled, Why: WhySync},
			"sync"},
		{"resume", RequestResumeAgent, &fakeAgent{}, Report{State: Restarted}, "start"},
		{"resume failed", RequestResumeAgent, &fakeAgent{startErr: errors.New("failed")},
			Report{State: Unsettled, Why: WhyAgent}, "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}},
				Agent: tc.agent})

			if got := ask(t, conn, tc.request); got.State != tc.want.State || got.Why != tc.want.Why {
				t.Fatalf("%s answered %+v, want %+v", tc.request, got, tc.want)
			}

			if got := tc.agent.acts(); got != tc.acts {
				t.Fatalf("%s asked the agent %q, want %q", tc.request, got, tc.acts)
			}
		})
	}
}

// A SERVICE GIVEN NO AGENT SETTLES NOTHING, and says so.
func TestAServiceWithNoAgentIsUnsettled(t *testing.T) {
	t.Parallel()

	for _, request := range []string{RequestSettle, RequestSync, RequestResumeAgent} {
		conn, _ := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}})

		if got := ask(t, conn, request); got.State != Unsettled || got.Why != WhyNoAgent {
			t.Fatalf("%s with no agent answered %+v, want unsettled for no agent", request, got)
		}
	}
}

// THE NEW ANSWERS READ BACK, AND NOTHING NAMES THEM WRONGLY: a settled, synced or restarted
// answer names nothing, and an unsettled one names exactly one reason of its own set.
func TestASettlesAnswerIsHeldToItsShape(t *testing.T) {
	t.Parallel()

	for _, good := range []Report{{State: Settled}, {State: Synced}, {State: Restarted},
		{State: Unsettled, Why: WhyAgent}, {State: Unsettled, Why: WhySync}, {State: Unsettled, Why: WhyNoAgent}} {
		line, err := Encode(good)
		if err != nil {
			t.Fatalf("encode %+v: %v", good, err)
		}

		if got, err := ReadReport(strings.NewReader(string(line))); err != nil || got.State != good.State ||
			got.Why != good.Why {
			t.Fatalf("%+v read back as %+v (%v)", good, got, err)
		}
	}

	for _, bad := range []Report{{State: Settled, Why: WhyAgent}, {State: Synced, Uncommitted: []string{"a"}},
		{State: Restarted, Branch: "main"}, {State: Unsettled}, {State: Unsettled, Why: WhyGit}} {
		if err := bad.Check(); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%+v was accepted (%v)", bad, err)
		}
	}
}

// A SETTLE'S MARKER HOLDS UNTIL ITS DEADLINE, and one with none holds SettledFor past its
// writing; an absent one holds nothing.
func TestASettlesMarkerHoldsUntilItsDeadline(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()

	if _, held := SettledUntil(dir+"/absent", now); held {
		t.Fatal("an absent marker holds")
	}

	marker := dir + "/agent-settled"
	if err := os.WriteFile(marker, []byte(strconv.FormatInt(now.Add(time.Minute).Unix(), 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, held := SettledUntil(marker, now); !held {
		t.Fatal("a marker before its deadline does not hold")
	}

	if _, held := SettledUntil(marker, now.Add(2*time.Minute)); held {
		t.Fatal("a marker past its deadline holds")
	}

	if err := os.WriteFile(marker, []byte("not a time"), 0o644); err != nil {
		t.Fatal(err)
	}

	if until, held := SettledUntil(marker, time.Now()); !held || until.Before(time.Now().Add(SettledFor-time.Minute)) {
		t.Fatalf("a marker with no deadline holds until %s (%t), want SettledFor past its writing", until, held)
	}
}
