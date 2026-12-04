package guest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
)

// settled is an agentSettle over a served agent, its unit in the states states answers in turn
// (the last repeated), its reloads counted, each answering reloadErr after doing what onReload
// does.
type settled struct {
	s         agentSettle
	c         agentServeConfig
	states    []string
	reloads   int
	reloadErr error
	onReload  func()
}

func newSettled(t *testing.T, states ...string) *settled {
	t.Helper()

	c := served(t)
	st := &settled{c: c, states: states}
	st.s = agentSettle{attempt: c.attempt, state: c.state, ticket: filepath.Join(filepath.Dir(c.state),
		"agent-restart"), note: filepath.Join(filepath.Dir(c.state), "agent-settle-ended"), rootOnly: c.rootOnly,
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
		reload: func(context.Context) error {
			st.reloads++
			if st.onReload != nil {
				st.onReload()
			}

			return st.reloadErr
		}}

	return st
}

// A SETTLE'S START AGAIN IS BY ITS UNIT'S STATE (#1463): an active unit's reload, on a restart of
// the attempt recorded now (or none, where a start the settle held back recorded none) said to be
// the settle's; nothing where its owner exited it, as the settle came or as it started again, or
// where a stop stands over an agent whose end its attempt recorded; not started where it ended as
// it started again; and could-not-tell where nothing recorded it was stopped (a unit never
// started since boot among them), where systemd's word cannot be read or is moving, and for a
// failed unit, which is never restarted over a stop.
func TestASettlesStartAgainIsByItsUnitsState(t *testing.T) {
	t.Parallel()

	stopped, exited := &agentExit{Code: 143, Stopped: true}, &agentExit{}

	for name, c := range map[string]struct {
		states []string
		// begun is an attempt recorded, end its end recorded too, and onReload the end the reload's
		// start records of the attempt it begins.
		begun     bool
		end       *agentExit
		onReload  *agentExit
		reloadErr error
		// notEnded is guestcheckout.ErrNotEnded, handed guestcheckout.ErrHandedOver; ok none at all.
		notEnded, handed, ok bool
		reloads              int
	}{
		"active":                            {states: []string{unitActive}, begun: true, ok: true, reloads: 1},
		"active, a start held back at boot": {states: []string{unitActive}, ok: true, reloads: 1},
		"active, its owner exited it":       {states: []string{unitActive}, begun: true, end: exited, notEnded: true},
		"active, it ended as it started again": {states: []string{unitActive}, begun: true, ok: false,
			onReload: &agentExit{Signal: 11}, handed: true, reloads: 1},
		"inactive, its end recorded": {states: []string{unitInactive}, begun: true, end: stopped, notEnded: true},
		"inactive, no end recorded":  {states: []string{unitInactive}, begun: true},
		"inactive, never started":    {states: []string{unitInactive}},
		"failed":                     {states: []string{"failed"}},
		"moving":                     {states: []string{"activating"}, begun: true},
		// A UNIT SYSTEMD IS MOVING is waited out: a start a settle held back, still returning.
		"moving, then active": {states: []string{"activating", "activating", unitActive}, begun: true, ok: true,
			reloads: 1},
		"untold": {states: []string{""}, begun: true},
		// A STOP THAT CAME AS IT WAS ASKED stands as any other, which systemd refused the reload for.
		"stopped as it was reloaded": {states: []string{unitActive, unitInactive}, begun: true, end: stopped,
			reloadErr: errors.New("refused"), notEnded: true, reloads: 1},
		// AN EXIT ITS OWNER CHOSE AS IT STARTED AGAIN stands too.
		"exited as it started again": {states: []string{unitActive, unitActive}, begun: true,
			onReload: exited, reloadErr: errors.New("the start failed"), notEnded: true, reloads: 1},
		"a reload that failed": {states: []string{unitActive, unitActive}, begun: true,
			reloadErr: errors.New("the start failed"), reloads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				settleCase(t, c.states, c.begun, c.end, c.onReload, c.reloadErr,
					c.notEnded, c.handed, c.ok, c.reloads)
			})
		})
	}
}

// settleCase is one case of TestASettlesStartAgainIsByItsUnitsState.
func settleCase(t *testing.T, states []string, begun bool, end0, onReload *agentExit, reloadErr error,
	notEnded, handed, ok bool, reloads int,
) {
	t.Helper()

	c := struct {
		begun                bool
		end, onReload        *agentExit
		reloadErr            error
		notEnded, handed, ok bool
		reloads              int
	}{begun, end0, onReload, reloadErr, notEnded, handed, ok, reloads}

	{
		{
			st := newSettled(t, states...)
			st.reloadErr = c.reloadErr

			var attempt agentAttempt
			if c.begun {
				attempt = started(t, st.c)
			}

			if c.end != nil {
				end := *c.end
				end.Attempt = attempt.id

				if err := writeAgentExit(st.c.state, end); err != nil {
					t.Fatal(err)
				}
			}

			if c.onReload != nil {
				st.onReload = func() {
					a := started(t, st.c)
					end := *c.onReload
					end.Attempt = a.id

					if err := writeAgentExit(st.c.state, end); err != nil {
						t.Error(err)
					}
				}
			}

			err := st.s.startAgain(t.Context())

			switch {
			case c.ok && err != nil:
				t.Errorf("answered %v, want the agent started", err)
			case c.notEnded && !errors.Is(err, guestcheckout.ErrNotEnded):
				t.Errorf("answered %v, want its stop to stand", err)
			case c.handed && !errors.Is(err, guestcheckout.ErrHandedOver):
				t.Errorf("answered %v, want it handed to its supervisor", err)
			case !c.ok && !c.notEnded && !c.handed && (err == nil || errors.Is(err, guestcheckout.ErrNotEnded) ||
				errors.Is(err, guestcheckout.ErrHandedOver)):
				t.Errorf("answered %v, want could-not-tell", err)
			}

			if st.reloads != c.reloads {
				t.Errorf("reloaded %d times, want %d", st.reloads, c.reloads)
			}

			// THE RELOAD'S RESTART IS THE SETTLE'S, of the attempt recorded then, under a request of
			// its own.
			if c.reloads > 0 {
				if r, err := readRestart(st.s.ticket, st.c.rootOnly); err != nil || r.Attempt != attempt.id ||
					!r.Settle || r.Held || !attemptRe.MatchString(r.Request) {
					t.Errorf("the restart asked is %+v (%v), want the settle's of %q", r, err, attempt.id)
				}
			}
		}
	}
}

// WHETHER THE ATTEMPT THAT RUNS RECORDED ITS AGENT'S END, as a settle reads it (#1463): an end of
// another attempt is not this one's, and a record that cannot be read is an error, never none.
func TestASettleReadsTheEndOfTheAttemptThatRuns(t *testing.T) {
	t.Parallel()

	st := newSettled(t, unitActive)

	if ended, err := st.s.attemptEnded(t.Context()); err != nil || ended {
		t.Errorf("with no attempt: %t (%v), want none", ended, err)
	}

	old := started(t, st.c)
	if err := writeAgentExit(st.c.state, agentExit{Attempt: old.id}); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(t.Context()); err != nil || !ended {
		t.Errorf("its end recorded: %t (%v), want ended", ended, err)
	}

	// A UNIT SYSTEMD IS STARTING OR RELOADING is an agent starting, before its start takes its lock;
	// and one whose state cannot be told is an error.
	for _, moving := range []string{"activating", "reloading", ""} {
		st.states = []string{moving, unitActive}

		if ended, err := st.s.attemptEnded(t.Context()); ended || (moving == "") != (err != nil) {
			t.Errorf("its end recorded, its unit %q: %t (%v), want an agent starting", moving, ended, err)
		}
	}

	st.states = []string{unitActive}

	// A START UNDER WAY is an agent starting, whatever the attempt recorded says.
	unlock, err := lockAgentStart(t.Context(), st.c.attempt)
	if err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(t.Context()); err != nil || ended {
		t.Errorf("its end recorded, a start under way: %t (%v), want an agent starting", ended, err)
	}

	unlock()

	// ANOTHER ATTEMPT SINCE: the old end is not its own.
	now := started(t, st.c)

	if err := writeAgentExit(st.c.state, agentExit{Attempt: old.id}); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(t.Context()); err != nil || ended {
		t.Errorf("another attempt's end: %t (%v), want none of this one's", ended, err)
	}

	if err := os.WriteFile(filepath.Join(st.c.state, "exit."+now.id+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(t.Context()); err == nil {
		t.Errorf("a record that cannot be read answered %t, want an error", ended)
	}

	if err := os.WriteFile(st.c.attempt, []byte("not an attempt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if ended, err := st.s.attemptEnded(t.Context()); err == nil {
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

// A RESTART'S START HELD BACK BY A SETTLE ANSWERS ITS ASKER'S REQUEST (#1463), beside its restart,
// and owes the settle nothing: only a start queued at boot owes, and answers done so its unit
// stays active for a refused removal's reload. The marker is read under the start's own lock.
func TestARestartHeldBackBySettleSaysSo(t *testing.T) {
	t.Parallel()

	body := bodyOf(t, "agent.go", "func agentStart(")

	lock, hold, held, answered := strings.Index(body, "lockAgentStart(ctx, c.attempt)"),
		strings.Index(body, `guestcheckout.HoldStart(settledMarker, time.Now, *restart == "")`),
		strings.Index(body, "writeRootRecord(heldPath(*restart), ticket)"), strings.Index(body, "a refused removal starts it\\n\"")
	if lock < 0 || hold < lock || held < hold || answered < held {
		t.Errorf("agentStart locks at %d, holds its start at %d, answers a held restart at %d and a held boot start "+
			"at %d; want them in that order", lock, hold, held, answered)
	}
}

// A SETTLE NAMES THE ATTEMPT IT ENDS (#1463), and the supervisor reads that name for that attempt
// alone.
func TestASettleNamesTheAttemptItEnds(t *testing.T) {
	t.Parallel()

	st := newSettled(t, unitActive)
	a := started(t, st.c)

	if err := st.s.ending(); err != nil {
		t.Fatal(err)
	}

	if !endedBySettle(st.s.note, a.id, st.c.rootOnly) {
		t.Error("the attempt the settle ended is not named")
	}

	later := started(t, st.c)
	if endedBySettle(st.s.note, later.id, st.c.rootOnly) {
		t.Error("an attempt after the one the settle ended is named")
	}

	if endedBySettle(st.s.note, a.id, func(os.FileInfo) bool { return false }) {
		t.Error("a name not root's alone was read")
	}
}

// A SETTLE'S RESTART NEVER UNDOES ITS OWNER'S EXIT, and may name no attempt only where none is
// recorded (#1463): an exit its owner chose as the settle came, or an end that cannot be read,
// starts nothing; a start a settle held back at boot recorded none, so its restart names none.
func TestASettlesRestartNeverUndoesAnExit(t *testing.T) {
	t.Parallel()

	c := served(t)
	ticket := filepath.Join(filepath.Dir(c.state), "agent-restart")
	request := strings.Repeat("ab", 16)
	cfg := agentStartConfig{attempt: c.attempt, state: c.state, conversation: conversation}

	// NONE RECORDED: a restart naming none acts; the supervisor's naming none is never read.
	if err := writeRootRecord(ticket, agentRestart{Request: request, Settle: true}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := restartOf(cfg, ticket, c.rootOnly); err != nil {
		t.Errorf("a settle's restart of a start that recorded no attempt: %v", err)
	}

	if err := writeRootRecord(ticket, agentRestart{Request: request}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := restartOf(cfg, ticket, c.rootOnly); err == nil {
		t.Error("the supervisor's restart naming no attempt was read")
	}

	a := started(t, c)

	if err := writeRootRecord(ticket, agentRestart{Request: request, Settle: true}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := restartOf(cfg, ticket, c.rootOnly); err == nil {
		t.Error("a settle's restart naming no attempt acted while one is recorded")
	}

	for name, c2 := range map[string]struct {
		end  []byte
		acts bool
	}{
		"its settle's stop":     {end: mustJSON(t, agentExit{Attempt: a.id, Code: 143, Stopped: true}), acts: true},
		"no end recorded":       {acts: true},
		"its owner's exit":      {end: mustJSON(t, agentExit{Attempt: a.id})},
		"an end that is unread": {end: []byte("{")},
	} {
		path := filepath.Join(c.state, "exit."+a.id+".json")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		if c2.end != nil {
			if err := os.WriteFile(path, c2.end, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := writeRootRecord(ticket, agentRestart{Attempt: a.id, Request: request, Settle: true}); err != nil {
			t.Fatal(err)
		}

		if _, _, err := restartOf(cfg, ticket, c.rootOnly); (err == nil) != c2.acts {
			t.Errorf("%s: a settle's restart answered %v, want it to act %t", name, err, c2.acts)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

// A SETTLE'S RESTART WAITS OUT THE SESSION ITS SETTLE ENDED (#1463), for at most its bound: a
// session still ending is no agent that runs, and one still running past the bound is.
func TestASettlesRestartWaitsOutAnEndingSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		asks := 0
		ending := func() (bool, error) { asks++; return asks < 4, nil }

		if running, err := settleWaits(t.Context(), true, nil, agentEndWait, ending); err != nil || running {
			t.Errorf("a session that ends within the bound answered running %t (%v), want ended", running, err)
		}

		began := time.Now()
		stays := func() (bool, error) { return true, nil }

		if running, err := settleWaits(t.Context(), true, nil, agentEndWait, stays); err != nil || !running ||
			time.Since(began) < agentEndWait {
			t.Errorf("a session that stays answered running %t (%v) after %v, want running once %v passed",
				running, err, time.Since(began), agentEndWait)
		}

		if running, err := settleWaits(t.Context(), false, nil, agentEndWait, stays); err != nil || running {
			t.Errorf("no session answered running %t (%v), want none, never asked again", running, err)
		}
	})

	body := bodyOf(t, "agent.go", "func agentStart(")
	if !strings.Contains(body, "if ticket.Settle {\n\t\trunning, err = settleWaits(") {
		t.Error("a settle's restart does not wait out the session its settle ended")
	}
}
