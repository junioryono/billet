package guest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// supervised is a supervisor over a served agent, its request a scheduled run's begin, its
// unit active, and every restart of it what start says.
type supervised struct {
	s        *agentSupervisor
	c        agentServeConfig
	mu       sync.Mutex
	state    string
	stateErr error
	// start is what a restart of the unit does; restarts counts them, and at when each came.
	start    func() error
	restarts []time.Time
}

func newSupervised(t *testing.T) *supervised {
	t.Helper()

	c := served(t)
	dir := filepath.Dir(c.state)
	sv := &supervised{c: c, state: unitActive}

	sv.s = &agentSupervisor{c: c, request: filepath.Join(dir, "agent-start.json"),
		marker: filepath.Join(dir, "agent-settled"), log: io.Discard,
		unitState: func(context.Context) (string, error) {
			sv.mu.Lock()
			defer sv.mu.Unlock()

			return sv.state, sv.stateErr
		},
		restart: func(context.Context) error {
			sv.mu.Lock()
			sv.restarts = append(sv.restarts, time.Now())
			start := sv.start
			sv.mu.Unlock()

			return start()
		}}

	sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation,
		Prompt: "Fix the flaky test.", PermissionMode: "acceptEdits"})

	// A RESTART THAT STARTS THE AGENT: a new attempt, its session up.
	sv.start = func() error {
		started(t, c)
		withEvents(t, c, "populated 1\n")

		return nil
	}

	return sv
}

func (sv *supervised) writeRequest(t *testing.T, req agentRequest) {
	t.Helper()

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(sv.s.request, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (sv *supervised) request(t *testing.T) agentRequest {
	t.Helper()

	req, err := readRequestFile(sv.s.request, sv.c.rootOnly)
	if err != nil {
		t.Fatal(err)
	}

	return req
}

// ended runs an attempt up and then ends it, its command recording end: the supervisor sees
// both.
func (sv *supervised) ended(t *testing.T, end *agentExit) agentAttempt {
	t.Helper()

	a := started(t, sv.c)
	withEvents(t, sv.c, "populated 1\n")
	sv.s.step(t.Context())

	if end != nil {
		end.Attempt = a.id
		if err := writeAgentExit(sv.c.state, *end); err != nil {
			t.Fatal(err)
		}
	}

	withEvents(t, sv.c, "populated 0\n")

	return a
}

func (sv *supervised) record(t *testing.T) (agentSupervision, error) {
	t.Helper()

	return readSupervision(sv.c.supervision, sv.c.rootOnly)
}

// AN AGENT THAT CRASHED IS STARTED AGAIN, ONCE ITS BACK-OFF HAS PASSED, ON A RESUME OF ITS
// CONVERSATION (#1391): through its unit's one start, its request made a resume that keeps its
// mode, never asks its prompt again and says this guest began it; and the new attempt is
// recorded running, one restart counted.
func TestACrashedAgentIsStartedAgainOnItsConversation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)
		crashed := sv.ended(t, &agentExit{Signal: 11})
		from := time.Now()

		sv.s.step(t.Context())

		if len(sv.restarts) != 1 || sv.restarts[0].Sub(from) != restartBackOff {
			t.Fatalf("the unit was restarted at %v, want once, %v after the crash was seen", sv.restarts, restartBackOff)
		}

		req := sv.request(t)
		if !req.Resume || req.Prompt != "" || req.PermissionMode != "acceptEdits" || !req.BeganHere ||
			req.Conversation != conversation {
			t.Errorf("the restart's request is %+v, want a resume of its conversation in its mode, begun here, "+
				"no prompt", req)
		}

		now, err := readAttempt(sv.c.attempt, sv.c.rootOnly)
		if err != nil || now == crashed.id {
			t.Fatalf("the attempt after the restart is %q (%v), want a new one", now, err)
		}

		if r, err := sv.record(t); err != nil || r.Attempt != now || r.Phase != phaseRunning || r.Restarts != 1 {
			t.Errorf("the record is %+v (%v), want the new attempt running, one restart counted", r, err)
		}

		// ITS SESSION UP, nothing more is asked of it.
		sv.s.step(t.Context())

		if len(sv.restarts) != 1 {
			t.Errorf("a running agent was restarted again: %v", sv.restarts)
		}
	})
}

// AN AGENT THAT ENDED BY ITS OWN CHOICE OR ITS STOP, OR WHOSE START NAMED NO CONVERSATION, IS
// NOT STARTED AGAIN, and the supervisor records it exited, saying how.
func TestAnAgentThatEndedOnPurposeIsLeftExited(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		end          *agentExit
		conversation string
		exit         string
	}{
		"/exit":                      {end: &agentExit{}, conversation: conversation, exit: guestagentstate.ExitDeliberate},
		"a terminate it caught":      {end: &agentExit{Code: 143}, conversation: conversation, exit: guestagentstate.ExitStopped},
		"its command stopped":        {end: &agentExit{Code: 1, Stopped: true}, conversation: conversation, exit: guestagentstate.ExitStopped},
		"no conversation named":      {end: &agentExit{Code: 1}, exit: guestagentstate.ExitCrashed},
		"no conversation, no record": {exit: guestagentstate.ExitUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				sv := newSupervised(t)
				sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "w", Conversation: c.conversation})

				a := sv.ended(t, c.end)
				sv.s.step(t.Context())
				sv.s.step(t.Context())

				if len(sv.restarts) != 0 {
					t.Errorf("the agent was started again %d times", len(sv.restarts))
				}

				if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseExited || r.Exit != c.exit {
					t.Errorf("the record is %+v (%v), want %s exited %s", r, err, a.id, c.exit)
				}
			})
		})
	}
}

// NOTHING THE SUPERVISOR DID NOT SEE END ON ITS OWN IS A CRASH: an end under a settle for its
// VM's stop, its unit stopped or restarting by someone else, and a unit whose state cannot be
// told are never started again, and leave no record (the session reads down, as before).
func TestAnEndSomethingElseCausedIsNotACrash(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(t *testing.T, sv *supervised){
		// AN END THE SETTLE MADE, its marker left as the settle wrote it: it owes its own start.
		"a settle": func(t *testing.T, sv *supervised) {
			if err := os.WriteFile(sv.s.marker, []byte("4102444800\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"its unit stopped":    func(_ *testing.T, sv *supervised) { sv.state = "inactive" },
		"its unit restarting": func(_ *testing.T, sv *supervised) { sv.state = "deactivating" },
		"its unit untold":     func(_ *testing.T, sv *supervised) { sv.stateErr = errors.New("systemd did not answer") },
		"another start meanwhile": func(t *testing.T, sv *supervised) {
			started(t, sv.c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				sv := newSupervised(t)
				sv.ended(t, &agentExit{Code: 1})
				change(t, sv)

				from := time.Now()

				for range 3 {
					sv.s.step(t.Context())
				}

				if len(sv.restarts) != 0 {
					t.Errorf("the agent was started again %d times", len(sv.restarts))
				}

				// JUDGED AT ONCE, never a restart begun and then let go of.
				if r, err := sv.record(t); !errors.Is(err, os.ErrNotExist) || time.Since(from) != 0 {
					t.Errorf("the supervisor recorded %+v (%v) and waited %v, want nothing at once", r, err,
						time.Since(from))
				}

				if raw, err := os.ReadFile(sv.s.marker); err == nil && string(raw) != "4102444800\n" {
					t.Errorf("the settle's own marker was rewritten: %q", raw)
				}
			})
		})
	}
}

// A UNIT WHOSE STATE COULD NOT BE TOLD IS JUDGED AGAIN, never given up on: once systemd answers
// active, the crash is started again.
func TestAnUntoldUnitIsJudgedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)
		sv.stateErr = errors.New("systemd did not answer")
		sv.ended(t, &agentExit{Code: 1})
		sv.s.step(t.Context())

		sv.mu.Lock()
		sv.stateErr = nil
		sv.mu.Unlock()

		sv.s.step(t.Context())

		if len(sv.restarts) != 1 {
			t.Errorf("the agent was started again %d times, want once systemd answered", len(sv.restarts))
		}
	})
}

// A CRASH LOOP ENDS: an agent whose every start ends at once is started again at most
// MaxRestarts times, each after twice the wait before it, never a tight loop, and is then left
// exited with its count; a failed restart's unit, failed, is taken as the supervisor's own.
func TestACrashLoopIsBackedOffAndEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)

		// A START THAT ENDS AS IT STARTS, leaving its unit failed and its command's record.
		sv.start = func() error {
			a := started(t, sv.c)
			if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id, Code: 1}); err != nil {
				t.Fatal(err)
			}

			sv.state = unitFailed

			return errors.New("the agent's session ended as it started")
		}

		sv.ended(t, &agentExit{Code: 1})
		from := time.Now()
		sv.s.step(t.Context())

		if len(sv.restarts) != guestagentstate.MaxRestarts {
			t.Fatalf("the agent was started again %d times, want %d", len(sv.restarts), guestagentstate.MaxRestarts)
		}

		prev := from
		for i, at := range sv.restarts {
			if want := restartBackOff << i; at.Sub(prev) != want {
				t.Errorf("restart %d came %v after the one before, want %v", i+1, at.Sub(prev), want)
			}

			prev = at
		}

		now, _ := readAttempt(sv.c.attempt, sv.c.rootOnly)
		if r, err := sv.record(t); err != nil || r.Attempt != now || r.Phase != phaseExited ||
			r.Exit != guestagentstate.ExitCrashed || r.Restarts != guestagentstate.MaxRestarts {
			t.Errorf("the record is %+v (%v), want the last attempt exited, crashed, %d restarts", r, err,
				guestagentstate.MaxRestarts)
		}

		for range 3 {
			sv.s.step(t.Context())
		}

		if len(sv.restarts) != guestagentstate.MaxRestarts {
			t.Errorf("an agent left exited was started again: %d restarts", len(sv.restarts))
		}
	})
}

// A SETTLE OR ANOTHER START THAT COMES DURING THE BACK-OFF DECIDES: nothing is started, the
// record is taken away, and a settle that found no agent is told the start is owed, so a
// refused removal starts it.
func TestWhatComesDuringTheBackOffDecides(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		during func(t *testing.T, sv *supervised)
		owed   bool
	}{
		"a settle": {during: func(t *testing.T, sv *supervised) {
			if err := os.WriteFile(sv.s.marker, []byte("4102444800 idle\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, owed: true},
		"another start": {during: func(t *testing.T, sv *supervised) {
			started(t, sv.c)
			withEvents(t, sv.c, "populated 1\n")
		}},
		"its unit stopped": {during: func(_ *testing.T, sv *supervised) {
			sv.mu.Lock()
			sv.state = "inactive"
			sv.mu.Unlock()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				sv := newSupervised(t)
				sv.ended(t, &agentExit{Code: 1})

				ctx := t.Context()
				done := make(chan struct{})

				go func() {
					defer close(done)
					sv.s.step(ctx)
				}()

				// THE SUPERVISOR WAITING OUT ITS BACK-OFF, its record saying so.
				synctest.Wait()

				if r, err := sv.record(t); err != nil || r.Phase != phaseRestarting || r.Restarts != 1 {
					t.Fatalf("during the back-off the record is %+v (%v), want restarting", r, err)
				}

				c.during(t, sv)
				<-done

				if len(sv.restarts) != 0 {
					t.Errorf("the agent was started again %d times", len(sv.restarts))
				}

				if r, err := sv.record(t); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the record left is %+v (%v), want none", r, err)
				}

				raw, _ := os.ReadFile(sv.s.marker)
				if owed := strings.Contains(string(raw), "owed"); owed != c.owed {
					t.Errorf("the settle's marker is %q, want its start owed %t", raw, c.owed)
				}
			})
		})
	}
}

// RESTARTS STOP COUNTING ONCE AN ATTEMPT STAYS UP, so an agent that crashes once a day is
// started again every time; and a supervisor started again takes up its predecessor's count
// and its pending restart from root's record.
func TestRestartsCountOnlyInARow(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)
		sv.ended(t, &agentExit{Code: 1})
		sv.s.step(t.Context())

		time.Sleep(agentStable)
		sv.s.step(t.Context())

		now, _ := readAttempt(sv.c.attempt, sv.c.rootOnly)
		if r, err := sv.record(t); err != nil || r.Attempt != now || r.Restarts != 0 {
			t.Errorf("after the attempt stayed up the record is %+v (%v), want no restarts counted", r, err)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)
		a := started(t, sv.c)
		withEvents(t, sv.c, "populated 0\n")

		if err := writeSupervision(sv.c.supervision, agentSupervision{Attempt: a.id, Phase: phaseRestarting,
			Exit: guestagentstate.ExitCrashed, Restarts: 3}); err != nil {
			t.Fatal(err)
		}

		sv.s.load()
		sv.s.step(t.Context())

		if len(sv.restarts) != 1 || sv.s.restarts != 4 {
			t.Errorf("a successor restarted %d times with %d counted, want once, the fourth", len(sv.restarts),
				sv.s.restarts)
		}
	})
}

// THE SUPERVISOR'S RECORD IS READ STRICTLY: root's alone, of a phase, an exit beside it from
// the set, and a count within the limit.
func TestTheSupervisorsRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-supervision")
	yes := func(os.FileInfo) bool { return true }
	attempt := strings.Repeat("ab", 16)

	for name, r := range map[string]agentSupervision{
		"running with an exit":       {Attempt: attempt, Phase: phaseRunning, Exit: guestagentstate.ExitCrashed},
		"restarting a deliberate":    {Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitDeliberate},
		"exited with no exit":        {Attempt: attempt, Phase: phaseExited},
		"a phase it lacks":           {Attempt: attempt, Phase: "paused"},
		"restarts past the limit":    {Attempt: attempt, Phase: phaseExited, Exit: guestagentstate.ExitCrashed, Restarts: 6},
		"an attempt that is not one": {Attempt: "x", Phase: phaseRunning},
	} {
		if err := writeSupervision(path, r); err == nil {
			t.Errorf("%s: written", name)
		}

		raw, _ := json.Marshal(r)
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := readSupervision(path, yes); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}

	good := agentSupervision{Attempt: attempt, Phase: phaseExited, Exit: guestagentstate.ExitDeliberate,
		At: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	if err := writeSupervision(path, good); err != nil {
		t.Fatal(err)
	}

	if got, err := readSupervision(path, yes); err != nil || got != good {
		t.Errorf("a good record read back as %+v (%v)", got, err)
	}

	if _, err := readSupervision(path, func(os.FileInfo) bool { return false }); err == nil {
		t.Error("a record not root's alone was read")
	}
}

// SYSTEMD'S WORD ON THE AGENT'S UNIT IS READ THREE WAYS: active with status 0, another state
// it names with any status, and anything else could not tell, never an inactive unit.
func TestTheUnitsStateIsSystemdsWord(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		script string
		state  string
		err    bool
	}{
		"active":                 {script: "echo active", state: unitActive},
		"stopped":                {script: "echo inactive; exit 3", state: "inactive"},
		"failed":                 {script: "echo failed; exit 3", state: unitFailed},
		"restarting":             {script: "echo deactivating; exit 3", state: "deactivating"},
		"active with a failure":  {script: "echo active; exit 1", err: true},
		"a word it has not":      {script: "echo sleeping", err: true},
		"nothing said":           {script: "exit 1", err: true},
		"its answer past bounds": {script: "printf '%0100d\\n' 0; exit 3", err: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			systemctl := filepath.Join(t.TempDir(), "systemctl")
			if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\n"+c.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			state, err := systemdUnit{systemctl: systemctl, unit: "x.service"}.state(t.Context())
			if (err != nil) != c.err || state != c.state {
				t.Errorf("the unit's state is %q (%v), want %q, could not tell %t", state, err, c.state, c.err)
			}
		})
	}

	if _, err := (systemdUnit{systemctl: filepath.Join(t.TempDir(), "absent"), unit: "x"}).state(t.Context()); err == nil {
		t.Error("a systemctl that could not run told a state")
	}
}

// A SETTLE'S MARKER THE SUPERVISOR READS IS THE SETTLE'S OWN: the default it names is the one
// the settle writes.
func TestTheSupervisorReadsTheSettlesMarker(t *testing.T) {
	t.Parallel()

	body := bodyOf(t, "agentsupervise.go", "func agentSupervise(")
	if !strings.Contains(body, `"marker", guestcheckout.SettledMarker`) || guestcheckout.SettledMarker == "" {
		t.Errorf("the supervisor's marker is not the settle's:\n%s", body)
	}
}

// THE SERVICE ANSWERS WHAT THE SUPERVISOR DECIDED OF THE ATTEMPT THAT RUNS NOW (#1391):
// restarting, never with the ended agent's record, so a run is never ended on its finished;
// exited, its last record kept; and nothing of another attempt's. A record it cannot read may
// say the agent exited, so the session cannot be told.
func TestTheServiceAnswersWhatTheSupervisorDecided(t *testing.T) {
	t.Parallel()

	recorded := guestagentstate.Answer{State: guestagentstate.StateFinished, Event: guestagentstate.EventStop,
		At: "2026-12-04T09:00:00Z"}

	with := func(session guestagentstate.Session, exit string, restarts int) guestagentstate.Answer {
		a := recorded
		a.Session, a.Exit, a.Restarts = session, exit, restarts

		return a
	}

	for name, c := range map[string]struct {
		events      string
		phase, exit string
		other       bool
		broken      bool
		want        guestagentstate.Answer
	}{
		"restarting": {events: "populated 0\n", phase: phaseRestarting, exit: guestagentstate.ExitCrashed,
			want: guestagentstate.Answer{Session: guestagentstate.SessionRestarting, State: guestagentstate.StateNone,
				Exit: guestagentstate.ExitCrashed, Restarts: 2}},
		"restarting, its cgroup untold": {events: "populated 2\n", phase: phaseRestarting,
			exit: guestagentstate.ExitUnknown,
			want: guestagentstate.Answer{Session: guestagentstate.SessionUnknown, State: guestagentstate.StateNone}},
		"exited": {events: "populated 0\n", phase: phaseExited, exit: guestagentstate.ExitDeliberate,
			want: with(guestagentstate.SessionExited, guestagentstate.ExitDeliberate, 2)},
		"running": {events: "populated 1\n", phase: phaseRunning, want: with(guestagentstate.SessionUp, "", 0)},
		"another attempt's": {events: "populated 0\n", phase: phaseExited, exit: guestagentstate.ExitCrashed,
			other: true, want: with(guestagentstate.SessionDown, "", 0)},
		"unreadable": {events: "populated 0\n", broken: true, want: with(guestagentstate.SessionUnknown, "", 0)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := served(t)
			withEvents(t, s, c.events)

			a := started(t, s)
			if err := writeAgentState(s.state, "finished", a, hook("Stop", conversation),
				time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}

			id, restarts := a.id, 0
			if c.other {
				id = strings.Repeat("0", 32)
			}

			if c.phase != phaseRunning {
				restarts = 2
			}

			if c.broken {
				if err := os.WriteFile(s.supervision, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			} else if err := writeSupervision(s.supervision, agentSupervision{Attempt: id, Phase: c.phase,
				Exit: c.exit, Restarts: restarts}); err != nil {
				t.Fatal(err)
			}

			got := agentAnswer(s)(t.Context())
			if got != c.want {
				t.Errorf("the service answered %+v, want %+v", got, c.want)
			}

			if err := got.Check(); err != nil {
				t.Errorf("the answer is one Check refuses: %v", err)
			}
		})
	}
}
