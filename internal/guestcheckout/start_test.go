package guestcheckout

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStarter is a starter a test scripts: the admission it answers, what each Admit was asked,
// and a start that waits until it is let go, saying when it began and how it ended.
type fakeStarter struct {
	why     string
	request string
	noStart bool
	// release, when set, holds each start until it is closed or the start's context ends.
	release chan struct{}
	began   chan struct{}
	ended   chan error

	mu       sync.Mutex
	restarts []bool
	deadline time.Time
}

func (f *fakeStarter) Admit(ctx context.Context, restart bool) Admission {
	f.mu.Lock()
	f.restarts = append(f.restarts, restart)
	f.mu.Unlock()

	if f.why != "" {
		return Admission{Why: f.why}
	}

	request := f.request
	if request == "" {
		request = strings.Repeat("ab", 16)
	}

	if f.noStart {
		return Admission{Request: request}
	}

	return Admission{Request: request, Start: func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); ok {
			f.mu.Lock()
			f.deadline = d
			f.mu.Unlock()
		}

		if f.began != nil {
			f.began <- struct{}{}
		}

		var err error

		if f.release != nil {
			select {
			case <-f.release:
			case <-ctx.Done():
				err = ctx.Err()
			}
		}

		if f.ended != nil {
			f.ended <- err
		}

		return err
	}}
}

func (f *fakeStarter) asked() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]bool(nil), f.restarts...)
}

// AN OWNER'S START IS ADMITTED OR REFUSED AS ITS STARTER JUDGES (#1462): admitted, it is answered
// Accepted under the request it is recorded by; refused, Unsettled for its reason; a reason
// outside the set, an admission with no start or no identity, and no starter at all are each
// answered for, never Accepted.
func TestAnOwnersStartIsAnsweredAsItsStarterJudges(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, request string
		starter       *fakeStarter
		nilStarter    bool
		want          Report
		restart       bool
	}{
		{"admitted", RequestStartAgent, &fakeStarter{}, false, Report{State: Accepted,
			Request: strings.Repeat("ab", 16)}, false},
		{"a restart admitted", RequestRestartAgent, &fakeStarter{}, false, Report{State: Accepted,
			Request: strings.Repeat("ab", 16)}, true},
		{"settling", RequestStartAgent, &fakeStarter{why: WhySettling}, false,
			Report{State: Unsettled, Why: WhySettling}, false},
		{"restarting", RequestStartAgent, &fakeStarter{why: WhyRestarting}, false,
			Report{State: Unsettled, Why: WhyRestarting}, false},
		{"running", RequestStartAgent, &fakeStarter{why: WhyRunning}, false,
			Report{State: Unsettled, Why: WhyRunning}, false},
		{"no agent", RequestRestartAgent, &fakeStarter{why: WhyNoAgent}, false,
			Report{State: Unsettled, Why: WhyNoAgent}, true},
		{"a reason outside the set", RequestStartAgent, &fakeStarter{why: WhyGit}, false,
			Report{State: Unsettled, Why: WhyAgent}, false},
		{"no start", RequestStartAgent, &fakeStarter{noStart: true}, false,
			Report{State: Unsettled, Why: WhyAgent}, false},
		{"no identity", RequestStartAgent, &fakeStarter{request: "not-one"}, false,
			Report{State: Unsettled, Why: WhyAgent}, false},
		{"no starter", RequestStartAgent, nil, true, Report{State: Unsettled, Why: WhyNoAgent}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}}
			if !tc.nilStarter {
				srv.Starter = tc.starter
			}

			conn, _ := serve(t, t.Context(), srv)

			if got := ask(t, conn, tc.request); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s answered %+v, want %+v", tc.request, got, tc.want)
			}

			srv.WaitStarts()

			if tc.nilStarter {
				return
			}

			if got := tc.starter.asked(); len(got) != 1 || got[0] != tc.restart {
				t.Fatalf("%s was admitted as restarts %v, want [%t]", tc.request, got, tc.restart)
			}
		})
	}
}

// ONE START AT A TIME: a second owner's start while one is carried out is refused as starting,
// and asks its starter nothing; once the first has ended the next is admitted. A REFUSED START
// HOLDS NOTHING: one refused leaves the next admitted.
func TestASecondOwnersStartIsRefusedWhileOneIsUnderWay(t *testing.T) {
	t.Parallel()

	starter := &fakeStarter{release: make(chan struct{}), began: make(chan struct{}, 1), ended: make(chan error, 1)}
	srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter}

	conn, _ := serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
		t.Fatalf("the first start answered %+v, want accepted", got)
	}

	<-starter.began

	conn, _ = serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestRestartAgent); got.State != Unsettled || got.Why != WhyStarting {
		t.Fatalf("a start beside one under way answered %+v, want unsettled, starting", got)
	}

	if got := starter.asked(); len(got) != 1 {
		t.Fatalf("a start refused as starting was admitted by its starter: %v", got)
	}

	close(starter.release)

	if err := <-starter.ended; err != nil {
		t.Fatalf("the first start ended %v", err)
	}

	srv.WaitStarts()

	refusing := &fakeStarter{why: WhyRunning}
	srv.Starter = refusing

	conn, _ = serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestStartAgent); got.Why != WhyRunning {
		t.Fatalf("a start after the first ended answered %+v, want its starter's refusal", got)
	}

	srv.Starter = &fakeStarter{}

	conn, _ = serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
		t.Fatalf("a start after a refused one answered %+v, want accepted", got)
	}

	srv.WaitStarts()
}

// AN ADMITTED START OUTLIVES ITS CONNECTION, bounded by AgentStartBound and the service's own
// life: the answer's connection ends at once, the start runs on, and the service's end ends it.
func TestAnAdmittedStartOutlivesItsConnectionWithinItsBound(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	starter := &fakeStarter{release: make(chan struct{}), began: make(chan struct{}, 1), ended: make(chan error, 1)}
	srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter}

	asked := time.Now()

	conn, done := serve(t, ctx, srv)
	if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
		t.Fatalf("the start answered %+v, want accepted", got)
	}

	if err := <-done; err != nil {
		t.Fatalf("the answer's exchange ended %v", err)
	}

	_ = conn.Close()

	<-starter.began

	starter.mu.Lock()
	deadline := starter.deadline
	starter.mu.Unlock()

	if deadline.Before(asked.Add(AgentStartBound)) || deadline.After(time.Now().Add(AgentStartBound)) {
		t.Fatalf("the start's deadline is %v, want AgentStartBound from its admission", deadline)
	}

	select {
	case err := <-starter.ended:
		t.Fatalf("the start ended (%v) with its connection, before the service did", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancel()

	if err := <-starter.ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("the service's end left its start %v, want it ended", err)
	}

	srv.WaitStarts()
}

// A REFUSED REMOVAL'S START AGAIN WAITS FOR AN OWNER'S START UNDER WAY, never beside it, and an
// owner's start is refused while a refused removal's runs.
func TestAResumeAgentWaitsForAnOwnersStart(t *testing.T) {
	t.Parallel()

	starter := &fakeStarter{release: make(chan struct{}), began: make(chan struct{}, 1), ended: make(chan error, 1)}
	agent := &fakeAgent{}
	srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter, Agent: agent}

	conn, _ := serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
		t.Fatalf("the owner's start answered %+v, want accepted", got)
	}

	<-starter.began

	resumed := make(chan Report, 1)

	go func() {
		conn, _ := serve(t, t.Context(), srv)
		resumed <- ask(t, conn, RequestResumeAgent)
	}()

	select {
	case got := <-resumed:
		t.Fatalf("resume-agent answered %+v while an owner's start ran", got)
	case <-time.After(100 * time.Millisecond):
	}

	if got := agent.acts(); got != "" {
		t.Fatalf("resume-agent asked the agent %q beside an owner's start", got)
	}

	close(starter.release)

	if got := <-resumed; got.State != Restarted {
		t.Fatalf("resume-agent after the owner's start answered %+v, want restarted", got)
	}

	srv.WaitStarts()
}

// AN ACCEPTED ANSWER NAMES ITS START, AND ONLY IT DOES: a start's identity read back, and one
// beside anything else, missing, or not 32 hexadecimal digits refused.
func TestAnAcceptedAnswerIsHeldToItsShape(t *testing.T) {
	t.Parallel()

	request := strings.Repeat("0f", 16)

	for _, good := range []Report{{State: Accepted, Request: request}, {State: Unsettled, Why: WhyStarting},
		{State: Unsettled, Why: WhySettling}, {State: Unsettled, Why: WhyRestarting},
		{State: Unsettled, Why: WhyRunning}} {
		line, err := Encode(good)
		if err != nil {
			t.Fatalf("encode %+v: %v", good, err)
		}

		if got, err := ReadReport(strings.NewReader(string(line))); err != nil || !reflect.DeepEqual(got, good) {
			t.Fatalf("%+v read back as %+v (%v)", good, got, err)
		}
	}

	for _, bad := range []Report{{State: Accepted}, {State: Accepted, Request: "0F" + request[2:]},
		{State: Accepted, Request: request + "0"}, {State: Restarted, Request: request},
		{State: Unsettled, Why: WhyRunning, Request: request}, {State: Accepted, Request: request, Why: WhyAgent},
		{State: Saved, Request: request}} {
		if err := bad.Check(); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%+v was accepted (%v)", bad, err)
		}
	}

	if _, err := ReadReport(strings.NewReader(`{"state":"accepted","request":"` + request + `","Request":"x"}` +
		"\n")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an answer naming its request twice, in two cases, was read (%v)", err)
	}
}
