package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// supervised is a supervisor over a served agent, its request a person's workspace's begin (a
// test of a scheduled run's writes its own), its unit active, and every reload of its unit what
// start says.
type supervised struct {
	s *agentSupervisor
	c agentServeConfig

	mu       sync.Mutex
	state    string
	stateErr error
	// start is what a reload of the unit does; reloads counts them, and at when each came.
	start   func() error
	reloads []time.Time
}

func newSupervised(t *testing.T) *supervised {
	t.Helper()

	c := served(t)
	dir := filepath.Dir(c.state)
	sv := &supervised{c: c, state: unitActive}

	sv.s = &agentSupervisor{c: c, request: filepath.Join(dir, "agent-start.json"),
		restartFile: filepath.Join(dir, "agent-restart"), marker: filepath.Join(dir, "agent-settled"),
		settleNote: filepath.Join(dir, "agent-settle-ended"),
		log:        io.Discard,
		unitState: func(context.Context) (string, error) {
			sv.mu.Lock()
			defer sv.mu.Unlock()

			return sv.state, sv.stateErr
		},
		reload: func(context.Context) error {
			sv.mu.Lock()
			sv.reloads = append(sv.reloads, time.Now())
			start := sv.start
			sv.mu.Unlock()

			return start()
		}}

	// A WORKSPACE A PERSON OPENED: a scheduled run's request carries its prompt (#1464).
	sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation})

	// A RELOAD WHOSE START STARTS THE AGENT AGAIN, as the real start does: only of the attempt
	// the supervisor's restart names, still the one recorded.
	sv.start = func() error {
		t.Helper()

		restart, err := readRestart(sv.s.restartFile, c.rootOnly)
		if err != nil {
			return err
		}

		if now, err := readAttempt(c.attempt, c.rootOnly); err != nil || now != restart.Attempt {
			return errors.New("the attempt to restart is no longer the one recorded")
		}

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

// ended runs an attempt up and then ends it, its command recording end where it is given:
// the supervisor sees both.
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

// ticks steps the supervisor n times, a tick apart, as its run does.
func (sv *supervised) ticks(ctx context.Context, n int) {
	for range n {
		sv.s.step(ctx)
		time.Sleep(superviseEvery)
	}
}

func (sv *supervised) record(t *testing.T) (agentSupervision, error) {
	t.Helper()

	return readSupervision(sv.c.supervision, sv.c.rootOnly)
}

func (sv *supervised) attempt(t *testing.T) string {
	t.Helper()

	now, err := readAttempt(sv.c.attempt, sv.c.rootOnly)
	if err != nil {
		t.Fatal(err)
	}

	return now
}

// leftAlone asserts the supervisor recorded the attempt that runs as the session's alone, its
// count of restarts kept.
func (sv *supervised) leftAlone(t *testing.T, count int) {
	t.Helper()

	if r, err := sv.record(t); err != nil || r.Phase != phaseRunning || r.Restarts != count ||
		r.Attempt != sv.attempt(t) {
		t.Errorf("the supervisor's record is %+v (%v), want the session's alone for %s, %d restarts counted", r, err,
			sv.attempt(t), count)
	}
}

func (sv *supervised) reloaded() []time.Time {
	sv.mu.Lock()
	defer sv.mu.Unlock()

	return slices.Clone(sv.reloads)
}

// AN AGENT THAT CRASHED IS STARTED AGAIN, ONCE ITS BACK-OFF HAS PASSED, BY ITS UNIT'S RELOAD
// (#1391): the restart is recorded before anything waits on it, asked of the attempt the
// supervisor judged, and the new attempt is recorded running, one restart counted. The request
// its workspace's start wrote is never touched.
func TestACrashedAgentIsStartedAgainOnItsConversation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		request, err := os.ReadFile(sv.s.request)
		if err != nil {
			t.Fatal(err)
		}

		crashed := sv.ended(t, &agentExit{Signal: 11})
		from := time.Now()

		sv.s.step(t.Context())

		r, err := sv.record(t)
		if err != nil || r.Attempt != crashed.id || r.Phase != phaseRestarting || r.Exit != guestagentstate.ExitCrashed ||
			r.Restarts != 1 || !r.Due.Equal(from.Add(restartBackOff)) {
			t.Fatalf("once the crash was seen the record is %+v (%v), want a restart due in %v", r, err, restartBackOff)
		}

		sv.ticks(t.Context(), 4)

		if got := sv.reloaded(); len(got) != 1 || got[0].Sub(from) != restartBackOff {
			t.Fatalf("the unit was reloaded at %v, want once, %v after the crash was seen", got, restartBackOff)
		}

		if restart, err := readRestart(sv.s.restartFile, sv.c.rootOnly); err != nil || restart.Attempt != crashed.id {
			t.Errorf("the restart asked is %+v (%v), want the crashed attempt's", restart, err)
		}

		now := sv.attempt(t)
		if r, err := sv.record(t); err != nil || r.Attempt != now || now == crashed.id || r.Phase != phaseRunning ||
			r.Restarts != 1 {
			t.Errorf("the record is %+v (%v), want the new attempt %s running, one restart counted", r, err, now)
		}

		if raw, err := os.ReadFile(sv.s.request); err != nil || !bytes.Equal(raw, request) {
			t.Errorf("the workspace's request was changed to %q (%v)", raw, err)
		}

		// ITS SESSION UP, nothing more is asked of it.
		sv.ticks(t.Context(), 5)

		if got := sv.reloaded(); len(got) != 1 {
			t.Errorf("a running agent was reloaded again: %v", got)
		}
	})
}

// AN AGENT THAT ENDED IS SEEN TO END EVEN WHILE SOMETHING IT STARTED RUNS ON IN ITS UNIT (a
// server it ran in the background), which keeps the unit's cgroup populated: its command's
// record of its end decides; and an agent that ran and recorded nothing is never judged while
// its session is up, nor while it cannot be told.
func TestAnAgentThatLeftAProcessRunningIsSeenToEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		a := started(t, sv.c)
		withEvents(t, sv.c, "populated 1\n")
		sv.ticks(t.Context(), 3)

		withEvents(t, sv.c, "populated 2\n")
		sv.ticks(t.Context(), 3)

		if _, err := sv.record(t); !errors.Is(err, os.ErrNotExist) || len(sv.reloaded()) != 0 {
			t.Fatalf("an agent whose session is up, or cannot be told, was judged (%v, %d reloads)", err,
				len(sv.reloaded()))
		}

		withEvents(t, sv.c, "populated 1\n")

		if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id, Code: 1}); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 4)

		if got := sv.reloaded(); len(got) != 1 {
			t.Errorf("an agent that crashed beside a process it left running was reloaded %d times, want once", len(got))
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
				noForks(t)

				sv := newSupervised(t)
				sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "w", Conversation: c.conversation})

				a := sv.ended(t, c.end)
				sv.ticks(t.Context(), 40)

				if got := sv.reloaded(); len(got) != 0 {
					t.Errorf("the agent was started again %d times", len(got))
				}

				if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseExited || r.Exit != c.exit {
					t.Errorf("the record is %+v (%v), want %s exited %s", r, err, a.id, c.exit)
				}
			})
		})
	}
}

// WHAT THE SUPERVISOR CANNOT TELL IT JUDGES AGAIN, never as an answer and never charged: a
// request it cannot read is no request that named no conversation, a record it cannot write
// decides nothing, and a settle's marker it cannot look up starts nothing.
func TestWhatTheSupervisorCannotTellIsJudgedAgain(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		break_, mend func(t *testing.T, sv *supervised)
	}{
		"its request": {
			break_: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.Rename(sv.s.request, sv.s.request+".away"); err != nil {
					t.Fatal(err)
				}
			},
			mend: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.Rename(sv.s.request+".away", sv.s.request); err != nil {
					t.Fatal(err)
				}
			},
		},
		"its record": {
			break_: func(t *testing.T, sv *supervised) {
				t.Helper()

				sv.s.c.supervision = filepath.Join(filepath.Dir(sv.c.state), "missing", "agent-supervision")
			},
			mend: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.Mkdir(filepath.Dir(sv.s.c.supervision), 0o755); err != nil {
					t.Fatal(err)
				}

				sv.c.supervision = sv.s.c.supervision
			},
		},
		"its predecessor's record": {
			break_: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.WriteFile(sv.c.supervision, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			mend: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.Remove(sv.c.supervision); err != nil {
					t.Fatal(err)
				}
			},
		},
		"a settle's marker": {
			break_: func(t *testing.T, sv *supervised) {
				t.Helper()

				blocker := filepath.Join(filepath.Dir(sv.c.state), "blocker")
				if err := os.WriteFile(blocker, nil, 0o644); err != nil {
					t.Fatal(err)
				}

				sv.s.marker = filepath.Join(blocker, "agent-settled")
			},
			mend: func(t *testing.T, sv *supervised) {
				t.Helper()

				if err := os.Remove(filepath.Dir(sv.s.marker)); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				c.break_(t, sv)
				sv.ended(t, &agentExit{Code: 1})
				sv.ticks(t.Context(), 10)

				if got := sv.reloaded(); len(got) != 0 || sv.s.restarts != 0 || sv.s.pending != nil {
					t.Fatalf("what could not be told was acted on: %d reloads, %d restarts counted", len(got),
						sv.s.restarts)
				}

				c.mend(t, sv)
				sv.ticks(t.Context(), 4)

				if got := sv.reloaded(); len(got) != 1 || sv.s.restarts != 1 {
					t.Errorf("once it could be told the agent was reloaded %d times with %d restarts counted, want "+
						"once, the first", len(got), sv.s.restarts)
				}
			})
		})
	}
}

// NOTHING THE SUPERVISOR DID NOT SEE END ON ITS OWN IS RESTARTED: a crash with its unit stopped
// or failed by someone else is left at once to the session alone; one with its unit moving is
// asked again, never judged; one under another start is that start's.
func TestAnEndSomethingElseCausedIsNotRestarted(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(t *testing.T, sv *supervised){
		"its unit stopped": func(_ *testing.T, sv *supervised) { sv.state = "inactive" },
		"its unit failed":  func(_ *testing.T, sv *supervised) { sv.state = "failed" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				sv.ended(t, &agentExit{Code: 1})
				change(t, sv)
				sv.ticks(t.Context(), 40)

				if got := sv.reloaded(); len(got) != 0 {
					t.Errorf("the agent was started again %d times", len(got))
				}

				// LEFT AT ONCE, never a restart decided and then let go of.
				sv.leftAlone(t, 0)

				if sv.s.restarts != 0 || sv.s.pending != nil {
					t.Errorf("a restart was decided: %d counted", sv.s.restarts)
				}
			})
		})
	}
}

// AN END UNDER A SETTLE IS THE SETTLE'S WHILE ITS MARKER HOLDS: nothing is decided of it, nothing
// written to the marker or the record, and nothing started; once a refused removal's start has
// taken the marker (an idle one starts nothing), the end is judged as any other: a crash started
// again, the settle's own terminate a stop.
func TestAnEndUnderASettleIsTheSettles(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		marker  string
		exit    agentExit
		reloads int
		phase   string
	}{
		"a crash the settle found ended": {marker: "4102444800 idle\n", exit: agentExit{Code: 1}, reloads: 1,
			phase: phaseRunning},
		// THE SETTLE'S OWN TERMINATE is the session's alone, whose refused removal's start follows.
		"the settle's own terminate": {marker: "4102444800\n", exit: agentExit{Code: 143, Stopped: true},
			phase: phaseRunning},
		// A STOP UNDER A SETTLE THAT FOUND THE AGENT ENDED was no stop of the settle's (#1463).
		"a stop under a settle that found it ended": {marker: "4102444800 idle\n",
			exit: agentExit{Code: 143, Stopped: true}, phase: phaseExited},
		"an exit under a settle that ended it": {marker: "4102444800\n", exit: agentExit{},
			phase: phaseExited},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)

				if err := os.WriteFile(sv.s.marker, []byte(c.marker), 0o644); err != nil {
					t.Fatal(err)
				}

				sv.ended(t, &c.exit)
				sv.ticks(t.Context(), 40)

				if got := sv.reloaded(); len(got) != 0 || sv.s.restarts != 0 {
					t.Errorf("under a settle the agent was started again %d times, %d counted", len(got), sv.s.restarts)
				}

				if r, err := sv.record(t); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("under a settle the supervisor recorded %+v (%v), want nothing", r, err)
				}

				if raw, err := os.ReadFile(sv.s.marker); err != nil || string(raw) != c.marker {
					t.Errorf("the settle's marker is %q (%v), want it as the settle wrote it", raw, err)
				}

				// A REFUSED REMOVAL'S START TAKES THE MARKER.
				if err := os.Remove(sv.s.marker); err != nil {
					t.Fatal(err)
				}

				sv.ticks(t.Context(), 4)

				if got := sv.reloaded(); len(got) != c.reloads {
					t.Errorf("once the settle let go the agent was started again %d times, want %d", len(got), c.reloads)
				}

				if r, err := sv.record(t); err != nil || r.Phase != c.phase {
					t.Errorf("once the settle let go the record is %+v (%v), want %s", r, err, c.phase)
				}
			})
		})
	}
}

// A SETTLE'S MARKER PAST ITS DEADLINE IS NO SETTLE'S: an end it held is judged once it lapses, so no
// agent is held dead past it.
func TestALapsedSettleHoldsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)

		deadline := time.Now().Add(20 * time.Second).Unix()
		if err := os.WriteFile(sv.s.marker, []byte(strconv.FormatInt(deadline, 10)+" idle\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sv.ended(t, &agentExit{Code: 1})
		sv.ticks(t.Context(), 10)

		if got := sv.reloaded(); len(got) != 0 {
			t.Fatalf("a restart was asked under a settle that held: %v", got)
		}

		sv.ticks(t.Context(), 20)

		if got := sv.reloaded(); len(got) != 1 {
			t.Errorf("once the settle's marker lapsed the agent was started again %d times, want once", len(got))
		}
	})
}

// A RESTART A SETTLE HELD BACK IS ASKED AGAIN ONCE THE SETTLE LETS GO, CHARGED NOTHING MORE
// (#1463): a settle that came after the supervisor's check and before its reload's start holds the
// start back, which answers the supervisor's request beside its restart and owes the settle
// nothing; a settle that holds as the reload returns may have ended that start before it could
// answer, and is taken the same way. A reload that began nothing otherwise is one more end, charged.
func TestARestartASettleHeldBackIsAskedAgainUncharged(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		// answers is the start answering its request held, garbles it answering what cannot be read;
		// settles a settle's marker left holding, signals a settle's note that it signalled the unit;
		// stale an answer left from an earlier request.
		answers, garbles, settles, signals, stale, signalsAfter bool
		// reloads is how many reloads the supervisor asks over the case, charged how many restarts.
		reloads, charged int
	}{
		"its start answered, the settle gone at once": {answers: true, reloads: 2, charged: 1},
		"a settle that holds, its start unanswered":   {settles: true, reloads: 2, charged: 1},
		"both":                      {answers: true, settles: true, reloads: 2, charged: 1},
		"neither, a reload refused": {reloads: 2, charged: 2},
		// AN ANSWER THAT CANNOT BE READ may say it was held: charged nothing.
		"an answer that cannot be read": {garbles: true, reloads: 2, charged: 1},
		// A SETTLE THAT SIGNALLED THE UNIT AS THE START RAN may have ended it before it could answer.
		"a settle that signalled as it ran": {signals: true, reloads: 2, charged: 1},
		// A SETTLE THAT SIGNALLED ONCE THE RELOAD HAD ANSWERED cut nothing of it short.
		"a settle that signalled after it answered": {signalsAfter: true, reloads: 2, charged: 2},
		// AN ANSWER LEFT FROM AN EARLIER REQUEST never stands for this one, whatever it says.
		"an answer left from before": {stale: true, reloads: 2, charged: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				recovered := sv.start

				if c.stale {
					if err := os.WriteFile(heldPath(sv.s.restartFile), []byte("{"), 0o644); err != nil {
						t.Fatal(err)
					}
				}

				sv.start = func() error {
					if c.signals {
						if err := writeRootRecord(sv.s.settleNote, agentSettleEnded{At: time.Now().UTC()}); err != nil {
							return err
						}
					}

					if c.settles {
						if err := os.WriteFile(sv.s.marker, []byte("4102444800 idle\n"), 0o644); err != nil {
							return err
						}
					}

					if c.garbles {
						if err := os.WriteFile(heldPath(sv.s.restartFile), []byte("{"), 0o644); err != nil {
							return err
						}
					}

					if c.answers {
						r, err := readRestart(sv.s.restartFile, sv.c.rootOnly)
						if err != nil {
							return err
						}

						r.Held = true

						if err := writeRootRecord(heldPath(sv.s.restartFile), r); err != nil {
							return err
						}
					}

					sv.start = recovered

					return errors.New("held back by a settle")
				}

				sv.ended(t, &agentExit{Code: 1})

				// THE FIRST RESTART, ASKED ONCE ITS BACK-OFF HAS PASSED: its reload answers at once.
				for len(sv.reloaded()) == 0 {
					sv.s.step(t.Context())
					time.Sleep(superviseEvery)
				}

				if c.signalsAfter {
					time.Sleep(time.Millisecond)

					if err := writeRootRecord(sv.s.settleNote, agentSettleEnded{At: time.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
				}

				sv.ticks(t.Context(), 1)

				if got := sv.reloaded(); len(got) != 1 && (len(got) != 2 || c.settles) {
					t.Fatalf("the restart was asked %d times before the settle", len(got))
				}

				// UNDER THE SETTLE nothing more is asked, and the restart stays pending.
				if c.settles {
					sv.ticks(t.Context(), 40)

					if got := sv.reloaded(); len(got) != 1 || sv.s.restarts != 1 {
						t.Errorf("under the settle the agent was reloaded %d times with %d counted, want once, the "+
							"first", len(got), sv.s.restarts)
					}

					if r, err := sv.record(t); err != nil || r.Phase != phaseRestarting || r.Restarts != 1 {
						t.Errorf("under the settle the record is %+v (%v), want the restart still pending", r, err)
					}

					if err := os.Remove(sv.s.marker); err != nil {
						t.Fatal(err)
					}
				}

				sv.ticks(t.Context(), 8)

				if got := sv.reloaded(); len(got) != c.reloads || sv.s.restarts != c.charged {
					t.Errorf("the agent was reloaded %d times with %d counted, want %d with %d", len(got),
						sv.s.restarts, c.reloads, c.charged)
				}

				sv.leftAlone(t, c.charged)
			})
		})
	}
}

// A STOP THE SUPERVISOR SAW LATE IS STILL THE SETTLE'S WHERE THE SETTLE NAMED ITS ATTEMPT (#1463):
// a supervisor that missed the marker, or one started again since, never reports exited an agent a
// refused removal's start is about to bring back.
func TestAStopASettleNamedIsTheSettlesHoweverLateItIsSeen(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ named, stopped bool }{
		"named by the settle": {named: true}, "named by nothing": {},
		// A PERSON'S STOP OF THE UNIT within the settle's window is never the settle's.
		"named, the unit stopped": {named: true, stopped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			named := c.named && !c.stopped

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				if c.stopped {
					sv.state = unitInactive
				}
				a := sv.ended(t, nil)

				if c.named {
					if err := writeRootRecord(sv.s.settleNote, agentSettleEnded{At: time.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
				}

				end := agentExit{Attempt: a.id, Code: 143, Stopped: true, At: time.Now().UTC()}
				if err := writeAgentExit(sv.c.state, end); err != nil {
					t.Fatal(err)
				}

				sv.ticks(t.Context(), 3)

				want := phaseExited
				if named {
					want = phaseRunning
				}

				if r, err := sv.record(t); err != nil || r.Phase != want || len(sv.reloaded()) != 0 {
					t.Errorf("the record is %+v (%v) with %d reloads, want %s and none", r, err, len(sv.reloaded()),
						want)
				}
			})
		})
	}
}

// A RESTART WAITS OUT A SETTLE THAT CAME WHILE IT WAITED: nothing is reloaded, and nothing written
// to the marker, while it holds, and the restart is asked once it is gone.
func TestARestartWaitsOutASettle(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.ended(t, &agentExit{Code: 1})
		sv.s.step(t.Context())

		if err := os.WriteFile(sv.s.marker, []byte("4102444800 idle\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 40)

		if got := sv.reloaded(); len(got) != 0 {
			t.Fatalf("a restart was asked under a settle: %v", got)
		}

		if r, err := sv.record(t); err != nil || r.Phase != phaseRestarting || r.Restarts != 1 {
			t.Errorf("under the settle the record is %+v (%v), want the restart still pending", r, err)
		}

		if raw, err := os.ReadFile(sv.s.marker); err != nil || string(raw) != "4102444800 idle\n" {
			t.Errorf("the settle's marker is %q (%v), want it as the settle wrote it", raw, err)
		}

		if err := os.Remove(sv.s.marker); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 3)

		if got := sv.reloaded(); len(got) != 1 || sv.s.restarts != 1 {
			t.Errorf("once the settle let go the agent was reloaded %d times with %d counted, want once, the first",
				len(got), sv.s.restarts)
		}
	})
}

// AN END ITS COMMAND RECORDED AS ITS OWNER'S AFTER IT WAS FIRST LOOKED FOR is still its owner's:
// it is read again once the session is seen down, so an /exit is never taken for a crash, under a
// settle that found no agent or once it lets go.
func TestAnExitRecordedAsTheSessionEndsIsTheOwners(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)

		if err := os.WriteFile(sv.s.marker, []byte("4102444800 idle\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		a := sv.ended(t, nil)

		// THE RECORD LANDS AS THE SESSION IS READ, after the step looked for it.
		read := sv.s.c.readEvents
		sv.s.c.readEvents = func(unit string, limit int) ([]byte, error) {
			if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id}); err != nil {
				t.Fatal(err)
			}

			return read(unit, limit)
		}

		sv.ticks(t.Context(), 10)

		if got := sv.reloaded(); len(got) != 0 {
			t.Errorf("an agent its owner exited was started again: %v", got)
		}

		if raw, err := os.ReadFile(sv.s.marker); err != nil || string(raw) != "4102444800 idle\n" {
			t.Errorf("the settle's marker is %q (%v), want it left idle", raw, err)
		}

		// ONCE THE SETTLE LETS GO, the owner's exit is said.
		if err := os.Remove(sv.s.marker); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 3)

		if r, err := sv.record(t); err != nil || r.Phase != phaseExited || r.Exit != guestagentstate.ExitDeliberate ||
			len(sv.reloaded()) != 0 {
			t.Errorf("once the settle let go the record is %+v (%v), want exited, deliberate, nothing started", r, err)
		}
	})
}

// AN ATTEMPT TAKEN UP AFTER A PENDING RESTART IS JUDGED even when it recorded nothing and was never
// seen up: a successor that lost whether it asked the reload still judges a start whose session
// never ran.
func TestAnAttemptTakenUpAfterARestartIsJudged(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		a := started(t, sv.c)
		withEvents(t, sv.c, "populated 0\n")

		if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: strings.Repeat("0", 32),
			Phase: phaseRestarting, Exit: guestagentstate.ExitCrashed, Restarts: 1,
			Due: time.Now().Add(time.Second)}); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 10)

		if got := sv.reloaded(); len(got) != 1 {
			t.Fatalf("a start whose session never ran was reloaded %d times, want once", len(got))
		}

		if r, err := readRestart(sv.s.restartFile, sv.c.rootOnly); err != nil || r.Attempt != a.id {
			t.Errorf("the restart asked is %+v (%v), want of the attempt taken up", r, err)
		}
	})
}

// A UNIT SYSTEMD IS MOVING IS ASKED AGAIN, never judged while it moves: once it is active the
// crash is started again, once it settles stopped it is left.
func TestAMovingUnitIsAskedAgain(t *testing.T) {
	t.Parallel()

	for _, moving := range []string{"deactivating", "reloading", "activating"} {
		t.Run(moving, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				sv.state = moving
				a := sv.ended(t, &agentExit{Code: 1})
				sv.ticks(t.Context(), 10)

				if _, err := sv.record(t); !errors.Is(err, os.ErrNotExist) || sv.s.judged == a.id ||
					len(sv.reloaded()) != 0 {
					t.Fatalf("a unit %s was judged (%v, judged %t, %d reloads)", moving, err, sv.s.judged == a.id,
						len(sv.reloaded()))
				}

				sv.mu.Lock()
				sv.state = unitActive
				sv.mu.Unlock()

				sv.ticks(t.Context(), 4)

				if got := sv.reloaded(); len(got) != 1 {
					t.Errorf("once its unit was active again the agent was started %d times, want once", len(got))
				}
			})
		})
	}
}

// AN END WHOSE RECORD CANNOT BE READ IS NEVER TAKEN FOR A CRASH: the record may say its owner
// chose it, so nothing is decided until it reads.
func TestAnUnreadableEndIsNoCrash(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		a := sv.ended(t, nil)

		if err := os.Mkdir(filepath.Join(sv.c.state, exitName(a.id)), 0o755); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 10)

		if _, err := sv.record(t); !errors.Is(err, os.ErrNotExist) || sv.s.restarts != 0 || len(sv.reloaded()) != 0 {
			t.Fatalf("an end that could not be read was judged (%v, %d counted)", err, sv.s.restarts)
		}

		if err := os.Remove(filepath.Join(sv.c.state, exitName(a.id))); err != nil {
			t.Fatal(err)
		}

		if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id}); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 4)

		if r, err := sv.record(t); err != nil || r.Phase != phaseExited || r.Exit != guestagentstate.ExitDeliberate ||
			len(sv.reloaded()) != 0 {
			t.Errorf("once it read, the record is %+v (%v), want exited deliberate, nothing started", r, err)
		}
	})
}

// A UNIT WHOSE STATE COULD NOT BE TOLD IS JUDGED AGAIN, never given up on: once systemd answers
// active, the crash is started again.
func TestAnUntoldUnitIsJudgedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.stateErr = errors.New("systemd did not answer")
		sv.ended(t, &agentExit{Code: 1})
		sv.ticks(t.Context(), 5)

		if got := sv.reloaded(); len(got) != 0 || sv.s.restarts != 0 {
			t.Fatalf("a unit that could not be told was acted on: %d reloads, %d counted", len(got), sv.s.restarts)
		}

		sv.mu.Lock()
		sv.stateErr = nil
		sv.mu.Unlock()

		sv.ticks(t.Context(), 4)

		if got := sv.reloaded(); len(got) != 1 {
			t.Errorf("the agent was started again %d times, want once systemd answered", len(got))
		}
	})
}

// A CRASH LOOP ENDS: an agent whose every start ends at once is started again at most
// MaxRestarts times, each after twice the wait before it, never a tight loop, and is then left
// exited with its count; a reload whose start began no attempt is one more end.
func TestACrashLoopIsBackedOffAndEnds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ began, recorded bool }{
		"each start ends at once":         {began: true, recorded: true},
		"each start's session never runs": {began: true},
		"no start begins":                 {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)

				sv.start = func() error {
					if c.began {
						a := started(t, sv.c)
						if c.recorded {
							if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id, Code: 1}); err != nil {
								t.Fatal(err)
							}
						}
					}

					return errors.New("the agent's session ended as it started")
				}

				sv.ended(t, &agentExit{Code: 1})
				from := time.Now()
				sv.ticks(t.Context(), 200)

				got := sv.reloaded()
				if len(got) != guestagentstate.MaxRestarts {
					t.Fatalf("the agent was started again %d times, want %d", len(got), guestagentstate.MaxRestarts)
				}

				// EACH AT LEAST ITS BACK-OFF AFTER THE END BEFORE IT, which a tick or two of judging
				// follows.
				prev := from
				for i, at := range got {
					if wait := at.Sub(prev); wait < restartBackOff<<i || wait > restartBackOff<<i+3*superviseEvery {
						t.Errorf("restart %d came %v after the end before it, want %v and a tick or two", i+1, wait,
							restartBackOff<<i)
					}

					prev = at
				}

				exit := guestagentstate.ExitCrashed
				if c.began && !c.recorded {
					exit = guestagentstate.ExitUnknown
				}

				if r, err := sv.record(t); err != nil || r.Attempt != sv.attempt(t) || r.Phase != phaseExited ||
					r.Exit != exit || r.Restarts != guestagentstate.MaxRestarts {
					t.Errorf("the record is %+v (%v), want the last attempt exited, crashed, %d restarts", r, err,
						guestagentstate.MaxRestarts)
				}
			})
		})
	}
}

// A RESTART IS ASKED ONCE: a reload whose outcome cannot be read back is read again, never asked
// again; and an end its command recorded as its own choice while the restart waited is no crash.
func TestARestartIsAskedOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.ended(t, &agentExit{Code: 1})

		sv.start = func() error {
			// THE ATTEMPT UNREADABLE AFTER THE RELOAD: a directory in its place.
			if err := os.Remove(sv.c.attempt); err != nil {
				t.Fatal(err)
			}

			return os.Mkdir(sv.c.attempt, 0o755)
		}

		sv.ticks(t.Context(), 10)

		if got := sv.reloaded(); len(got) != 1 {
			t.Errorf("a restart whose outcome could not be read was asked %d times, want once", len(got))
		}
	})

	// A RELOAD THAT ANSWERED AND BEGAN NO ATTEMPT is one more end, backed off as every other: never
	// asked again at the next step.
	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.ended(t, &agentExit{Code: 1})
		sv.start = func() error { return nil }

		sv.ticks(t.Context(), 30)

		got := sv.reloaded()
		if len(got) < 2 || got[1].Sub(got[0]) < restartBackOff<<1 {
			t.Errorf("a reload that began no attempt was asked again at %v, want the second only after %v", got,
				restartBackOff<<1)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		a := sv.ended(t, nil)
		sv.s.step(t.Context())

		if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id}); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), 10)

		if got := sv.reloaded(); len(got) != 0 {
			t.Errorf("an agent whose command recorded /exit while its restart waited was started again: %v", got)
		}

		if r, err := sv.record(t); err != nil || r.Phase != phaseExited || r.Exit != guestagentstate.ExitDeliberate {
			t.Errorf("the record is %+v (%v), want exited, deliberate", r, err)
		}
	})
}

// WHAT COMES WHILE A RESTART WAITS DECIDES: a settle is handed the start (a refused removal
// gives it), a stopped or failed unit stays so, another start is the one that runs, under the
// count so far; and nothing is reloaded.
func TestWhatComesWhileARestartWaitsDecides(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		during func(t *testing.T, sv *supervised)
		record string
	}{
		"another start": {during: func(t *testing.T, sv *supervised) {
			t.Helper()
			started(t, sv.c)
			withEvents(t, sv.c, "populated 1\n")
		}, record: phaseRunning},
		"its unit stopped": {during: func(_ *testing.T, sv *supervised) {
			sv.mu.Lock()
			sv.state = "inactive"
			sv.mu.Unlock()
		}},
		"its unit failed": {during: func(_ *testing.T, sv *supervised) {
			sv.mu.Lock()
			sv.state = "failed"
			sv.mu.Unlock()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				sv.ended(t, &agentExit{Code: 1})
				sv.s.step(t.Context())

				if r, err := sv.record(t); err != nil || r.Phase != phaseRestarting || r.Restarts != 1 {
					t.Fatalf("during the back-off the record is %+v (%v), want restarting", r, err)
				}

				c.during(t, sv)
				sv.ticks(t.Context(), 40)

				if got := sv.reloaded(); len(got) != 0 {
					t.Errorf("the agent was started again %d times", len(got))
				}

				// THE SESSION'S ALONE, THE COUNT KEPT: of the new attempt, for another start.
				sv.leftAlone(t, 1)

				if r, err := sv.record(t); err == nil && c.record != "" && r.Attempt != sv.attempt(t) {
					t.Errorf("the record is %+v, want the new attempt's", r)
				}
			})
		})
	}
}

// RESTARTS STOP COUNTING ONLY ONCE AN ATTEMPT STAYS UP TEN MINUTES, so an agent that crashes
// once a day is started again every time, and one that crashes a minute after each start is
// not started again past the limit.
func TestRestartsStopCountingOnlyOnceAnAttemptStaysUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.ended(t, &agentExit{Code: 1})
		sv.ticks(t.Context(), 4)

		sv.ticks(t.Context(), int((agentStable-2*superviseEvery)/superviseEvery))

		if r, err := sv.record(t); err != nil || r.Restarts != 1 {
			t.Fatalf("before the attempt stayed up ten minutes the record is %+v (%v), want one restart", r, err)
		}

		sv.ticks(t.Context(), 3)

		if r, err := sv.record(t); err != nil || r.Attempt != sv.attempt(t) || r.Restarts != 0 {
			t.Errorf("after the attempt stayed up the record is %+v (%v), want no restarts counted", r, err)
		}
	})

	// A STRETCH IT COULD NOT SEE BREAKS THE TEN MINUTES: an end record, or the attempt, it could not
	// read for a moment starts the stretch again.
	for _, broken := range []string{"its end record", "its attempt"} {
		synctest.Test(t, func(t *testing.T) {
			noForks(t)

			sv := newSupervised(t)
			sv.ended(t, &agentExit{Code: 1})
			sv.ticks(t.Context(), 4)

			sv.ticks(t.Context(), int((agentStable-time.Minute)/superviseEvery))

			path := filepath.Join(sv.c.state, exitName(sv.attempt(t)))
			if broken == "its attempt" {
				path = sv.c.attempt
			}

			raw, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}

			sv.ticks(t.Context(), 2)

			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			if raw != nil {
				if err := os.WriteFile(path, raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			sv.ticks(t.Context(), int(2*time.Minute/superviseEvery))

			if r, err := sv.record(t); err != nil || r.Restarts != 1 {
				t.Errorf("ten minutes broken by %s unread cleared the count: %+v (%v)", broken, r, err)
			}
		})
	}

	// A RESET THAT CANNOT BE RECORDED KEEPS THE COUNT, whatever it is, so a successor never counts
	// from nothing.
	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.s.restarts = 3
		sv.ended(t, &agentExit{Code: 1})
		sv.ticks(t.Context(), 4)

		if err := os.Remove(sv.c.supervision); err != nil {
			t.Fatal(err)
		}

		if err := os.Mkdir(sv.c.supervision, 0o755); err != nil {
			t.Fatal(err)
		}

		sv.ticks(t.Context(), int(agentStable/superviseEvery)+2)

		if sv.s.restarts != 4 {
			t.Errorf("a reset that could not be recorded left %d restarts counted, want the four kept", sv.s.restarts)
		}
	})
}

// A SUPERVISOR STARTED AGAIN TAKES UP ITS PREDECESSOR'S RECORD: its count, whatever attempt
// runs, and a restart it was waiting on, asked when it was due and charged nothing more; a
// restart of an attempt that no longer runs is let go of.
func TestASuccessorTakesUpItsPredecessorsRecord(t *testing.T) {
	t.Parallel()

	for name, other := range map[string]bool{"its attempt": false, "another attempt": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				a := started(t, sv.c)
				withEvents(t, sv.c, "populated 0\n")

				// ANOTHER ATTEMPT THAT RUNS, whose own session is up.
				id := a.id
				if other {
					id = strings.Repeat("0", 32)
					withEvents(t, sv.c, "populated 1\n")
				}

				due := time.Now().Add(5 * time.Second)
				if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: id, Phase: phaseRestarting,
					Exit: guestagentstate.ExitCrashed, Restarts: 3, Due: due}); err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})

				go func() {
					defer close(done)
					sv.s.run(ctx)
				}()

				time.Sleep(10 * time.Second)
				synctest.Wait()
				cancel()
				<-done

				got := sv.reloaded()

				switch r, err := sv.record(t); {
				case !other && (len(got) != 1 || got[0].Before(due) || got[0].Sub(due) > superviseEvery):
					t.Errorf("the successor reloaded at %v, want once, when its predecessor's restart was due %v", got,
						due)
				case other && len(got) != 0:
					t.Errorf("a restart of an attempt that no longer runs was asked: %v", got)
				case err != nil || r.Restarts != 3 || r.Attempt != sv.attempt(t) || r.Phase != phaseRunning:
					t.Errorf("the record is %+v (%v), want the attempt that runs, three restarts counted", r, err)
				}
			})
		})
	}
}

// THE SUPERVISOR'S RECORD IS READ STRICTLY: root's alone, reached without a link, within its
// bound, of a phase, an exit beside it from the set, a restart's time beside a restart alone,
// and a count within the limit.
func TestTheSupervisorsRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-supervision")
	yes := func(os.FileInfo) bool { return true }
	attempt := strings.Repeat("ab", 16)
	due := time.Date(2026, 12, 4, 9, 0, 2, 0, time.UTC)

	for name, r := range map[string]agentSupervision{
		"running with an exit":       {Attempt: attempt, Phase: phaseRunning, Exit: guestagentstate.ExitCrashed},
		"running with a due time":    {Attempt: attempt, Phase: phaseRunning, Due: due},
		"restarting a deliberate":    {Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitDeliberate, Restarts: 1, Due: due},
		"restarting a stop":          {Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitStopped, Restarts: 1, Due: due},
		"restarting uncounted":       {Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitCrashed, Due: due},
		"restarting with no time":    {Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitCrashed, Restarts: 1},
		"exited with no exit":        {Attempt: attempt, Phase: phaseExited},
		"exited outside the set":     {Attempt: attempt, Phase: phaseExited, Exit: "eaten"},
		"a phase it lacks":           {Attempt: attempt, Phase: "paused"},
		"restarts past the limit":    {Attempt: attempt, Phase: phaseExited, Exit: guestagentstate.ExitCrashed, Restarts: 6},
		"restarts below none":        {Attempt: attempt, Phase: phaseExited, Exit: guestagentstate.ExitCrashed, Restarts: -1},
		"an attempt that is not one": {Attempt: "x", Phase: phaseRunning},
	} {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := readSupervision(path, yes); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}

	good := agentSupervision{Attempt: attempt, Phase: phaseRestarting, Exit: guestagentstate.ExitUnknown, Restarts: 2,
		Due: due, At: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	if err := writeRootRecord(path, good); err != nil {
		t.Fatal(err)
	}

	if got, err := readSupervision(path, yes); err != nil || got != good {
		t.Errorf("a good record read back as %+v (%v)", got, err)
	}

	if _, err := readSupervision(path, func(os.FileInfo) bool { return false }); err == nil {
		t.Error("a record not root's alone was read")
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	if _, err := readSupervision(link, yes); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a link was read: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, append(raw, []byte(strings.Repeat(" ", maxSupervision))...), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := readSupervision(path, yes); err == nil {
		t.Error("a record past its bound was read")
	}
}

// THE NEW ATTEMPT A RESTART BEGINS IS NEVER CREDITED WITH THE ENDED AGENT'S FINISHED: answered while
// the ended attempt is recorded, as its own, and gone the moment the restart's attempt is, its
// count of restarts kept.
func TestANewAttemptIsNeverCreditedWithTheOldFinished(t *testing.T) {
	t.Parallel()

	s := served(t)
	withEvents(t, s, "populated 0\n")

	ended := started(t, s)
	if err := writeAgentState(s.state, "finished", ended, hook("Stop", conversation),
		time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	if err := writeRootRecord(s.supervision, agentSupervision{Attempt: ended.id, Phase: phaseRestarting,
		Exit: guestagentstate.ExitCrashed, Restarts: 1, Due: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(s)(t.Context()); got.Session != guestagentstate.SessionRestarting ||
		got.State != guestagentstate.StateFinished {
		t.Fatalf("while the ended attempt is recorded the service answered %+v, want its finished, restarting", got)
	}

	// THE RESTART'S ATTEMPT, its start under way, the supervisor's record still the ended one's;
	// and the ended attempt's record left behind, as a clear that could not remove it leaves it.
	started(t, s)
	withEvents(t, s, "populated 1\n")

	if err := writeAgentState(s.state, "finished", ended, hook("Stop", conversation),
		time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	got := agentAnswer(s)(t.Context())
	if got != (guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateNone,
		Restarts: 1}) {
		t.Errorf("the new attempt answered %+v, want up with nothing recorded, one restart counted", got)
	}
}

// SYSTEMD IS ASKED FOR THE AGENT'S UNIT BY NAME, AND ITS WORD READ THREE WAYS: active with
// status 0, another state it names with any status, and anything else could not tell, never an
// inactive unit; and a restart is the unit's reload, whose refusal is said.
func TestTheUnitIsAskedOfSystemdByName(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		script string
		state  string
		err    bool
	}{
		"active":                 {script: "echo active", state: unitActive},
		"stopped":                {script: "echo inactive; exit 3", state: "inactive"},
		"failed":                 {script: "echo failed; exit 3", state: "failed"},
		"restarting":             {script: "echo deactivating; exit 3", state: "deactivating"},
		"active with a failure":  {script: "echo active; exit 1", err: true},
		"a word it has not":      {script: "echo sleeping", err: true},
		"nothing said":           {script: "exit 1", err: true},
		"its answer past bounds": {script: "printf 'inactive%80s\\n' ''; exit 3", err: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			systemctl := filepath.Join(dir, "systemctl")

			if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$@\" >\""+dir+"/args\"\n"+c.script+"\n"),
				0o755); err != nil {
				t.Fatal(err)
			}

			state, err := systemdUnit{systemctl: systemctl, unit: "x.service"}.state(t.Context())
			if (err != nil) != c.err || state != c.state {
				t.Errorf("the unit's state is %q (%v), want %q, could not tell %t", state, err, c.state, c.err)
			}

			if args, err := os.ReadFile(filepath.Join(dir, "args")); err != nil || string(args) != "is-active -- x.service\n" {
				t.Errorf("systemctl was asked %q (%v)", args, err)
			}
		})
	}

	if _, err := (systemdUnit{systemctl: filepath.Join(t.TempDir(), "absent"), unit: "x"}).state(t.Context()); err == nil {
		t.Error("a systemctl that could not run told a state")
	}

	for name, status := range map[string]string{"done": "0", "refused": "1"} {
		dir := t.TempDir()
		systemctl := filepath.Join(dir, "systemctl")

		if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$@\" >\""+dir+"/args\"\nexit "+status+"\n"),
			0o755); err != nil {
			t.Fatal(err)
		}

		err := systemdUnit{systemctl: systemctl, unit: "x.service"}.reload(t.Context())
		if (err != nil) != (status != "0") {
			t.Errorf("%s: the reload answered %v", name, err)
		}

		if args, err := os.ReadFile(filepath.Join(dir, "args")); err != nil ||
			string(args) != "reload --job-mode=fail -- x.service\n" {
			t.Errorf("%s: systemctl was asked %q (%v), want the unit's reload", name, args, err)
		}
	}
}

// A RESTART'S START ACTS ONLY ON THE ATTEMPT ITS SUPERVISOR JUDGED, still the one recorded,
// and is a resume of its conversation: its prompt dropped, its permission mode kept, said to
// be begun here where the request began it; a start that replaced the attempt meanwhile is
// never undone, and a start that named no conversation is not started again.
func TestARestartsStartActsOnlyOnTheAttemptItsSupervisorJudged(t *testing.T) {
	t.Parallel()

	c := served(t)
	a := started(t, c)
	restartFile := filepath.Join(filepath.Dir(c.state), "agent-restart")
	yes := func(os.FileInfo) bool { return true }

	begin := agentStartConfig{attempt: c.attempt, state: c.state, conversation: conversation,
		prompt: "Fix the flaky test.", permissionMode: "acceptEdits"}

	if _, _, err := restartOf(begin, restartFile, yes); err == nil {
		t.Error("a restart nobody asked was taken")
	}

	if err := writeRootRecord(restartFile, agentRestart{Attempt: a.id, Request: strings.Repeat("ab", 16)}); err != nil {
		t.Fatal(err)
	}

	got, _, err := restartOf(begin, restartFile, yes)
	if err != nil || !got.resume || !got.beganHere || got.prompt != "" ||
		got.permissionMode != "acceptEdits" || got.conversation != conversation {
		t.Errorf("a restart of a begun conversation is %+v (%v), want its resume, begun here, its mode and no "+
			"prompt", got, err)
	}

	resumed, _, err := restartOf(agentStartConfig{attempt: c.attempt, conversation: conversation, resume: true},
		restartFile, yes)
	if err != nil || !resumed.resume || resumed.beganHere {
		t.Errorf("a restart of a resumed conversation is %+v (%v), want its resume, not begun here", resumed, err)
	}

	if _, _, err := restartOf(agentStartConfig{attempt: c.attempt}, restartFile, yes); err == nil {
		t.Error("a start that named no conversation was started again")
	}

	if _, _, err := restartOf(begin, restartFile, func(os.FileInfo) bool { return false }); err == nil {
		t.Error("a restart not root's alone was taken")
	}

	// A SETTLE'S RESTART (#1463) of a start that named no conversation starts as its request says,
	// its own conversation as before, never asked a prompt; one that named one, whose agent ran, is
	// resumed.
	if err := writeAgentState(c.state, "working", a, hook("UserPromptSubmit", conversation), time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := writeRootRecord(restartFile, agentRestart{Attempt: a.id, Request: strings.Repeat("ab", 16),
		Settle: true}); err != nil {
		t.Fatal(err)
	}

	if fresh, _, err := restartOf(agentStartConfig{attempt: c.attempt, prompt: "Ask again."}, restartFile,
		yes); err != nil || fresh.resume || fresh.beganHere || fresh.prompt != "" {
		t.Errorf("a settle's restart of a start that named no conversation is %+v (%v), want it as its request "+
			"said, with no prompt", fresh, err)
	}

	if settled, _, err := restartOf(begin, restartFile, yes); err != nil || !settled.resume ||
		!settled.beganHere || settled.prompt != "" {
		t.Errorf("a settle's restart of a begun conversation is %+v (%v), want its resume", settled, err)
	}

	// ANOTHER START MEANWHILE: its attempt is the one recorded, and nothing undoes it.
	started(t, c)

	if replaced, _, err := restartOf(begin, restartFile, yes); err == nil {
		t.Errorf("a restart of an attempt another start replaced was taken: %+v", replaced)
	}

	// THE START TAKES IT UNDER ITS OWN LOCK, before it asks whether a session runs.
	body := agentStartBody(t)
	lock, restart, running := strings.Index(body, "lockAgentStart(ctx, c.attempt)"),
		strings.Index(body, "c, ticket, err = restartOf(c, *restart, startRoots)"), strings.Index(body,
			"agentRunning(ctx, c, account")

	// AND BEFORE THE SETTLE'S MARKER IS READ, so a restart it no longer owns owes a settle nothing.
	if early, hold := strings.Index(body, "restartOf(c, *restart, startRoots)"), strings.Index(body,
		"guestcheckout.HoldStart("); early < 0 || hold < 0 || early > hold {
		t.Errorf("agentStart judges its restart at %d, after the settle's marker at %d", early, hold)
	}

	if lock < 0 || restart < lock || running < restart {
		t.Errorf("agentStart takes a restart at %d, its lock at %d and asks for a session at %d; want the lock, the "+
			"restart, then the session", restart, lock, running)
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
// restarting, with none of the ended agent's record but its finished;
// exited, its last record kept; and nothing of another attempt's. A record it cannot read may
// say the agent's record is an ended agent's, so neither is told.
func TestTheServiceAnswersWhatTheSupervisorDecided(t *testing.T) {
	t.Parallel()

	recorded := guestagentstate.Answer{State: guestagentstate.StateFinished, Event: guestagentstate.EventStop,
		At: "2026-12-04T09:00:00Z"}

	with := func(session guestagentstate.Session, exit string, restarts int) guestagentstate.Answer {
		a := recorded
		a.Session, a.Exit, a.Restarts = session, exit, restarts

		return a
	}

	untold := guestagentstate.Answer{Session: guestagentstate.SessionUnknown, State: guestagentstate.StateUnknown}

	for name, c := range map[string]struct {
		events      string
		phase, exit string
		other       bool
		broken      bool
		again       int
		hookState   string
		want        guestagentstate.Answer
	}{
		// THE ENDED AGENT'S FINISHED, AS ITS OWN, while it is the attempt recorded.
		"restarting": {events: "populated 0\n", phase: phaseRestarting, exit: guestagentstate.ExitCrashed,
			want: with(guestagentstate.SessionRestarting, guestagentstate.ExitCrashed, 2)},
		// NEVER WHAT ELSE IT LAST DID, which a restarted agent does not.
		"restarting, its record working": {events: "populated 0\n", phase: phaseRestarting,
			exit: guestagentstate.ExitCrashed, hookState: "working",
			want: guestagentstate.Answer{Session: guestagentstate.SessionRestarting, State: guestagentstate.StateNone,
				Exit: guestagentstate.ExitCrashed, Restarts: 2}},
		// A RECORD IT COULD NOT READ MAY SAY THE ENDED AGENT FINISHED: nothing told, the count kept.
		"restarting, its record unread": {events: "populated 0\n", phase: phaseRestarting,
			exit: guestagentstate.ExitCrashed, hookState: "unreadable",
			want: guestagentstate.Answer{Session: guestagentstate.SessionUnknown, State: guestagentstate.StateUnknown,
				Restarts: 2}},
		"restarting, its cgroup untold": {events: "populated 2\n", phase: phaseRestarting,
			exit: guestagentstate.ExitUnknown, want: untold},
		"exited": {events: "populated 0\n", phase: phaseExited, exit: guestagentstate.ExitDeliberate,
			want: with(guestagentstate.SessionExited, guestagentstate.ExitDeliberate, 2)},
		"running": {events: "populated 1\n", phase: phaseRunning, want: with(guestagentstate.SessionUp, "", 0)},
		"running again": {events: "populated 1\n", phase: phaseRunning, again: 2,
			want: with(guestagentstate.SessionUp, "", 2)},
		"another attempt's": {events: "populated 0\n", phase: phaseExited, exit: guestagentstate.ExitCrashed,
			other: true, want: with(guestagentstate.SessionDown, "", 2)},
		"unreadable": {events: "populated 0\n", broken: true, want: untold},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := served(t)
			withEvents(t, s, c.events)

			a := started(t, s)

			state, event := "finished", "Stop"
			if c.hookState != "" {
				state, event = c.hookState, "UserPromptSubmit"
			}

			if c.hookState == "unreadable" {
				if err := os.WriteFile(filepath.Join(s.state, recordName(a.id)), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := writeAgentState(s.state, state, a, hook(event, conversation),
				time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}

			id, restarts, due := a.id, 0, time.Time{}
			if c.other {
				id = strings.Repeat("0", 32)
			}

			if c.phase != phaseRunning {
				restarts = 2
			}

			if c.again > 0 {
				restarts = c.again
			}

			if c.phase == phaseRestarting {
				due = time.Now().Add(time.Minute)
			}

			if c.broken {
				if err := os.WriteFile(s.supervision, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			} else if err := writeRootRecord(s.supervision, agentSupervision{Attempt: id, Phase: c.phase,
				Exit: c.exit, Restarts: restarts, Due: due}); err != nil {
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

// A RESTART OF A SCHEDULED RUN'S AGENT GOES ON WITH ITS TASK (#1464): the supervisor's and a
// settle's, whose resume carries billet's continuation; never an owner's, never a person's
// workspace's, and never where the agent that ended recorded the run finished.
func TestARestartOfAScheduledRunGoesOnUnlessItFinished(t *testing.T) {
	t.Parallel()

	task := "Fix the flaky test."

	for name, c := range map[string]struct {
		ticket   agentRestart
		task     string
		finished bool
		// forged has the finished record under the attempt's name say another attempt; unread
		// leaves the attempt's record unreadable; latch is a finish latched before ("another's",
		// one of an earlier attempt, or "unreadable").
		forged bool
		unread bool
		latch  string
		want   bool
	}{
		// A RUN WHOSE FINISH IS LATCHED, OR MAY BE, IS NEVER TOLD TO GO ON, whatever attempt ended now.
		"the supervisor's, a finish latched before": {task: task, latch: "another's"},
		"the supervisor's, a latch unreadable":      {task: task, latch: "unreadable"},
		// A RECORD THAT CANNOT BE READ MAY SAY IT FINISHED: could-not-tell sends nothing.
		"the supervisor's, its record unreadable":       {task: task, unread: true},
		"the supervisor's, a record of another attempt": {task: task, finished: true, forged: true, want: true},
		"the supervisor's":                              {task: task, want: true},
		"a settle's":                                    {ticket: agentRestart{Settle: true}, task: task, want: true},
		"an owner's":                                    {ticket: agentRestart{Owner: true}, task: task},
		"a person's workspace's":                        {},
		"the supervisor's, finished":                    {task: task, finished: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			a := started(t, sc)
			path := filepath.Join(filepath.Dir(sc.state), "agent-restart")

			if c.finished {
				written := a
				if c.forged {
					written.id = strings.Repeat("cd", 16)
				}

				if err := writeAgentState(sc.state, "finished", written, hook("Stop", conversation),
					time.Now()); err != nil {
					t.Fatal(err)
				}

				if c.forged {
					if err := os.Rename(filepath.Join(sc.state, recordName(written.id)),
						filepath.Join(sc.state, recordName(a.id))); err != nil {
						t.Fatal(err)
					}
				}
			}

			if c.unread {
				if err := os.WriteFile(filepath.Join(sc.state, recordName(a.id)), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			latch := filepath.Join(filepath.Dir(sc.state), "agent-finished")

			switch c.latch {
			case "another's":
				if err := writeRootRecord(latch, agentFinish{Attempt: strings.Repeat("cd", 16),
					At: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.WriteFile(latch, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ticket := c.ticket
			ticket.Attempt, ticket.Request = a.id, strings.Repeat("ab", 16)

			if err := writeRootRecord(path, ticket); err != nil {
				t.Fatal(err)
			}

			cfg := agentStartConfig{attempt: sc.attempt, state: sc.state, conversation: conversation, task: c.task,
				prompt: c.task, finished: latch}

			got, _, err := restartOf(cfg, path, func(os.FileInfo) bool { return true })
			if err != nil || got.continued != c.want || !got.resume || got.prompt != "" {
				t.Errorf("the restart is %+v (%v), want a resume, continued %t", got, err, c.want)
			}
		})
	}
}
