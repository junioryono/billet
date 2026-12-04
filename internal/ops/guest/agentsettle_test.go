package guest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
)

// settled is an agentSettle over a served agent, its unit in the states states answers in turn
// (the last repeated), its reload and restart counted and answering as told.
type settled struct {
	s                 agentSettle
	c                 agentServeConfig
	states            []string
	reloads, restarts int
	reloadErr         error
}

func newSettled(t *testing.T, states ...string) *settled {
	t.Helper()

	c := served(t)
	st := &settled{c: c, states: states}
	st.s = agentSettle{attempt: c.attempt, state: c.state, ticket: filepath.Join(filepath.Dir(c.state),
		"agent-restart"), rootOnly: c.rootOnly,
		unitState: func(context.Context) (string, error) {
			state := st.states[0]
			if len(st.states) > 1 {
				st.states = st.states[1:]
			}

			if state == "" {
				return "", errors.New("systemctl did not answer")
			}

			return state, nil
		},
		reload:  func(context.Context) error { st.reloads++; return st.reloadErr },
		restart: func(context.Context) error { st.restarts++; return nil }}

	return st
}

// A SETTLE'S START AGAIN IS BY ITS UNIT'S STATE (#1463): an active unit's reload, on a restart of
// the attempt recorded now said to be the settle's; nothing where a stop stands over an agent
// whose end its attempt recorded; could-not-tell where nothing recorded it was stopped (a unit
// never started since boot among them), and where systemd's word cannot be read or is moving; and
// a failed unit, a start the settle held back at boot, restarted from its request.
func TestASettlesStartAgainIsByItsUnitsState(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		states []string
		// begun is an attempt recorded, ended its end recorded too.
		begun, ended bool
		reloadErr    error
		// notEnded is guestcheckout.ErrNotEnded; ok none at all.
		notEnded, ok      bool
		reloads, restarts int
	}{
		"active":                     {states: []string{unitActive}, begun: true, ok: true, reloads: 1},
		"active, no attempt":         {states: []string{unitActive}},
		"inactive, its end recorded": {states: []string{unitInactive}, begun: true, ended: true, notEnded: true},
		"inactive, no end recorded":  {states: []string{unitInactive}, begun: true},
		"inactive, never started":    {states: []string{unitInactive}},
		"failed":                     {states: []string{unitFailed}, ok: true, restarts: 1},
		"moving":                     {states: []string{"activating"}, begun: true},
		"untold":                     {states: []string{""}, begun: true},
		// A STOP THAT CAME AS IT WAS ASKED stands as any other, which systemd refused the reload for.
		"stopped as it was reloaded": {states: []string{unitActive, unitInactive}, begun: true, ended: true,
			reloadErr: errors.New("refused"), notEnded: true, reloads: 1},
		"a reload that failed": {states: []string{unitActive, unitActive}, begun: true,
			reloadErr: errors.New("the start failed"), reloads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newSettled(t, c.states...)
			st.reloadErr = c.reloadErr

			var attempt agentAttempt
			if c.begun {
				attempt = started(t, st.c)
			}

			if c.ended {
				if err := writeAgentExit(st.c.state, agentExit{Attempt: attempt.id, Code: 143, Stopped: true}); err != nil {
					t.Fatal(err)
				}
			}

			err := st.s.startAgain(t.Context())

			switch {
			case c.ok && err != nil:
				t.Errorf("answered %v, want the agent started", err)
			case c.notEnded && !errors.Is(err, guestcheckout.ErrNotEnded):
				t.Errorf("answered %v, want its stop to stand", err)
			case !c.ok && !c.notEnded && (err == nil || errors.Is(err, guestcheckout.ErrNotEnded)):
				t.Errorf("answered %v, want could-not-tell", err)
			}

			if st.reloads != c.reloads || st.restarts != c.restarts {
				t.Errorf("reloaded %d and restarted %d times, want %d and %d", st.reloads, st.restarts, c.reloads,
					c.restarts)
			}

			// THE RELOAD'S RESTART IS THE SETTLE'S, of the attempt recorded now.
			if c.reloads > 0 {
				if r, err := readRestart(st.s.ticket, st.c.rootOnly); err != nil || r.Attempt != attempt.id ||
					!r.Settle || r.Held {
					t.Errorf("the restart asked is %+v (%v), want the settle's of %s", r, err, attempt.id)
				}
			}
		})
	}
}

// WHETHER THE ATTEMPT THAT RUNS RECORDED ITS AGENT'S END, as a settle reads it (#1463): an end of
// another attempt is not this one's, and a record that cannot be read is an error, never none.
func TestASettleReadsTheEndOfTheAttemptThatRuns(t *testing.T) {
	t.Parallel()

	st := newSettled(t, unitActive)

	if ended, err := st.s.attemptEnded(); err != nil || ended {
		t.Errorf("with no attempt: %t (%v), want none", ended, err)
	}

	old := started(t, st.c)
	if err := writeAgentExit(st.c.state, agentExit{Attempt: old.id}); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(); err != nil || !ended {
		t.Errorf("its end recorded: %t (%v), want ended", ended, err)
	}

	// ANOTHER ATTEMPT SINCE: the old end is not its own.
	now := started(t, st.c)

	if err := writeAgentExit(st.c.state, agentExit{Attempt: old.id}); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(); err != nil || ended {
		t.Errorf("another attempt's end: %t (%v), want none of this one's", ended, err)
	}

	if err := os.WriteFile(filepath.Join(st.c.state, "exit."+now.id+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(); err == nil {
		t.Errorf("a record that cannot be read answered %t, want an error", ended)
	}

	if err := os.WriteFile(st.c.attempt, []byte("not an attempt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(); err == nil {
		t.Errorf("an attempt that cannot be read answered %t, want an error", ended)
	}
}

// THE CHECKOUT'S SERVICE SETTLES THE AGENT BY ITS ATTEMPT (#1463): the SystemdAgent it serves is
// given the settle's reading of the attempt and its start again by the unit's state.
func TestTheCheckoutsServiceSettlesByTheAttempt(t *testing.T) {
	t.Parallel()

	body := bodyOf(t, "checkout.go", "func checkoutServe(")
	if !strings.Contains(body, "AttemptEnded: settle.attemptEnded, Restart: settle.startAgain") {
		t.Error("billet guest checkout serve gives its agent no settle by the attempt")
	}

	settle := newAgentSettle("/usr/bin/systemctl", defaultAgentUnit)
	if settle.attempt != defaultAgentAttempt || settle.state != defaultAgentState ||
		settle.ticket != defaultAgentRestart {
		t.Errorf("the settle reads %+v, want the start's own attempt, state and restart", settle)
	}
}

// A RESTART'S START HELD BACK BY A SETTLE SAYS SO TO ITS ASKER (#1463), and owes the settle
// nothing: only a start queued at boot owes.
func TestARestartHeldBackBySettleSaysSo(t *testing.T) {
	t.Parallel()

	body := bodyOf(t, "agent.go", "func agentStart(")

	hold, held, refused := strings.Index(body, `guestcheckout.HoldStart(settledMarker, time.Now, *restart == "")`),
		strings.Index(body, "ticket.Held = true"), strings.Index(body, "this workspace's home was settled")
	if hold < 0 || held < hold || refused < held {
		t.Errorf("agentStart holds its start at %d, says a restart was held at %d and refuses at %d; want them in "+
			"that order", hold, held, refused)
	}
}
