package guestcheckout

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeStarter is a starter a test scripts: the admission it answers, what each Admit was asked
// and the bound it was given, a start that waits until it is let go, saying when it began and how
// it ended, and whether its admission was abandoned.
type fakeStarter struct {
	why     string
	request string
	noStart bool
	// release, when set, holds each start until it is closed or the start's context ends; stubborn
	// holds it until release alone.
	release  chan struct{}
	stubborn bool
	began    chan struct{}
	ended    chan error

	mu            sync.Mutex
	restarts      []bool
	deadline      time.Time
	admitDeadline time.Time
	starts        int
	abandoned     int
}

func (f *fakeStarter) Admit(ctx context.Context, restart bool) Admission {
	f.mu.Lock()
	f.restarts = append(f.restarts, restart)
	f.admitDeadline, _ = ctx.Deadline()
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

	return Admission{Request: request, Abandon: func() {
		f.mu.Lock()
		f.abandoned++
		f.mu.Unlock()
	}, Start: func(ctx context.Context) error {
		f.mu.Lock()
		f.starts++
		f.deadline, _ = ctx.Deadline()
		f.mu.Unlock()

		if f.began != nil {
			f.began <- struct{}{}
		}

		var err error

		switch {
		case f.release != nil && f.stubborn:
			<-f.release
		case f.release != nil:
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

// counts is how many starts were carried out and abandoned.
func (f *fakeStarter) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.starts, f.abandoned
}

// AN OWNER'S START IS ADMITTED OR REFUSED AS ITS STARTER JUDGES (#1462): admitted, it is answered
// Accepted under the request it is recorded by and carried out after; refused, Unsettled for its
// reason; a reason outside the set, an admission with no start or no identity, and no starter at all
// are each answered for, never Accepted, and nothing is carried out. Its admission is bounded by
// what its asker waits for its answer.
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

			conn, done := serve(t, t.Context(), srv)
			asked := time.Now()

			if got := ask(t, conn, tc.request); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s answered %+v, want %+v", tc.request, got, tc.want)
			}

			if err := <-done; err != nil {
				t.Fatalf("the exchange ended %v", err)
			}

			srv.WaitStarts()

			if tc.nilStarter {
				return
			}

			if got := tc.starter.asked(); len(got) != 1 || got[0] != tc.restart {
				t.Fatalf("%s was admitted as restarts %v, want [%t]", tc.request, got, tc.restart)
			}

			// ITS ADMISSION WITHIN WHAT ITS ASKER WAITS FOR ITS ANSWER.
			tc.starter.mu.Lock()
			bound := tc.starter.admitDeadline
			tc.starter.mu.Unlock()

			if bound.IsZero() || bound.After(asked.Add(AnswerBound)) {
				t.Fatalf("the admission was bounded at %v, want within AnswerBound of its asking", bound)
			}

			if starts, abandoned := tc.starter.counts(); starts != map[bool]int{true: 1, false: 0}[tc.want.State == Accepted] ||
				abandoned != 0 {
				t.Fatalf("%d starts carried out and %d abandoned, want one only where accepted", starts, abandoned)
			}
		})
	}
}

// gatedWriter is a connection whose writes wait until its gate opens, then succeed or fail.
type gatedWriter struct {
	io.Reader

	gate chan struct{}
	fail bool
}

func (g gatedWriter) Write(p []byte) (int, error) {
	<-g.gate

	if g.fail {
		return 0, errors.New("the asker is gone")
	}

	return len(p), nil
}

// A START IS THE SERVER'S FROM ITS ADMISSION, before its acceptance is written: whoever waits for
// the server's starts while the answer is still being written waits for it too, carried out or
// abandoned, and nothing of it is launched before its answer is written.
func TestAStartIsTrackedFromItsAdmission(t *testing.T) {
	t.Parallel()

	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "carried out", true: "abandoned"}[fail], func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				starter := &fakeStarter{release: make(chan struct{})}
				srv := &Server{Starter: starter}
				gate := make(chan struct{})

				answered := make(chan error, 1)

				go func() {
					answered <- srv.Answer(t.Context(), gatedWriter{strings.NewReader(RequestStartAgent + "\n"), gate,
						fail})
				}()

				// ITS ANSWER HELD AT ITS WRITE, ITS ADMISSION MADE.
				synctest.Wait()

				waited := make(chan struct{})

				go func() {
					srv.WaitStarts()
					close(waited)
				}()

				synctest.Wait()

				select {
				case <-waited:
					t.Fatal("a wait for the server's starts ended while an admitted start's answer was being written")
				default:
				}

				if starts, abandoned := starter.counts(); starts != 0 || abandoned != 0 {
					t.Fatalf("%d starts and %d abandoned before its answer was written", starts, abandoned)
				}

				close(gate)
				<-answered
				synctest.Wait()

				if !fail {
					// CARRIED OUT, IT IS WAITED FOR TO ITS END.
					select {
					case <-waited:
						t.Fatal("a wait for the server's starts ended while its start ran")
					default:
					}

					close(starter.release)
				}

				<-waited

				starts, abandoned := starter.counts()
				if fail && (starts != 0 || abandoned != 1) || !fail && (starts != 1 || abandoned != 0) {
					t.Fatalf("%d starts and %d abandoned, want the %s one", starts, abandoned,
						map[bool]string{false: "carried out", true: "abandoned"}[fail])
				}
			})
		})
	}
}

// failingWriter is a connection whose every write fails, as one whose asker has gone does.
type failingWriter struct{ io.Reader }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("the asker is gone") }

// A START WHOSE ACCEPTANCE COULD NOT BE WRITTEN IS ABANDONED, NEVER CARRIED OUT, and lets go of the
// one start at a time: its asker never heard it accepted.
func TestAStartWhoseAnswerIsLostIsAbandoned(t *testing.T) {
	t.Parallel()

	starter := &fakeStarter{}
	srv := &Server{Starter: starter}

	if err := srv.Answer(t.Context(), failingWriter{strings.NewReader(RequestRestartAgent + "\n")}); err == nil {
		t.Fatal("an answer that could not be written was not said")
	}

	srv.WaitStarts()

	if starts, abandoned := starter.counts(); starts != 0 || abandoned != 1 {
		t.Fatalf("%d starts carried out and %d abandoned, want none carried out and one abandoned", starts, abandoned)
	}

	next := &fakeStarter{}
	srv.Starter = next

	conn, _ := serve(t, t.Context(), srv)
	if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
		t.Fatalf("a start after an abandoned one answered %+v, want accepted", got)
	}

	srv.WaitStarts()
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

	srv.Starter = &fakeStarter{why: WhyRunning}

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

// AN ADMITTED START OUTLIVES ITS CONNECTION, bounded by AgentStartBound and the service's own life:
// the answer's connection ends at once, the start runs on, the server's WaitStarts waits for it,
// and the service's end ends it.
func TestAnAdmittedStartOutlivesItsConnectionWithinItsBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		starter := &fakeStarter{release: make(chan struct{}), began: make(chan struct{}, 1),
			ended: make(chan error, 1)}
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

		if !deadline.Equal(asked.Add(AgentStartBound)) {
			t.Fatalf("the start's deadline is %v, want AgentStartBound from its admission", deadline)
		}

		waited := make(chan struct{})

		go func() {
			srv.WaitStarts()
			close(waited)
		}()

		synctest.Wait()

		select {
		case <-waited:
			t.Fatal("WaitStarts returned while an admitted start ran")
		case err := <-starter.ended:
			t.Fatalf("the start ended (%v) with its connection, before the service did", err)
		default:
		}

		cancel()

		if err := <-starter.ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("the service's end left its start %v, want it ended", err)
		}

		<-waited
	})
}

// agentHeld is an agent whose Start waits until it is let go.
type agentHeld struct {
	fakeAgent

	began, release chan struct{}
}

func (a *agentHeld) Start(ctx context.Context) error {
	a.note("start")
	close(a.began)

	select {
	case <-a.release:
	case <-ctx.Done():
		return ctx.Err()
	}

	return nil
}

// askOff asks request on conn from a goroutine, answering what it read or why it could not on its
// channel: never a test's own failure off its goroutine.
func askOff(conn net.Conn, request string) <-chan Report {
	answered := make(chan Report, 1)

	go func() {
		if _, err := io.WriteString(conn, request+"\n"); err != nil {
			answered <- Report{State: "write failed"}

			return
		}

		rep, err := ReadReport(bufio.NewReader(conn))
		if err != nil {
			rep = Report{State: "read failed"}
		}

		answered <- rep
	}()

	return answered
}

// A REFUSED REMOVAL'S START AGAIN AND AN OWNER'S ARE ONE AT A TIME, both ways: resume-agent waits
// for an owner's start under way, never beside it, and an owner's start is refused as starting
// while a refused removal's runs.
func TestAResumeAgentAndAnOwnersStartAreOneAtATime(t *testing.T) {
	t.Parallel()

	t.Run("resume-agent waits for an owner's start", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			starter := &fakeStarter{release: make(chan struct{}), began: make(chan struct{}, 1),
				ended: make(chan error, 1)}
			agent := &fakeAgent{}
			srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter, Agent: agent}

			conn, _ := serve(t, t.Context(), srv)
			if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
				t.Fatalf("the owner's start answered %+v, want accepted", got)
			}

			<-starter.began

			conn, _ = serve(t, t.Context(), srv)
			resumed := askOff(conn, RequestResumeAgent)

			synctest.Wait()

			select {
			case got := <-resumed:
				t.Fatalf("resume-agent answered %+v while an owner's start ran", got)
			default:
			}

			if got := agent.acts(); got != "" {
				t.Fatalf("resume-agent asked the agent %q beside an owner's start", got)
			}

			close(starter.release)

			if got := <-resumed; got.State != Restarted {
				t.Fatalf("resume-agent after the owner's start answered %+v, want restarted", got)
			}

			<-starter.ended
			srv.WaitStarts()
		})
	})

	// ITS WAIT IS BOUNDED: a start that outlasts it leaves resume-agent could-not-tell, asking the
	// agent nothing.
	t.Run("resume-agent waits no longer than its bound", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			starter := &fakeStarter{release: make(chan struct{}), stubborn: true, began: make(chan struct{}, 1),
				ended: make(chan error, 1)}
			agent := &fakeAgent{}
			srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter, Agent: agent}

			conn, _ := serve(t, t.Context(), srv)
			if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
				t.Fatalf("the owner's start answered %+v, want accepted", got)
			}

			<-starter.began

			conn, _ = serve(t, t.Context(), srv)
			asked := time.Now()
			resumed := askOff(conn, RequestResumeAgent)

			if got := <-resumed; got.State != Unsettled || got.Why != WhyAgent || time.Since(asked) != AgentStartBound {
				t.Fatalf("resume-agent behind a start that would not end answered %+v after %v, want unsettled, "+
					"agent, after %v", got, time.Since(asked), AgentStartBound)
			}

			if got := agent.acts(); got != "" {
				t.Fatalf("resume-agent asked the agent %q", got)
			}

			close(starter.release)
			<-starter.ended
			srv.WaitStarts()
		})
	})

	t.Run("an owner's start is refused while resume-agent runs", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			agent := &agentHeld{began: make(chan struct{}), release: make(chan struct{})}
			starter := &fakeStarter{}
			srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}}, Starter: starter, Agent: agent}

			conn, _ := serve(t, t.Context(), srv)
			resumed := askOff(conn, RequestResumeAgent)

			<-agent.began

			conn, _ = serve(t, t.Context(), srv)
			if got := ask(t, conn, RequestStartAgent); got.State != Unsettled || got.Why != WhyStarting {
				t.Fatalf("an owner's start beside resume-agent answered %+v, want unsettled, starting", got)
			}

			if got := starter.asked(); len(got) != 0 {
				t.Fatalf("an owner's start beside resume-agent was judged: %v", got)
			}

			close(agent.release)

			if got := <-resumed; got.State != Restarted {
				t.Fatalf("resume-agent answered %+v, want restarted", got)
			}

			// LET GO ONCE IT ENDED.
			conn, _ = serve(t, t.Context(), srv)
			if got := ask(t, conn, RequestStartAgent); got.State != Accepted {
				t.Fatalf("an owner's start after resume-agent answered %+v, want accepted", got)
			}

			srv.WaitStarts()
		})
	})
}

// AN ACCEPTED ANSWER NAMES ITS START, AND ONLY IT DOES: a start's identity read back, and one
// beside anything else, missing, named empty, or not 32 hexadecimal digits refused.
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

	for _, raw := range []string{`{"state":"accepted","request":"` + request + `","Request":"x"}`,
		`{"state":"saved","request":""}`} {
		if _, err := ReadReport(strings.NewReader(raw + "\n")); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%s was read (%v)", raw, err)
		}
	}
}
