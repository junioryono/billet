package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// owned is an agentOwner over a served agent: its unit in states, answered in turn (the last
// repeated), its reloads and starts counted, each doing what onJob does and answering jobErr.
type owned struct {
	o   agentOwner
	c   agentServeConfig
	dir string

	states   []string
	stateErr error
	// onState, when set, runs as the unit's state is asked, before it is answered.
	onState func()
	reloads int
	starts  int
	onJob   func()
	jobErr  error
	// job is the job systemd holds for the unit, "" where none, and jobAskErr its asking's failure.
	job       string
	jobAskErr error
}

func newOwned(t *testing.T) *owned {
	t.Helper()

	c := served(t)
	dir := filepath.Dir(c.state)
	ow := &owned{c: c, dir: dir, states: []string{unitActive}}

	job := func(count *int) func(context.Context) error {
		return func(context.Context) error {
			*count++
			if ow.onJob != nil {
				ow.onJob()
			}

			return ow.jobErr
		}
	}

	ow.o = agentOwner{settle: agentSettle{attempt: c.attempt, state: c.state,
		ticket: filepath.Join(dir, "agent-restart"), note: filepath.Join(dir, "agent-settle-ended"),
		rootOnly: c.rootOnly, unitState: func(context.Context) (string, error) {
			if ow.onState != nil {
				ow.onState()
			}

			state := ow.states[0]
			if len(ow.states) > 1 {
				ow.states = ow.states[1:]
			}

			return state, ow.stateErr
		},
		reload: job(&ow.reloads)},
		serve: c, request: filepath.Join(dir, "agent-start.json"), marker: filepath.Join(dir, "agent-settled"),
		record: filepath.Join(dir, "agent-owner-start"), lineage: filepath.Join(dir, "agent-lineage"),
		startUnit: job(&ow.starts), unitJob: func(context.Context) (string, error) { return ow.job, ow.jobAskErr },
		now: time.Now}

	raw, err := json.Marshal(agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(ow.o.request, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	return ow
}

// begin begins an attempt as a start does, its lineage named first: an owner's under request where
// one is given, and any other start's where none is.
func (ow *owned) begin(t *testing.T, request string) agentAttempt {
	t.Helper()

	a, err := beginAttempt(t.Context(), agentStartConfig{state: ow.c.state, attempt: ow.c.attempt,
		conversation: conversation, lineage: ow.o.lineage, owner: request != "", ownerRequest: request}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// outcome is the owner's start recorded now.
func (ow *owned) outcome(t *testing.T) agentOwnerStart {
	t.Helper()

	var r agentOwnerStart
	if err := readRootRecord(ow.o.record, ow.c.rootOnly, ownerStartMembers, &r); err != nil {
		t.Fatalf("read the owner's start: %v", err)
	}

	return r
}

// AN OWNER'S START IS JUDGED AT ONCE (#1462), each refusal for its own reason: a settle that holds
// the agent or a marker that cannot be read; no request to start an agent from, or one that cannot
// be read; a start under way (systemd's, a start's lock, an attempt recorded as it was judged, or a
// workspace's start yet to ask its unit's); a unit whose state cannot be told or is none an owner's
// start acts on; an agent its supervisor is starting again; a session that cannot be told; and,
// unless a restart was asked, a session up. Anything else is admitted, its start recorded as
// starting under the identity its answer names and bounded by its asker's; a refusal records
// nothing.
func TestAnOwnersStartIsJudgedAtOnce(t *testing.T) {
	t.Parallel()

	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + "\n"

	for name, c := range map[string]struct {
		setup   func(t *testing.T, ow *owned)
		restart bool
		why     string
	}{
		"exited, its unit active": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ended(t, ow, unitActive)
		}},
		"exited, its unit stopped": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ended(t, ow, unitInactive)
		}},
		"its unit failed": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.states = []string{unitFailed}
		}},
		"up, a restart": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			up(t, ow)
		}, restart: true},
		"up, its unit not active, a start": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			up(t, ow)
			ow.states = []string{unitInactive}
		}},
		"up": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			up(t, ow)
		}, why: guestcheckout.WhyRunning},
		// AN AGENT UP WITH NO ATTEMPT RECORDED IS ONE NOTHING ACCOUNTS FOR, a restart's above all.
		"up with no attempt recorded, a restart": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.states = []string{unitActive}
			withEvents(t, ow.c, "populated 1\n")
		}, restart: true, why: guestcheckout.WhyAgent},
		"its workspace's start yet to ask": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.states = []string{unitInactive}
		}, restart: true, why: guestcheckout.WhyStarting},
		"a settle holds it": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			if err := os.WriteFile(ow.o.marker, []byte(future), 0o644); err != nil {
				t.Fatal(err)
			}
		}, restart: true, why: guestcheckout.WhySettling},
		"a settle's marker unread": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			if err := os.Mkdir(ow.o.marker, 0o755); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhySettling},
		"no request": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			if err := os.Remove(ow.o.request); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhyNoAgent},
		"a request unread": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			if err := os.WriteFile(ow.o.request, []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhyAgent},
		"its unit moving": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.states = []string{"reloading"}
		},
			why: guestcheckout.WhyStarting},
		"its unit untold": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.stateErr = errors.New("no answer")
		},
			why: guestcheckout.WhyAgent},
		"its unit in maintenance": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.states = []string{"maintenance"}
		},
			why: guestcheckout.WhyAgent},
		"a start holds its lock": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ended(t, ow, unitActive)
			holdStartLock(t, ow.c.attempt)
		}, restart: true, why: guestcheckout.WhyStarting},
		"an attempt recorded as it was judged": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ended(t, ow, unitActive)
			ow.onState = func() {
				ow.onState = nil
				ow.begin(t, "")
			}
		}, restart: true, why: guestcheckout.WhyStarting},
		"restarting by its supervisor": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			a := ended(t, ow, unitActive)
			if err := writeRootRecord(ow.c.supervision, agentSupervision{Attempt: a, Phase: phaseRestarting,
				Exit: guestagentstate.ExitCrashed, Restarts: 1, Due: time.Now(), At: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, restart: true, why: guestcheckout.WhyRestarting},
		"its session untold": {setup: func(t *testing.T, ow *owned) {
			t.Helper()

			ow.begin(t, "")
			withEvents(t, ow.c, "populated 2\n")
		}, restart: true, why: guestcheckout.WhyAgent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ow := newOwned(t)
			c.setup(t, ow)

			a := ow.o.Admit(t.Context(), c.restart)

			if c.why != "" {
				if a.Why != c.why || a.Start != nil {
					t.Fatalf("admitted %+v, want refused %s", a, c.why)
				}

				if _, err := os.Stat(ow.o.record); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused start recorded an owner's start (%v)", err)
				}

				return
			}

			if a.Why != "" || a.Start == nil || a.Abandon == nil || !guestcheckout.IsStartRequest(a.Request) {
				t.Fatalf("admitted %+v, want a start under an identity", a)
			}

			if r := ow.outcome(t); r.Request != a.Request || r.Outcome != guestagentstate.StartStarting {
				t.Fatalf("the owner's start is recorded %+v, want %s starting", r, a.Request)
			}

			if ow.reloads+ow.starts != 0 {
				t.Fatalf("an admission started the agent (%d reloads, %d starts)", ow.reloads, ow.starts)
			}

			// ABANDONED, ITS ANSWER NEVER HEARD: not started, and nothing asked.
			a.Abandon()

			if r := ow.outcome(t); r.Request != a.Request || r.Outcome != guestagentstate.StartNotStarted ||
				ow.reloads+ow.starts != 0 {
				t.Fatalf("an abandoned start is recorded %+v after %d jobs, want not started", r,
					ow.reloads+ow.starts)
			}
		})
	}
}

// ended runs an attempt whose agent recorded its stop, its session down, its supervisor's record
// exited, its unit in state: an agent its owner may start again.
func ended(t *testing.T, ow *owned, state string) string {
	t.Helper()

	a := ow.begin(t, "")
	if err := writeAgentExit(ow.c.state, agentExit{Attempt: a.id, Code: 143, Stopped: true}); err != nil {
		t.Fatal(err)
	}

	if err := writeRootRecord(ow.c.supervision, agentSupervision{Attempt: a.id, Phase: phaseExited,
		Exit: guestagentstate.ExitStopped, At: time.Now()}); err != nil {
		t.Fatal(err)
	}

	withEvents(t, ow.c, "populated 0\n")
	ow.states = []string{state}

	return a.id
}

// up runs an attempt whose session is up.
func up(t *testing.T, ow *owned) string {
	t.Helper()

	a := ow.begin(t, "")
	withEvents(t, ow.c, "populated 1\n")

	return a.id
}

// holdStartLock holds the agent's start lock beside attempt until the test ends.
func holdStartLock(t *testing.T, attempt string) {
	t.Helper()

	f, err := os.OpenFile(attempt+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}

// AN OWNER'S START IS CARRIED OUT BY ITS UNIT'S STATE AND JUDGED BY THE ATTEMPT IT BEGAN (#1462): an
// active unit's reload and an inactive or failed one's start, each on an owner's ticket of the
// attempt recorded when it was admitted (a stop only for a restart of an active unit), another
// asker's answer beside the ticket left as it is. Its outcome is this start's only by the lineage
// of the attempt recorded after: ended where its agent recorded its end, started where its start
// answered done, could-not-tell where it did not; another start's attempt, or none, is not started,
// unless the start was cut short or its unit is still moving, which is could-not-tell.
func TestAnOwnersStartIsCarriedOutByItsUnitsState(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state   string
		restart bool
		// begins is who begins an attempt as the job runs ("owner", "other" or none), and end what
		// that attempt's agent records.
		begins string
		end    *agentExit
		jobErr error
		// after is the unit's state once the job has answered; cancel ends the start's context first;
		// down leaves an owner's attempt's session down; up has its session up when it is admitted;
		// replaced records another attempt once it is admitted, before its job runs.
		after    string
		cancel   bool
		down     bool
		up       bool
		replaced bool
		// replacedAsRead records another attempt as the session is read once its job ran; goneAsAsked
		// ends the start's context as systemd is asked what its unit does once its job ran.
		replacedAsRead bool
		goneAsAsked    bool
		// unreadEnd leaves its attempt's end record unreadable; readErr has the start answer that;
		// goneAsRead ends the start's context as the attempt is read once its job ran.
		unreadEnd  bool
		readErr    bool
		goneAsRead bool
		// held has systemd hold a job for the unit once its job ran; jobUntold has it not say.
		held      bool
		jobUntold bool
		reloads   int
		starts    int
		stop      bool
		outcome   string
	}{
		"active, started": {state: unitActive, begins: "owner", reloads: 1, outcome: guestagentstate.StartStarted},
		"active, a restart": {state: unitActive, restart: true, up: true, begins: "owner", reloads: 1, stop: true,
			outcome: guestagentstate.StartStarted},
		// A RESTART OF A UNIT NOT RUNNING ENDS NO SESSION, whatever it reads up.
		"inactive, a restart of a session up": {state: unitInactive, restart: true, up: true, begins: "owner",
			starts: 1, outcome: guestagentstate.StartStarted},
		// A RESTART OF A SESSION ALREADY DOWN ENDS NONE: there is no end to wait for.
		"active, a restart of a session down": {state: unitActive, restart: true, begins: "owner", reloads: 1,
			outcome: guestagentstate.StartStarted},
		"its attempt replaced after its admission": {state: unitActive, replaced: true, reloads: 1, after: unitActive,
			outcome: guestagentstate.StartUnknown},
		// A SESSION READ AS ANOTHER ATTEMPT REPLACED ITS OWN IS THAT ATTEMPT'S.
		"its attempt replaced as its session is read": {state: unitActive, begins: "owner", reloads: 1,
			after: unitActive, replacedAsRead: true, outcome: guestagentstate.StartUnknown},
		// A CALLER GONE ONCE ITS JOB ANSWERED DONE IS NO FINAL WORD, and its job is over: closed.
		"its caller gone as its unit is asked": {state: unitActive, begins: "owner", reloads: 1, after: unitActive,
			goneAsAsked: true, outcome: guestagentstate.StartUnknown},
		// A JOB THAT FAILED WHILE SYSTEMD STILL HOLDS ONE FOR ITS UNIT MAY STILL RUN: left starting.
		"its job failing, a job still held": {state: unitActive, reloads: 1, after: unitActive, held: true,
			jobErr: errors.New("the bus went away"), outcome: guestagentstate.StartStarting},
		"its job failing, its unit's job untold": {state: unitActive, reloads: 1, after: unitActive, jobUntold: true,
			jobErr: errors.New("the bus went away"), outcome: guestagentstate.StartStarting},
		// A JOB HELD ONCE THIS START'S ANSWERED DONE IS ANOTHER'S, never asked: started stands.
		"active, started, a job held after": {state: unitActive, begins: "owner", reloads: 1, after: unitActive,
			held: true, outcome: guestagentstate.StartStarted},
		"its job failing, none held": {state: unitActive, reloads: 1, after: unitActive,
			jobErr: errors.New("the bus went away"), outcome: guestagentstate.StartNotStarted},
		"inactive, started": {state: unitInactive, begins: "owner", starts: 1, outcome: guestagentstate.StartStarted},
		"inactive, a restart is a start": {state: unitInactive, restart: true, begins: "owner", starts: 1,
			outcome: guestagentstate.StartStarted},
		"failed, started": {state: unitFailed, begins: "owner", starts: 1, outcome: guestagentstate.StartStarted},
		"ended as it started, its start failing": {state: unitActive, begins: "owner", end: &agentExit{Code: 1},
			reloads: 1, jobErr: errors.New("the session ended as it started"), outcome: guestagentstate.StartEnded},
		"ended as it started, its start answering done": {state: unitActive, begins: "owner",
			end: &agentExit{Signal: 11}, reloads: 1, outcome: guestagentstate.StartEnded},
		"its attempt begun, its start failing": {state: unitActive, begins: "owner", reloads: 1,
			jobErr: errors.New("could not tell"), outcome: guestagentstate.StartUnknown},
		"its start answering done, its session never up": {state: unitActive, begins: "owner", reloads: 1,
			down: true, after: unitActive, outcome: guestagentstate.StartUnknown},
		// A UNIT MOVING ONCE ITS JOB ANSWERED DONE MOVES FOR ANOTHER'S: what this start did is untold,
		// and its record is closed, so its ticket is no later start's.
		"ended as it started, its unit still moving": {state: unitActive, begins: "owner",
			end: &agentExit{Signal: 11}, reloads: 1, after: "reloading", outcome: guestagentstate.StartUnknown},
		// A JOB THAT FAILED WHILE ITS UNIT STILL MOVES MAY STILL RUN: its record is left starting.
		"its job failing, its unit still moving": {state: unitActive, reloads: 1, after: "reloading",
			jobErr: errors.New("the bus went away"), outcome: guestagentstate.StartStarting},
		// AN ATTEMPT UNREAD AS ITS START WAS CUT SHORT LEAVES ITS RECORD STARTING TOO.
		"its attempt unread, its start cut short": {state: unitActive, begins: "owner", unreadEnd: true,
			reloads: 1, after: unitActive, cancel: true, jobErr: context.Canceled,
			outcome: guestagentstate.StartStarting},
		"its attempt unread": {state: unitActive, begins: "owner", unreadEnd: true, reloads: 1, after: unitActive,
			outcome: guestagentstate.StartUnknown, readErr: true},
		// A CALLER GONE AS THE ATTEMPT IS READ, THE READ FAILING, ITS JOB DONE: closed, could-not-tell.
		"its attempt unread as its caller went": {state: unitActive, begins: "owner", unreadEnd: true,
			goneAsRead: true, reloads: 1, after: unitActive, readErr: true, outcome: guestagentstate.StartUnknown},
		"ended as it started, its start cut short": {state: unitActive, begins: "owner",
			end: &agentExit{Signal: 11}, reloads: 1, after: unitActive, cancel: true, jobErr: context.Canceled,
			outcome: guestagentstate.StartStarting},
		"an attempt whose lineage was never written": {state: unitActive, begins: "unlineaged", reloads: 1,
			after: unitActive, outcome: guestagentstate.StartUnknown},
		// ANOTHER START'S ATTEMPT MAY HAVE COME AFTER THIS ONE'S: could-not-tell.
		"another start's attempt": {state: unitActive, begins: "other", reloads: 1, after: unitActive,
			outcome: guestagentstate.StartUnknown},
		"no new attempt": {state: unitActive, reloads: 1, jobErr: errors.New("refused"), after: unitActive,
			outcome: guestagentstate.StartNotStarted},
		"no new attempt, its start answering done": {state: unitInactive, starts: 1, after: unitActive,
			outcome: guestagentstate.StartNotStarted},
		"no new attempt, its unit still moving": {state: unitActive, reloads: 1, after: "reloading",
			outcome: guestagentstate.StartUnknown},
		"no new attempt, its start cut short": {state: unitActive, reloads: 1, after: unitActive, cancel: true,
			jobErr: context.Canceled, outcome: guestagentstate.StartStarting},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ow := newOwned(t)
			before := ended(t, ow, c.state)
			if c.up {
				before = up(t, ow)
			}

			// ANOTHER ASKER'S ANSWER BESIDE THE TICKET is its own to read, and stays.
			if err := os.WriteFile(heldPath(ow.o.settle.ticket), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}

			armed := false

			// GONE AS READ: the first look at a file's owner once its job ran ends the start's context.
			var goneAsRead func()

			if c.goneAsRead {
				root := ow.o.settle.rootOnly
				ow.o.settle.rootOnly = func(fi os.FileInfo) bool {
					if goneAsRead != nil {
						gone := goneAsRead
						goneAsRead = nil

						gone()
					}

					return root(fi)
				}
			}

			if c.replacedAsRead {
				read := ow.o.serve.readEvents
				ow.o.serve.readEvents = func(unit string, limit int) ([]byte, error) {
					events, err := read(unit, limit)
					if armed {
						armed = false

						ow.begin(t, "")
					}

					return events, err
				}
			}

			a := ow.o.Admit(t.Context(), c.restart)
			if a.Start == nil {
				t.Fatalf("not admitted: %+v", a)
			}

			// THE ATTEMPT IT ACTS ON IS THE ONE ADMITTED, whatever is recorded once it runs.
			if c.replaced {
				ow.begin(t, "")
			}

			admitted := before

			var ticket agentRestart

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			ow.jobErr = c.jobErr
			ow.onJob = func() {
				r, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly)
				if err != nil {
					t.Errorf("the job found no ticket: %v", err)
				}

				ticket = r

				switch c.begins {
				case "owner":
					a := ow.begin(t, r.Request)

					if c.unreadEnd {
						if err := os.WriteFile(filepath.Join(ow.c.state, exitName(a.id)), []byte("{"),
							0o600); err != nil {
							t.Error(err)
						}
					}

					if c.end == nil && !c.down {
						withEvents(t, ow.c, "populated 1\n")
					}

					if c.end != nil {
						end := *c.end
						end.Attempt = a.id

						if err := writeAgentExit(ow.c.state, end); err != nil {
							t.Error(err)
						}
					}
				case "other":
					ow.begin(t, "")
				case "unlineaged":
					ow.begin(t, "")

					if err := os.Remove(ow.o.lineage); err != nil {
						t.Error(err)
					}
				}

				if c.after != "" {
					ow.states = []string{c.after}
				}

				if c.cancel {
					cancel()
				}

				armed = c.replacedAsRead

				if c.held {
					ow.job = "19939"
				}

				if c.jobUntold {
					ow.jobAskErr = errors.New("no answer")
				}

				if c.goneAsRead {
					goneAsRead = cancel
				}

				if c.goneAsAsked {
					ow.onState = cancel
				}
			}

			err := a.Start(ctx)
			// A CANCEL THE CASE NAMES HAS FIRED, so the case is the one it says.
			if (c.cancel || c.goneAsAsked || c.goneAsRead) && ctx.Err() == nil {
				t.Error("the start's context was not ended as the case says")
			}

			switch {
			case c.readErr && err == nil:
				t.Error("a start whose attempt could not be read answered done")
			case !c.readErr && (!errors.Is(err, c.jobErr) || (err == nil) != (c.jobErr == nil)):
				t.Errorf("the start answered %v, want its job's %v", err, c.jobErr)
			}

			if ow.reloads != c.reloads || ow.starts != c.starts {
				t.Errorf("%d reloads and %d starts, want %d and %d", ow.reloads, ow.starts, c.reloads, c.starts)
			}

			want := agentRestart{Attempt: admitted, Request: a.Request, Owner: true, Stop: c.stop}
			if ticket != want {
				t.Errorf("the job's ticket is %+v, want %+v", ticket, want)
			}

			if r := ow.outcome(t); r.Request != a.Request || r.Outcome != c.outcome {
				t.Errorf("the owner's start is recorded %+v, want %s %s", r, a.Request, c.outcome)
			}

			if raw, err := os.ReadFile(heldPath(ow.o.settle.ticket)); err != nil || string(raw) != "{}" {
				t.Errorf("another asker's answer was touched: %q (%v)", raw, err)
			}
		})
	}
}

// AN OWNER'S TICKET IS A RESUME OF ITS CONVERSATION (#1462), never its prompt again, of the attempt
// recorded when it was asked: a begin's resume said to be begun here; a start that never recorded
// an attempt as its request says; a begin whose agent never recorded a hook, its lineage saying it
// was the begin given the prompt, resumed all the same, never its prompt again; a resume that sat
// idle resumed without it; an attempt replaced meanwhile spent; no conversation refused; and
// an exit its owner chose no bar, the owner asking. Its attempts are the owner's, under its request.
func TestAnOwnersTicketResumesItsConversation(t *testing.T) {
	t.Parallel()

	const prompt = "Fix the flaky test."

	for name, c := range map[string]struct {
		cfg agentStartConfig
		// attempt is 0 none recorded, 1 the ticket's, 2 another since; begunWith the ticket
		// attempt's lineage: "prompt", "resume" or none.
		attempt   int
		begunWith string
		hook      bool
		chose     bool
		spent     bool
		refused   bool
		want      agentStartConfig
	}{
		"a begin": {cfg: agentStartConfig{conversation: conversation}, attempt: 1,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"a resume": {cfg: agentStartConfig{conversation: conversation, resume: true}, attempt: 1,
			want: agentStartConfig{conversation: conversation, resume: true}},
		"a scheduled run's begin": {cfg: agentStartConfig{conversation: conversation, prompt: prompt,
			permissionMode: "acceptEdits"}, attempt: 1, begunWith: "prompt", hook: true,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true,
				permissionMode: "acceptEdits"}},
		// AN OWNER'S START NEVER ASKS A SCHEDULED RUN'S PROMPT AGAIN, even of a begin no hook says ran:
		// its exec may have handed the agent its prompt before any hook wrote.
		"a scheduled run's begin no hook says ran": {cfg: agentStartConfig{conversation: conversation,
			prompt: prompt}, attempt: 1, begunWith: "prompt",
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"a scheduled run's resume that sat idle": {cfg: agentStartConfig{conversation: conversation,
			prompt: prompt}, attempt: 1, begunWith: "resume",
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"a scheduled run's begin whose lineage is unread": {cfg: agentStartConfig{conversation: conversation,
			prompt: prompt}, attempt: 1,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"no conversation": {cfg: agentStartConfig{prompt: prompt}, attempt: 1, refused: true},
		// NO ATTEMPT RECORDED, NO AGENT EVER STARTED: begun as its request says, but never asked the
		// prompt by its owner's start (#1464's review).
		"no attempt recorded": {cfg: agentStartConfig{conversation: conversation, prompt: prompt},
			want: agentStartConfig{conversation: conversation}},
		"its owner exited it": {cfg: agentStartConfig{conversation: conversation}, attempt: 1, chose: true,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"an attempt since": {cfg: agentStartConfig{conversation: conversation}, attempt: 2, refused: true,
			spent: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			dir := filepath.Dir(sc.state)
			path, lineage := filepath.Join(dir, "agent-restart"), filepath.Join(dir, "agent-lineage")

			ticket := agentRestart{Request: "0123456789abcdef0123456789abcdef", Owner: true}

			if c.attempt > 0 {
				begun := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation}
				if c.begunWith != "" {
					begun.lineage, begun.prompt, begun.resume = lineage, prompt, c.begunWith == "resume"
				}

				a, err := beginAttempt(t.Context(), begun, io.Discard)
				if err != nil {
					t.Fatal(err)
				}

				ticket.Attempt = a.id

				if c.hook {
					if err := writeAgentState(sc.state, "working", a, hook("UserPromptSubmit", conversation),
						time.Now()); err != nil {
						t.Fatal(err)
					}
				}

				if c.chose {
					if err := writeAgentExit(sc.state, agentExit{Attempt: a.id}); err != nil {
						t.Fatal(err)
					}
				}

				if c.attempt == 2 {
					started(t, sc)
				}
			}

			if err := writeRootRecord(path, ticket); err != nil {
				t.Fatal(err)
			}

			cfg := c.cfg
			cfg.state, cfg.attempt, cfg.lineage = sc.state, sc.attempt, lineage

			got, r, err := restartOf(cfg, path, sc.rootOnly)
			if c.refused {
				if err == nil || errors.Is(err, errRestartSpent) != c.spent {
					t.Fatalf("restartOf answered %v (%+v), want refused, spent %t", err, got, c.spent)
				}

				return
			}

			if err != nil || r != ticket {
				t.Fatalf("restartOf answered %v (%+v), want the owner's ticket taken up", err, r)
			}

			want := c.want
			want.state, want.attempt, want.lineage, want.owner, want.ownerRequest = sc.state, sc.attempt, lineage,
				true, ticket.Request

			if got != want {
				t.Errorf("the start is %+v, want %+v", got, want)
			}
		})
	}
}

// THE UNIT'S START TAKES UP AN OWNER'S TICKET ALONE (#1462), of the attempt recorded now, its stop
// dropped: a supervisor's or a settle's ticket is a reload's, and a spent or absent one leaves the
// start as its request says; one there that cannot be read starts nothing.
func TestTheUnitsStartTakesUpAnOwnersTicketAlone(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ticket *agentRestart
		raw    string
		spent  bool
		// exited records the ticket attempt's end as its owner's choice; untold leaves the start no
		// conversation.
		exited bool
		untold bool
		// record is the owner's start's record: "" its start under way, "ended", "none" or
		// "unreadable".
		record  string
		taken   bool
		failed  bool
		refused bool
	}{
		"an owner's":     {ticket: &agentRestart{Owner: true, Stop: true}, taken: true},
		"a supervisor's": {ticket: &agentRestart{}},
		"a settle's":     {ticket: &agentRestart{Settle: true}},
		// ANOTHER ASKER'S ITS OWN RULES REFUSE is a reload's refusal, never the unit's start's.
		"a settle's of an exit its owner chose": {ticket: &agentRestart{Settle: true}, exited: true},
		"a supervisor's with no conversation":   {ticket: &agentRestart{}, untold: true},
		"an owner's with no conversation":       {ticket: &agentRestart{Owner: true}, untold: true, refused: true},
		// AN OWNER'S TICKET WHOSE START HAS ENDED, or none is recorded under way, is no later start's.
		"an owner's whose start ended":          {ticket: &agentRestart{Owner: true}, record: "ended"},
		"an owner's, another's start under way": {ticket: &agentRestart{Owner: true}, record: "another's"},
		// A START KILLED AS IT WAS CARRIED OUT LEAVES ITS RECORD STARTING, which lapses.
		"an owner's, its start lapsed": {ticket: &agentRestart{Owner: true}, record: "lapsed"},
		// A CLOCK STEPPED BACK NAMES NO START UNDER WAY.
		"an owner's, its start dated ahead": {ticket: &agentRestart{Owner: true}, record: "ahead"},
		// WITHIN A MINUTE AHEAD, A CLOCK'S DRIFT, IT IS STILL UNDER WAY.
		"an owner's, its start dated a little ahead": {ticket: &agentRestart{Owner: true, Stop: true},
			record: "a little ahead", taken: true},
		// A SPENT TICKET IS NONE, WHATEVER ITS RECORD: a start by hand never fails on it.
		"a spent owner's, its start's record unreadable": {ticket: &agentRestart{Owner: true}, spent: true,
			record: "unreadable"},
		"an owner's with no start recorded": {ticket: &agentRestart{Owner: true}, record: "none"},
		"an owner's, its start's record unreadable": {ticket: &agentRestart{Owner: true}, record: "unreadable",
			failed: true},
		"an owner's with no conversation, its start ended": {ticket: &agentRestart{Owner: true}, untold: true,
			record: "ended"},
		"a spent owner's":  {ticket: &agentRestart{Owner: true}, spent: true},
		"none":             {},
		"one unreadable":   {raw: "{", failed: true},
		"settle and owner": {ticket: &agentRestart{Owner: true, Settle: true}, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			path := filepath.Join(filepath.Dir(sc.state), "agent-restart")
			a := started(t, sc)

			switch {
			case c.ticket != nil:
				ticket := *c.ticket
				ticket.Attempt, ticket.Request = a.id, "0123456789abcdef0123456789abcdef"

				if err := writeRootRecord(path, ticket); err != nil {
					t.Fatal(err)
				}
			case c.raw != "":
				if err := os.WriteFile(path, []byte(c.raw), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			if c.spent {
				started(t, sc)
			}

			if c.exited {
				if err := writeAgentExit(sc.state, agentExit{Attempt: a.id}); err != nil {
					t.Fatal(err)
				}
			}

			cfg := agentStartConfig{conversation: conversation, state: sc.state, attempt: sc.attempt}
			if c.untold {
				cfg.conversation = ""
			}

			record := filepath.Join(filepath.Dir(sc.state), "agent-owner-start")

			switch c.record {
			case "":
				ownerStartAs(t, record, guestagentstate.StartStarting)
			case "ended":
				ownerStartAs(t, record, guestagentstate.StartNotStarted)
			case "lapsed":
				if err := writeRootRecord(record, agentOwnerStart{Request: "0123456789abcdef0123456789abcdef",
					At:      time.Now().Add(-ownerStartLapse - time.Second).UTC(),
					Outcome: guestagentstate.StartStarting}); err != nil {
					t.Fatal(err)
				}
			case "ahead":
				if err := writeRootRecord(record, agentOwnerStart{Request: "0123456789abcdef0123456789abcdef",
					At: time.Now().Add(2 * time.Minute).UTC(), Outcome: guestagentstate.StartStarting}); err != nil {
					t.Fatal(err)
				}
			case "a little ahead":
				if err := writeRootRecord(record, agentOwnerStart{Request: "0123456789abcdef0123456789abcdef",
					At: time.Now().Add(30 * time.Second).UTC(), Outcome: guestagentstate.StartStarting}); err != nil {
					t.Fatal(err)
				}
			case "another's":
				if err := writeRootRecord(record, agentOwnerStart{Request: "fedcba9876543210fedcba9876543210",
					At: time.Now().UTC(), Outcome: guestagentstate.StartStarting}); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.WriteFile(record, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got, r, ok, err := ownersStart(cfg, path, record, sc.rootOnly)
			if (err != nil) != (c.failed || c.refused) || c.failed != errors.Is(err, errOwnerTicketUnread) {
				t.Fatalf("answered %v, want unread %t, refused %t", err, c.failed, c.refused)
			}

			if ok != c.taken {
				t.Fatalf("taken %t (%+v), want %t", ok, r, c.taken)
			}

			if !ok {
				if got != cfg {
					t.Errorf("a ticket not taken changed the start to %+v", got)
				}

				return
			}

			if r.Stop || !r.Owner || !got.owner || !got.resume || got.ownerRequest != r.Request {
				t.Errorf("an owner's ticket was taken up as %+v, its start %+v; want an owner's resume, no stop", r, got)
			}
		})
	}
}

// AN OWNER'S TICKET REPLACED BETWEEN ITS TWO READS IS NOT TAKEN UP: the one the unit's start acts on
// is the one it read last, and another asker's is a reload's.
func TestAnOwnersTicketReplacedBetweenItsReadsIsNotTakenUp(t *testing.T) {
	t.Parallel()

	sc := served(t)
	path := filepath.Join(filepath.Dir(sc.state), "agent-restart")
	a := started(t, sc)

	if err := writeRootRecord(path, agentRestart{Attempt: a.id, Request: "0123456789abcdef0123456789abcdef",
		Owner: true}); err != nil {
		t.Fatal(err)
	}

	// THE FIRST READ HOLDS THE OWNER'S, ITS FILE OPEN, AS THE SUPERVISOR'S TAKES ITS PLACE.
	reads := 0
	roots := func(os.FileInfo) bool {
		reads++
		if reads == 1 {
			if err := writeRootRecord(path, agentRestart{Attempt: a.id,
				Request: "fedcba9876543210fedcba9876543210"}); err != nil {
				t.Error(err)
			}
		}

		return true
	}

	cfg := agentStartConfig{conversation: conversation, state: sc.state, attempt: sc.attempt}
	record := filepath.Join(filepath.Dir(sc.state), "agent-owner-start")
	ownerStartAs(t, record, guestagentstate.StartStarting)

	if got, r, ok, err := ownersStart(cfg, path, record, roots); ok || err != nil || got != cfg {
		t.Fatalf("a ticket replaced between its reads was taken up: %+v, %+v, %t, %v", got, r, ok, err)
	}
}

// AN OWNER'S TICKET HOLDS ONLY WHILE ITS START IS UNDER WAY, as a reload reads it: three answers,
// none of them a start for a record that cannot be read.
func TestAnOwnersTicketHoldsOnlyWhileItsStartIsUnderWay(t *testing.T) {
	t.Parallel()

	const request = "0123456789abcdef0123456789abcdef"

	for name, c := range map[string]struct {
		outcome string
		raw     string
		want    error
	}{
		"under way":   {outcome: guestagentstate.StartStarting},
		"carried out": {outcome: guestagentstate.StartStarted, want: errOwnerStartOver},
		"refused":     {outcome: guestagentstate.StartNotStarted, want: errOwnerStartOver},
		"none":        {want: errOwnerStartOver},
		"unreadable":  {raw: "{", want: errOwnerTicketUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "agent-owner-start")

			switch {
			case c.raw != "":
				if err := os.WriteFile(path, []byte(c.raw), 0o644); err != nil {
					t.Fatal(err)
				}
			case c.outcome != "":
				ownerStartAs(t, path, c.outcome)
			}

			if err := ownerTicketHolds(path, agentRestart{Request: request, Owner: true}, func(os.FileInfo) bool {
				return true
			}, time.Now()); !errors.Is(err, c.want) || (err == nil) != (c.want == nil) {
				t.Fatalf("answered %v, want %v", err, c.want)
			}
		})
	}
}

// ownerStartAs records the owner's start of the tests' ticket at path with outcome, now.
func ownerStartAs(t *testing.T, path, outcome string) {
	t.Helper()

	if err := writeRootRecord(path, agentOwnerStart{Request: "0123456789abcdef0123456789abcdef", At: time.Now().UTC(),
		Outcome: outcome}); err != nil {
		t.Fatal(err)
	}
}

// AN OWNER'S TICKET THAT CANNOT BE READ THE SECOND TIME STARTS NOTHING: what it asks then cannot be
// told, and the start never goes on as its request says.
func TestAnOwnersTicketUnreadTheSecondTimeStartsNothing(t *testing.T) {
	t.Parallel()

	sc := served(t)
	path := filepath.Join(filepath.Dir(sc.state), "agent-restart")
	a := started(t, sc)

	if err := writeRootRecord(path, agentRestart{Attempt: a.id, Request: "0123456789abcdef0123456789abcdef",
		Owner: true}); err != nil {
		t.Fatal(err)
	}

	// ITS FIRST READ ITS ONLY GOOD ONE.
	reads := 0
	roots := func(fi os.FileInfo) bool {
		if fi.Name() != "agent-restart" {
			return true
		}

		reads++

		return reads == 1
	}

	cfg := agentStartConfig{conversation: conversation, state: sc.state, attempt: sc.attempt}
	record := filepath.Join(filepath.Dir(sc.state), "agent-owner-start")
	ownerStartAs(t, record, guestagentstate.StartStarting)

	if got, r, ok, err := ownersStart(cfg, path, record, roots); ok || !errors.Is(err, errOwnerTicketUnread) ||
		got != cfg || reads != 2 {
		t.Fatalf("a ticket unread the second time answered %+v, %+v, %t, %v; want nothing started", got, r, ok, err)
	}
}

// WHAT BEGAN AN ATTEMPT IS NAMED BEFORE THE ATTEMPT IS RECORDED: an owner's start, by its request,
// and whether it was its conversation's begin with a prompt; an attempt begun after it is named
// anew, never the owner's; and a name that cannot be written is said, the attempt still begun.
func TestWhatBeganAnAttemptIsNamedBeforeItIsRecorded(t *testing.T) {
	t.Parallel()

	const request = "0123456789abcdef0123456789abcdef"

	for _, owner := range []bool{true, false} {
		sc := served(t)
		lineage := filepath.Join(filepath.Dir(sc.state), "agent-lineage")

		cfg := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation,
			prompt: "Fix the flaky test.", lineage: lineage, owner: owner}
		if owner {
			cfg.ownerRequest = request
		}

		a, err := beginAttempt(t.Context(), cfg, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		l, ok := lineageOf(lineage, a.id, sc.rootOnly)
		if !ok || l.Owner != owner || l.Request != cfg.ownerRequest || !l.Prompt {
			t.Errorf("an attempt begun by an owner %t is named %+v (%t)", owner, l, ok)
		}

		if got := ownersAttempt(lineage, a.id, sc.rootOnly); got != owner {
			t.Errorf("an attempt begun by an owner %t is named the owner's: %t", owner, got)
		}

		// AN ATTEMPT BEGUN AFTER IT, BY HAND OR THE SUPERVISOR, A RESUME, IS NAMED ANEW.
		later, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
			conversation: conversation, resume: true, lineage: lineage}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		if l, ok := lineageOf(lineage, later.id, sc.rootOnly); !ok || l.Owner || l.Prompt || l.Request != "" {
			t.Errorf("an attempt begun after an owner's (owner %t) is named %+v (%t)", owner, l, ok)
		}

		if _, ok := lineageOf(lineage, a.id, sc.rootOnly); ok {
			t.Errorf("the earlier attempt is still named once a later one was begun")
		}
	}

	// NAMED BEFORE IT IS RECORDED: an attempt that cannot be recorded leaves its name behind.
	sc := served(t)
	lineage := filepath.Join(filepath.Dir(sc.state), "agent-lineage")
	blockedAttempt := filepath.Join(filepath.Dir(sc.state), "attempt-dir")

	if err := os.MkdirAll(filepath.Join(blockedAttempt, "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: blockedAttempt,
		conversation: conversation, lineage: lineage, owner: true, ownerRequest: request}, io.Discard); err == nil {
		t.Fatal("an attempt was recorded over a directory")
	}

	var l agentLineage
	if err := readRootRecord(lineage, sc.rootOnly, lineageMembers, &l); err != nil || !l.Owner || l.Request != request {
		t.Errorf("an attempt that could not be recorded was not named first: %+v (%v)", l, err)
	}

	// A NAME THAT CANNOT BE WRITTEN IS SAID, AND THE ATTEMPT IS STILL BEGUN.
	sc = served(t)
	blocked := filepath.Join(filepath.Dir(sc.state), "blocked")

	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var said bytes.Buffer

	if _, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
		conversation: conversation, lineage: filepath.Join(blocked, "agent-lineage"), owner: true,
		ownerRequest: request}, &said); err != nil {
		t.Errorf("a lineage that could not be written kept the attempt from beginning: %v", err)
	}

	if !strings.Contains(said.String(), "what began the agent's attempt was not named") {
		t.Errorf("a lineage that could not be written was not said: %q", said.String())
	}
}

// THE LAST OWNER'S START IS ANSWERED WITH ITS OUTCOME, beside whatever the session is: one still
// carried out past its lapse is could-not-tell, and none, one unreadable or one of an outcome
// outside the set is none.
func TestTheStateServiceAnswersTheLastOwnersStart(t *testing.T) {
	t.Parallel()

	const request = "0123456789abcdef0123456789abcdef"

	now := time.Now()

	for name, c := range map[string]struct {
		record      *agentOwnerStart
		raw         string
		wantRequest string
		wantOutcome string
	}{
		"starting": {record: &agentOwnerStart{Request: request, At: now, Outcome: "starting"},
			wantRequest: request, wantOutcome: "starting"},
		"starting, lapsed": {record: &agentOwnerStart{Request: request, At: now.Add(-ownerStartLapse - time.Second),
			Outcome: "starting"}, wantRequest: request, wantOutcome: "unknown"},
		// A CLOCK STEPPED BACK PAST A MINUTE IS AN AGE THAT CANNOT BE TOLD; WITHIN ONE, STILL STARTING.
		"starting, dated ahead": {record: &agentOwnerStart{Request: request, At: now.Add(2 * time.Minute),
			Outcome: "starting"}, wantRequest: request, wantOutcome: "unknown"},
		"starting, dated a little ahead": {record: &agentOwnerStart{Request: request, At: now.Add(30 * time.Second),
			Outcome: "starting"}, wantRequest: request, wantOutcome: "starting"},
		"started": {record: &agentOwnerStart{Request: request, At: now.Add(-time.Hour), Outcome: "started"},
			wantRequest: request, wantOutcome: "started"},
		"ended": {record: &agentOwnerStart{Request: request, At: now, Outcome: "ended"}, wantRequest: request,
			wantOutcome: "ended"},
		"not started": {record: &agentOwnerStart{Request: request, At: now, Outcome: "not_started"},
			wantRequest: request, wantOutcome: "not_started"},
		"unknown": {record: &agentOwnerStart{Request: request, At: now, Outcome: "unknown"}, wantRequest: request,
			wantOutcome: "unknown"},
		"an outcome outside": {record: &agentOwnerStart{Request: request, At: now, Outcome: "done"}},
		"not an identity":    {record: &agentOwnerStart{Request: "x", At: now, Outcome: "started"}},
		"unreadable":         {raw: "{"},
		"none":               {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			sc.ownerStart = filepath.Join(filepath.Dir(sc.state), "agent-owner-start")
			withEvents(t, sc, "populated 1\n")
			started(t, sc)

			switch {
			case c.record != nil:
				if err := writeRootRecord(sc.ownerStart, *c.record); err != nil {
					t.Fatal(err)
				}
			case c.raw != "":
				if err := os.WriteFile(sc.ownerStart, []byte(c.raw), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got := agentAnswer(sc)(t.Context())
			if got.StartRequest != c.wantRequest || got.StartOutcome != c.wantOutcome || got.Session != "up" {
				t.Errorf("answered %+v, want the session up beside %q %q", got, c.wantRequest, c.wantOutcome)
			}

			if err := got.Check(); err != nil {
				t.Errorf("the answer is one Check refuses: %v", err)
			}
		})
	}
}

// AN OWNER'S RESTART TICKET IS ONE ASKER'S: an owner's names no attempt where none was recorded,
// and none is both an owner's and a settle's, or a stop that is not an owner's.
func TestAnOwnersTicketIsReadAsOneAskers(t *testing.T) {
	t.Parallel()

	const request = "0123456789abcdef0123456789abcdef"

	for name, c := range map[string]struct {
		ticket agentRestart
		ok     bool
	}{
		"an owner's of none":        {agentRestart{Request: request, Owner: true}, true},
		"an owner's stop of none":   {agentRestart{Request: request, Owner: true, Stop: true}, true},
		"a supervisor's of none":    {agentRestart{Request: request}, false},
		"an owner's and a settle's": {agentRestart{Request: request, Owner: true, Settle: true}, false},
		"a supervisor's stop":       {agentRestart{Request: request, Attempt: request, Stop: true}, false},
		"a settle's stop":           {agentRestart{Request: request, Settle: true, Stop: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "agent-restart")
			if err := writeRootRecord(path, c.ticket); err != nil {
				t.Fatal(err)
			}

			got, err := readRestart(path, func(os.FileInfo) bool { return true })
			if (err == nil) != c.ok || c.ok && got != c.ticket {
				t.Errorf("read %+v (%v), want read %t", got, err, c.ok)
			}
		})
	}
}

// THE JOB SYSTEMD HOLDS FOR THE UNIT IS ITS ID, OR NONE, as systemd says it: anything else, or a
// systemctl that failed, could not tell.
func TestTheUnitsJobIsAskedOfSystemd(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		said, status, want string
		ok                 bool
	}{
		"one held":       {said: "19939\n", status: "0", want: "19939", ok: true},
		"none held":      {said: "\n", status: "0", ok: true},
		"not one":        {said: "start\n", status: "0"},
		"two words":      {said: "19939 x\n", status: "0"},
		"too long":       {said: "123456789012345678901\n", status: "0"},
		"past its bound": {said: "1\n                                        \n", status: "0"},
		"failed":         {said: "19939\n", status: "1"},
	} {
		dir := t.TempDir()
		systemctl := filepath.Join(dir, "systemctl")

		if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$@\" >\""+dir+"/args\"\nprintf '"+c.said+
			"'\nexit "+c.status+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		job, err := systemdUnit{systemctl: systemctl, unit: "x.service"}.job(t.Context())
		if (err == nil) != c.ok || job != c.want {
			t.Errorf("%s: answered %q, %v; want %q, ok %t", name, job, err, c.want, c.ok)
		}

		if args, err := os.ReadFile(filepath.Join(dir, "args")); err != nil ||
			string(args) != "show --property=Job --value -- x.service\n" {
			t.Errorf("%s: systemctl was asked %q (%v)", name, args, err)
		}
	}
}

// THE UNIT'S START IS ASKED OF SYSTEMD NEVER OVER ANOTHER JOB, and its failure is said.
func TestTheUnitsStartIsAskedNeverOverAnotherJob(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{"done": "0", "refused": "1"} {
		dir := t.TempDir()
		systemctl := filepath.Join(dir, "systemctl")

		if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$@\" >\""+dir+"/args\"\nexit "+status+"\n"),
			0o755); err != nil {
			t.Fatal(err)
		}

		err := systemdUnit{systemctl: systemctl, unit: "x.service"}.start(t.Context())
		if (err != nil) != (status != "0") {
			t.Errorf("%s: the start answered %v", name, err)
		}

		if args, err := os.ReadFile(filepath.Join(dir, "args")); err != nil ||
			string(args) != "start --job-mode=fail -- x.service\n" {
			t.Errorf("%s: systemctl was asked %q (%v), want the unit's start", name, args, err)
		}
	}
}
