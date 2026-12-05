package guest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// owned is an agentOwner over a served agent: its unit in state, its reloads and starts counted,
// each doing what onJob does and answering jobErr.
type owned struct {
	o   agentOwner
	c   agentServeConfig
	dir string

	state    string
	stateErr error
	reloads  int
	starts   int
	onJob    func()
	jobErr   error
}

func newOwned(t *testing.T) *owned {
	t.Helper()

	c := served(t)
	dir := filepath.Dir(c.state)
	ow := &owned{c: c, dir: dir, state: unitActive}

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
		rootOnly: c.rootOnly, unitState: func(context.Context) (string, error) { return ow.state, ow.stateErr },
		reload: job(&ow.reloads)},
		serve: c, request: filepath.Join(dir, "agent-start.json"), marker: filepath.Join(dir, "agent-settled"),
		record: filepath.Join(dir, "agent-owner-start"), startUnit: job(&ow.starts), now: time.Now}

	raw, err := json.Marshal(agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(ow.o.request, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	return ow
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
// the agent or a marker that cannot be read; no request to start an agent from, or one that
// cannot be read; a start under way, systemd's or a start's lock; a unit whose state cannot be told
// or is none an owner's start acts on; an agent its supervisor is starting again; a session that
// cannot be told; and, unless a restart was asked, a session up. Anything else is admitted, its
// start recorded as starting under the identity its answer names, and a refusal records nothing.
func TestAnOwnersStartIsJudgedAtOnce(t *testing.T) {
	t.Parallel()

	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + "\n"

	for name, c := range map[string]struct {
		setup   func(t *testing.T, ow *owned)
		restart bool
		why     string
	}{
		"exited, its unit active": {setup: func(t *testing.T, ow *owned) { ended(t, ow, unitActive) }},
		"down, its unit inactive": {setup: func(t *testing.T, ow *owned) { ow.state = unitInactive }},
		"its unit failed":         {setup: func(t *testing.T, ow *owned) { ow.state = unitFailed }},
		"up, a restart":           {setup: func(t *testing.T, ow *owned) { up(t, ow) }, restart: true},
		"up, its unit not active, a start": {setup: func(t *testing.T, ow *owned) {
			up(t, ow)
			ow.state = unitInactive
		}},
		"up": {setup: func(t *testing.T, ow *owned) { up(t, ow) }, why: guestcheckout.WhyRunning},
		"a settle holds it": {setup: func(t *testing.T, ow *owned) {
			if err := os.WriteFile(ow.o.marker, []byte(future), 0o644); err != nil {
				t.Fatal(err)
			}
		}, restart: true, why: guestcheckout.WhySettling},
		"a settle's marker unread": {setup: func(t *testing.T, ow *owned) {
			if err := os.Mkdir(ow.o.marker, 0o755); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhySettling},
		"no request": {setup: func(t *testing.T, ow *owned) {
			if err := os.Remove(ow.o.request); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhyNoAgent},
		"a request unread": {setup: func(t *testing.T, ow *owned) {
			if err := os.WriteFile(ow.o.request, []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, why: guestcheckout.WhyAgent},
		"its unit moving": {setup: func(t *testing.T, ow *owned) { ow.state = "reloading" }, why: guestcheckout.WhyStarting},
		"its unit untold": {setup: func(t *testing.T, ow *owned) { ow.stateErr = errors.New("no answer") }, why: guestcheckout.WhyAgent},
		"its unit in maintenance": {setup: func(t *testing.T, ow *owned) { ow.state = "maintenance" },
			why: guestcheckout.WhyAgent},
		"a start holds its lock": {setup: func(t *testing.T, ow *owned) { holdStartLock(t, ow.c.attempt) },
			restart: true, why: guestcheckout.WhyStarting},
		"restarting by its supervisor": {setup: func(t *testing.T, ow *owned) {
			a := ended(t, ow, unitActive)
			if err := writeRootRecord(ow.c.supervision, agentSupervision{Attempt: a, Phase: phaseRestarting,
				Exit: guestagentstate.ExitCrashed, Restarts: 1, Due: time.Now(), At: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, restart: true, why: guestcheckout.WhyRestarting},
		"its session untold": {setup: func(t *testing.T, ow *owned) {
			started(t, ow.c)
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

			if a.Why != "" || a.Start == nil || !guestcheckout.IsStartRequest(a.Request) {
				t.Fatalf("admitted %+v, want a start under an identity", a)
			}

			if r := ow.outcome(t); r.Request != a.Request || r.Outcome != guestagentstate.StartStarting {
				t.Fatalf("the owner's start is recorded %+v, want %s starting", r, a.Request)
			}

			if ow.reloads+ow.starts != 0 {
				t.Fatalf("an admission started the agent (%d reloads, %d starts)", ow.reloads, ow.starts)
			}
		})
	}
}

// ended runs an attempt whose agent recorded its stop, its session down, its supervisor's record
// exited, its unit in state: an agent its owner may start again.
func ended(t *testing.T, ow *owned, state string) string {
	t.Helper()

	a := started(t, ow.c)
	if err := writeAgentExit(ow.c.state, agentExit{Attempt: a.id, Code: 143, Stopped: true}); err != nil {
		t.Fatal(err)
	}

	if err := writeRootRecord(ow.c.supervision, agentSupervision{Attempt: a.id, Phase: phaseExited,
		Exit: guestagentstate.ExitStopped, At: time.Now()}); err != nil {
		t.Fatal(err)
	}

	withEvents(t, ow.c, "populated 0\n")
	ow.state = state

	return a.id
}

// up runs an attempt whose session is up.
func up(t *testing.T, ow *owned) string {
	t.Helper()

	a := started(t, ow.c)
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

// AN OWNER'S START IS CARRIED OUT BY ITS UNIT'S STATE AND JUDGED BY THE ATTEMPT IT BEGAN: an active
// unit's reload and an inactive one's start, each on an owner's ticket of the attempt recorded when
// it was asked (a stop only for a restart of an active unit), an earlier answer removed first; and
// its outcome is started only for a new attempt that runs and a start that answered done, ended for
// one whose agent recorded its end, not started for no new attempt, and could-not-tell for a new
// attempt whose start failed.
func TestAnOwnersStartIsCarriedOutByItsUnitsState(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state   string
		restart bool
		// begins is the job's new attempt, its end what that attempt's agent records.
		begins  bool
		end     *agentExit
		jobErr  error
		reloads int
		starts  int
		stop    bool
		outcome string
	}{
		"active, started": {state: unitActive, begins: true, reloads: 1,
			outcome: guestagentstate.StartStarted},
		"active, a restart": {state: unitActive, restart: true, begins: true, reloads: 1, stop: true,
			outcome: guestagentstate.StartStarted},
		"inactive, started": {state: unitInactive, begins: true, starts: 1,
			outcome: guestagentstate.StartStarted},
		"inactive, a restart is a start": {state: unitInactive, restart: true, begins: true, starts: 1,
			outcome: guestagentstate.StartStarted},
		"failed, started": {state: unitFailed, begins: true, starts: 1, outcome: guestagentstate.StartStarted},
		"ended as it started": {state: unitActive, begins: true, end: &agentExit{Code: 1}, reloads: 1,
			jobErr: errors.New("the session ended as it started"), outcome: guestagentstate.StartEnded},
		"no new attempt": {state: unitActive, reloads: 1, jobErr: errors.New("refused"),
			outcome: guestagentstate.StartNotStarted},
		"no new attempt, its start answered done": {state: unitInactive, starts: 1,
			outcome: guestagentstate.StartNotStarted},
		"a new attempt, its start failed": {state: unitActive, begins: true, reloads: 1,
			jobErr: errors.New("could not tell"), outcome: guestagentstate.StartUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ow := newOwned(t)
			before := ended(t, ow, c.state)

			if err := os.WriteFile(heldPath(ow.o.settle.ticket), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}

			var ticket agentRestart

			ow.jobErr = c.jobErr
			ow.onJob = func() {
				r, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly)
				if err != nil {
					t.Errorf("the job found no ticket: %v", err)
				}

				ticket = r

				if _, err := os.Stat(heldPath(ow.o.settle.ticket)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("an earlier answer stood as the job ran (%v)", err)
				}

				if c.begins {
					a := started(t, ow.c)

					if c.end != nil {
						end := *c.end
						end.Attempt = a.id

						if err := writeAgentExit(ow.c.state, end); err != nil {
							t.Error(err)
						}
					}
				}
			}

			a := ow.o.Admit(t.Context(), c.restart)
			if a.Start == nil {
				t.Fatalf("not admitted: %+v", a)
			}

			err := a.Start(t.Context())
			if (err != nil) != (c.jobErr != nil) {
				t.Errorf("the start answered %v, want an error only for its job's", err)
			}

			if ow.reloads != c.reloads || ow.starts != c.starts {
				t.Errorf("%d reloads and %d starts, want %d and %d", ow.reloads, ow.starts, c.reloads, c.starts)
			}

			want := agentRestart{Attempt: before, Request: a.Request, Owner: true, Stop: c.stop}
			if ticket != want {
				t.Errorf("the job's ticket is %+v, want %+v", ticket, want)
			}

			if r := ow.outcome(t); r.Request != a.Request || r.Outcome != c.outcome {
				t.Errorf("the owner's start is recorded %+v, want %s %s", r, a.Request, c.outcome)
			}
		})
	}
}

// AN OWNER'S TICKET IS A RESUME OF ITS CONVERSATION (#1462), never its prompt again, of the attempt
// recorded when it was asked: a begin's resume said to be begun here; no conversation started as
// its request says, its prompt dropped; a start that never recorded an attempt as its request says;
// a begin whose agent never recorded a hook with its prompt, never asked; an attempt replaced
// meanwhile refused; and an exit its owner chose no bar, the owner asking. Its attempts are the
// owner's.
func TestAnOwnersTicketResumesItsConversation(t *testing.T) {
	t.Parallel()

	const prompt = "Fix the flaky test."

	for name, c := range map[string]struct {
		cfg     agentStartConfig
		attempt int // 0 none recorded, 1 the ticket's, 2 another since
		hook    bool
		chose   bool
		refused bool
		want    agentStartConfig
	}{
		"a begin": {cfg: agentStartConfig{conversation: conversation}, attempt: 1,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"a resume": {cfg: agentStartConfig{conversation: conversation, resume: true}, attempt: 1,
			want: agentStartConfig{conversation: conversation, resume: true}},
		"a scheduled run's begin": {cfg: agentStartConfig{conversation: conversation, prompt: prompt,
			permissionMode: "acceptEdits"}, attempt: 1, hook: true,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true,
				permissionMode: "acceptEdits"}},
		"a scheduled run's begin that never ran": {cfg: agentStartConfig{conversation: conversation, prompt: prompt},
			attempt: 1, want: agentStartConfig{conversation: conversation, prompt: prompt}},
		"no conversation": {cfg: agentStartConfig{prompt: prompt}, attempt: 1, want: agentStartConfig{}},
		"no attempt recorded": {cfg: agentStartConfig{conversation: conversation, prompt: prompt},
			want: agentStartConfig{conversation: conversation, prompt: prompt}},
		"its owner exited it": {cfg: agentStartConfig{conversation: conversation}, attempt: 1, chose: true,
			want: agentStartConfig{conversation: conversation, resume: true, beganHere: true}},
		"an attempt since": {cfg: agentStartConfig{conversation: conversation}, attempt: 2, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			path := filepath.Join(filepath.Dir(sc.state), "agent-restart")

			ticket := agentRestart{Request: "0123456789abcdef0123456789abcdef", Owner: true}

			if c.attempt > 0 {
				a := started(t, sc)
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
			cfg.state, cfg.attempt = sc.state, sc.attempt

			got, r, err := restartOf(cfg, path, sc.rootOnly)
			if c.refused {
				if err == nil {
					t.Fatalf("a ticket of a replaced attempt started %+v", got)
				}

				return
			}

			if err != nil || r != ticket {
				t.Fatalf("restartOf answered %v (%+v), want the owner's ticket taken up", err, r)
			}

			want := c.want
			want.state, want.attempt, want.owner = sc.state, sc.attempt, true

			if got != want {
				t.Errorf("the start is %+v, want %+v", got, want)
			}
		})
	}
}

// THE UNIT'S START TAKES UP AN OWNER'S TICKET ALONE (#1462), of the attempt recorded now, its stop
// dropped: a supervisor's or a settle's ticket is a reload's, and a spent, absent or unreadable
// one leaves the start as its request says.
func TestTheUnitsStartTakesUpAnOwnersTicketAlone(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ticket *agentRestart
		raw    string
		spent  bool
		taken  bool
	}{
		"an owner's":       {ticket: &agentRestart{Owner: true, Stop: true}, taken: true},
		"a supervisor's":   {ticket: &agentRestart{}},
		"a settle's":       {ticket: &agentRestart{Settle: true}},
		"a spent owner's":  {ticket: &agentRestart{Owner: true}, spent: true},
		"none":             {},
		"one unreadable":   {raw: "{"},
		"settle and owner": {ticket: &agentRestart{Owner: true, Settle: true}},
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

			cfg := agentStartConfig{conversation: conversation, state: sc.state, attempt: sc.attempt}

			got, r, ok := ownersStart(cfg, path, sc.rootOnly)
			if ok != c.taken {
				t.Fatalf("taken %t (%+v), want %t", ok, r, c.taken)
			}

			if !ok {
				if got != cfg {
					t.Errorf("a ticket not taken changed the start to %+v", got)
				}

				return
			}

			if r.Stop || !r.Owner || !got.owner || !got.resume {
				t.Errorf("an owner's ticket was taken up as %+v, its start %+v; want an owner's resume, no stop", r, got)
			}
		})
	}
}

// AN OWNER'S ATTEMPT IS NAMED FOR THE SUPERVISOR BEFORE IT IS RECORDED, and any other attempt is
// never named: a start by hand counts on.
func TestAnOwnersAttemptIsNamedBeforeItIsRecorded(t *testing.T) {
	t.Parallel()

	for _, owner := range []bool{true, false} {
		sc := served(t)
		lineage := filepath.Join(filepath.Dir(sc.state), "agent-lineage")

		a, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
			conversation: conversation, owner: owner, lineage: lineage}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		if got := ownersAttempt(lineage, a.id, sc.rootOnly); got != owner {
			t.Errorf("an attempt begun by an owner %t is named the owner's: %t", owner, got)
		}

		// AN ATTEMPT BEGUN AFTER IT, BY HAND OR THE SUPERVISOR, IS NOT THE OWNER'S: the lineage names
		// the owner's attempt alone.
		later, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
			conversation: conversation, lineage: lineage}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		if ownersAttempt(lineage, later.id, sc.rootOnly) {
			t.Errorf("an attempt begun after an owner's (owner %t) is named the owner's", owner)
		}
	}

	// NAMED BEFORE IT IS RECORDED: a lineage that cannot be written is said, and the attempt is
	// still begun.
	sc := served(t)
	blocked := filepath.Join(filepath.Dir(sc.state), "blocked")

	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := beginAttempt(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
		conversation: conversation, owner: true, lineage: filepath.Join(blocked, "agent-lineage")},
		io.Discard); err != nil {
		t.Errorf("a lineage that could not be written kept the attempt from beginning: %v", err)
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
		"starting":           {record: &agentOwnerStart{Request: request, At: now, Outcome: "starting"}, wantRequest: request, wantOutcome: "starting"},
		"starting, lapsed":   {record: &agentOwnerStart{Request: request, At: now.Add(-ownerStartLapse - time.Second), Outcome: "starting"}, wantRequest: request, wantOutcome: "unknown"},
		"started":            {record: &agentOwnerStart{Request: request, At: now.Add(-time.Hour), Outcome: "started"}, wantRequest: request, wantOutcome: "started"},
		"not started":        {record: &agentOwnerStart{Request: request, At: now, Outcome: "not_started"}, wantRequest: request, wantOutcome: "not_started"},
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
