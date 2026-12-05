package e2e

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/workspace"
)

// e2eStarter is a guest's agent as an owner's start reaches it: it refuses why when that is set,
// and otherwise admits the start under its request, recording each restart asked.
type e2eStarter struct {
	mu       sync.Mutex
	why      string
	restarts []bool
	started  chan struct{}
}

const e2eStartRequest = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

func (s *e2eStarter) Admit(_ context.Context, restart bool) guestcheckout.Admission {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.restarts = append(s.restarts, restart)

	if s.why != "" {
		return guestcheckout.Admission{Why: s.why}
	}

	return guestcheckout.Admission{Request: e2eStartRequest, Start: func(context.Context) error {
		close(s.started)

		return nil
	}}
}

func (s *e2eStarter) asked() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]bool(nil), s.restarts...)
}

// serveCheckoutService has the workspace's guest answer its checkout service as the real one's
// protocol does, its owner's start judged by starter.
func (o *ownerStack) serveCheckoutService(t *testing.T, id string, starter guestcheckout.Starter) {
	t.Helper()

	srv := &guestcheckout.Server{Starter: starter}

	var (
		mu        sync.Mutex
		stopped   bool
		answering sync.WaitGroup
	)

	t.Cleanup(func() {
		mu.Lock()
		stopped = true
		mu.Unlock()

		answering.Wait()
		srv.WaitStarts()
	})

	o.host.ServeGuest(id, guestcheckout.Port, func(conn net.Conn) {
		mu.Lock()
		if stopped {
			mu.Unlock()

			_ = conn.Close()

			return
		}

		answering.Add(1)
		mu.Unlock()

		defer answering.Done()
		defer conn.Close()

		// ITS ERROR IS THE ASKER'S CLOSE: what the test asserts is what the command says.
		if err := srv.Answer(t.Context(), conn); err != nil {
			return
		}
	})
}

// AN OWNER'S START OF THEIR WORKSPACE'S AGENT GOES THROUGH THE REAL EDGE, RELAY, WIRE AND NODE TO
// ITS GUEST'S CHECKOUT SERVICE, ONCE, AND IS FOLLOWED TO WHAT BECAME OF IT (#1462): a restart asked as
// one, admitted under the identity its guest gave it and carried out after its answer, and the
// command says it started once its guest's agent state names that start started; a guest that
// refuses one is said to, in billet's words.
func TestAnOwnersStartOfTheirAgentReachesItsGuest(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	_, _, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "agent-start", "--wait",
		"--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || created.State != string(workspace.StateRunning) {
		t.Fatalf("ws new printed %s", printed)
	}

	starter := &e2eStarter{started: make(chan struct{})}
	o.serveCheckoutService(t, created.ID, starter)

	// ITS AGENT'S STATE NAMES THE START ONCE IT HAS BEEN CARRIED OUT.
	o.serveAgentState(t, created.ID, func() guestagentstate.Answer {
		select {
		case <-starter.started:
			return guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateNone,
				StartRequest: e2eStartRequest, StartOutcome: guestagentstate.StartStarted}
		default:
			return guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateNone,
				StartRequest: e2eStartRequest, StartOutcome: guestagentstate.StartStarting}
		}
	})

	printed, err = wsRun(t, env, "agent", "start", created.ID, "--restart")
	if err != nil || !strings.Contains(printed, "accepted the restart of its agent") ||
		!strings.Contains(printed, "stayed up") {
		t.Fatalf("ws agent start --restart: %v\n%s", err, printed)
	}

	if got := starter.asked(); len(got) != 1 || !got[0] {
		t.Fatalf("the guest was asked restarts %v, want one restart", got)
	}

	// A GUEST THAT REFUSES IS SAID TO, in billet's words, and asked once.
	starter.mu.Lock()
	starter.why = guestcheckout.WhyRunning
	starter.mu.Unlock()

	printed, err = wsRun(t, env, "agent", "start", created.ID)
	if err == nil || !strings.Contains(err.Error(), "ask a restart") {
		t.Fatalf("a start of a running agent: %v\n%s", err, printed)
	}

	if got := starter.asked(); len(got) != 2 || got[1] {
		t.Fatalf("the guest was asked restarts %v, want a start after the restart", got)
	}
}
