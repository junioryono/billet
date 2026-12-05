package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// THE OWNER'S START OF THE AGENT (#1462). The workspace's owner, or a collaborator the owner
// shared it with, asks the agent started again on its conversation, or a running one's session
// ended and started again, through the guest's checkout service. It is judged at once
// (agentOwner.Admit): refused while a settle holds the agent, while its supervisor is starting it
// again, while a start is under way, or, unless a restart was asked, while its session is up; and
// then carried out the way the guest's other restarts are, on a ticket naming the attempt recorded
// when it was asked: the unit's reload where the unit is active, so systemd refuses it for a unit
// stopped meanwhile, or the unit's start where it is not, the owner's own act. Its start resumes
// the conversation and never asks a scheduled run's prompt again, and names each attempt it begins
// in a lineage the supervisor takes up afresh, its count of restarts at none. What became of it is
// kept, root's, under the identity its answer named, and the state service answers it.

// The owner's start's files, each root's, in /run/billet beside the agent's other records.
const (
	// defaultAgentLineage is where an owner's start names each attempt it begins, before the
	// attempt is recorded, for the supervisor.
	defaultAgentLineage = "/run/billet/agent-lineage"
	// defaultAgentOwnerStart is the last owner's start and what became of it.
	defaultAgentOwnerStart = "/run/billet/agent-owner-start"
)

// ownerTicket is where the unit's start looks for an owner's ticket.
var ownerTicket = defaultAgentRestart

// agentStopWait bounds an owner's restart's wait for the session it ends: the agent's command
// passes the stop on after its grace and kills the agent after its own, and records its end then.
const agentStopWait = stopGrace + killGrace + 2*time.Second

// ownerStartLapse is how long past its asking a start still carried out may be: past it, one the
// service never finished recording (killed as it carried it out) reads as could-not-tell.
const ownerStartLapse = guestcheckout.AgentStartBound + time.Minute

// agentLineage is what began an attempt, named by every start before it records the attempt: an
// owner's start (#1462), by the request its ticket carried, whose attempts the supervisor counts
// restarts from none for; and whether the attempt was its conversation's begin with a scheduled
// run's prompt, the one attempt that may have been asked it (#1321).
type agentLineage struct {
	Attempt string `json:"attempt"`
	Owner   bool   `json:"owner"`
	Request string `json:"request"`
	Prompt  bool   `json:"prompt"`
	// Replaced is an attempt that replaced an earlier one of its start, which ended as it began
	// (#1464).
	Replaced bool `json:"replaced"`
	// PromptAsked is a scheduled run whose prompt an agent before this attempt was asked, or may
	// have been (#1464): a hook of the agent it replaced recorded, or that agent's record or
	// lineage could not be read, or its lineage said so. Kept from attempt to attempt, so no later
	// begin asks it again.
	PromptAsked bool `json:"prompt_asked"`
}

var lineageMembers = map[string]bool{"attempt": true, "owner": true, "request": true, "prompt": true,
	"replaced": true, "prompt_asked": true}

// promptAskedBefore says the lineage at path holds that a scheduled run's prompt was asked of an
// agent before attempt, or may: a lineage whose write failed is not there or names another
// attempt, so one that is not there, cannot be read or names another attempt may say so. None
// where no attempt is recorded before (a first begin), or no lineage is kept.
func promptAskedBefore(path, attempt string, roots func(iofs.FileInfo) bool) bool {
	if path == "" || attempt == "" {
		return false
	}

	var l agentLineage
	if err := readRootRecord(path, roots, lineageMembers, &l); err != nil || l.Attempt != attempt {
		return true
	}

	return l.PromptAsked
}

// defaultAgentFinished is where a scheduled run's finish is latched before its agent is started
// again (#1464), root's.
const defaultAgentFinished = "/run/billet/agent-finished"

// agentFinish is a scheduled run's attempt whose agent recorded it finished before another
// attempt replaced it, and when the supervisor or that attempt's begin latched it.
type agentFinish struct {
	Attempt string    `json:"attempt"`
	At      time.Time `json:"at"`
}

var finishMembers = map[string]bool{"attempt": true, "at": true}

// latchedFinish is the attempt whose finish is latched at path: "" where none is, and an error
// where one may be and cannot be read.
func latchedFinish(path string, roots func(iofs.FileInfo) bool) (string, error) {
	attempt, _, err := latchedFinishAt(path, roots)

	return attempt, err
}

// latchedFinishAt is latchedFinish and when it was latched, RFC 3339 in UTC to the second.
func latchedFinishAt(path string, roots func(iofs.FileInfo) bool) (string, string, error) {
	var f agentFinish

	switch err := readRootRecord(path, roots, finishMembers, &f); {
	case errors.Is(err, os.ErrNotExist):
		return "", "", nil
	case err != nil:
		return "", "", err
	case !attemptRe.MatchString(f.Attempt) || f.At.IsZero():
		return "", "", errors.New("the scheduled run's latched finish is not one")
	}

	return f.Attempt, f.At.UTC().Truncate(time.Second).Format(time.RFC3339), nil
}

// runFinished says a scheduled run's finish is latched at path, or may be: one that cannot be read
// may say so, and no run is told to go on over it.
func runFinished(path string, roots func(iofs.FileInfo) bool) bool {
	if path == "" {
		return false
	}

	attempt, err := latchedFinish(path, roots)

	return err != nil || attempt != ""
}

// mayHaveFinished says the agent of attempt recorded it finished, or its hooks' record cannot be
// read and may say so: the continuation is never sent on could-not-tell.
func mayHaveFinished(state, attempt string) bool {
	if attempt == "" {
		return false
	}

	rec := guestagentstate.ReadRecord(filepath.Join(state, recordName(attempt)))

	return rec.State == guestagentstate.StateUnknown ||
		rec.State == guestagentstate.StateFinished && rec.Attempt == attempt
}

// finishedBefore says the agent of attempt recorded it finished, as its hooks' record in state
// says: a record that cannot be read, or of another attempt, is no finish.
func finishedBefore(state, attempt string) bool {
	if attempt == "" {
		return false
	}

	rec := guestagentstate.ReadRecord(filepath.Join(state, recordName(attempt)))

	return rec.State == guestagentstate.StateFinished && rec.Attempt == attempt
}

// latchFinish latches attempt's finish at path, root's, at now, where no finish is latched already;
// a latch there that cannot be read may be one, and is never written over.
func latchFinish(path, attempt string, roots func(iofs.FileInfo) bool, now time.Time) error {
	// THE FIRST FINISH STANDS: the run finished then, whatever finished after.
	switch a, err := latchedFinish(path, roots); {
	case err != nil:
		return fmt.Errorf("a finish latched before cannot be read: %w", err)
	case a != "":
		return nil
	}

	return writeRootRecord(path, agentFinish{Attempt: attempt, At: now.UTC().Truncate(time.Second)})
}

// lineageOf is attempt's lineage at path, and false where it names another attempt or cannot be
// read: what it says of no other attempt is nothing.
func lineageOf(path, attempt string, roots func(iofs.FileInfo) bool) (agentLineage, bool) {
	var l agentLineage

	if path == "" || readRootRecord(path, roots, lineageMembers, &l) != nil || !attemptRe.MatchString(l.Attempt) ||
		l.Attempt != attempt {
		return agentLineage{}, false
	}

	return l, true
}

// ownersAttempt says attempt is one an owner's start began, as its lineage at path records; one
// that cannot be read says nothing.
func ownersAttempt(path, attempt string, roots func(iofs.FileInfo) bool) bool {
	l, ok := lineageOf(path, attempt, roots)

	return ok && l.Owner
}

// ownerStartUnderWay says the owner's start request is the one recorded at path as still under
// way, at now; none recorded is false, and a record that cannot be read is an error.
func ownerStartUnderWay(path, request string, roots func(iofs.FileInfo) bool, now time.Time) (bool, error) {
	var r agentOwnerStart

	switch err := readRootRecord(path, roots, ownerStartMembers, &r); {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}

	// A CLOCK STEPPED BACK PAST A MINUTE NAMES NO START UNDER WAY: its age cannot be told.
	age := now.Sub(r.At)

	return r.Request == request && r.Outcome == guestagentstate.StartStarting && age >= -time.Minute &&
		age <= ownerStartLapse, nil
}

// ownerStartRecord is where the unit's start and its reload read whether an owner's start is under
// way: the state service's record.
var ownerStartRecord = defaultAgentOwnerStart

// errOwnerStartOver is an owner's ticket whose start its record no longer says is under way: refused
// or carried out, it is no later start's to act on.
var errOwnerStartOver = errors.New("the owner's start this ticket names is no longer under way, so nothing is " +
	"started on it")

// ownerTicketHolds checks an owner's ticket r is one its start's record at path says is under way,
// at now: errOwnerStartOver where it is not, and an error where the record cannot be read.
func ownerTicketHolds(path string, r agentRestart, roots func(iofs.FileInfo) bool, now time.Time) error {
	switch outstanding, err := ownerStartUnderWay(path, r.Request, roots, now); {
	case err != nil:
		return errOwnerTicketUnread
	case !outstanding:
		return errOwnerStartOver
	}

	return nil
}

// errOwnerTicketUnread is an owner's ticket the unit's start could not read: what it asks cannot
// be told, so nothing is started on it, nor as the request says.
var errOwnerTicketUnread = errors.New("the agent's restart could not be read, so nothing is started")

// ownersStart is c as the owner's ticket at path asks it of the unit's start, true only for an
// owner's ticket its start may act on: none, ANOTHER ASKER'S (a reload's alone, whatever its own
// rules make of it), or an owner's spent (its attempt no longer the one recorded) is false, and the
// start goes as its request says; one that is there and cannot be read, or an owner's its rules
// refuse, is an error, and nothing is started.
func ownersStart(c agentStartConfig, path, record string, roots func(iofs.FileInfo) bool) (agentStartConfig,
	agentRestart, bool, error,
) {
	first, err := readRestart(path, roots)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return c, agentRestart{}, false, nil
	case err != nil:
		return c, agentRestart{}, false, errOwnerTicketUnread
	case !first.Owner:
		return c, agentRestart{}, false, nil
	}

	owned, r, err := restartOf(c, path, roots)

	switch {
	case err != nil && r.Request == "":
		// READ AGAIN, AND NO LONGER READ: what it asks now cannot be told.
		return c, agentRestart{}, false, errOwnerTicketUnread
	case !r.Owner || errors.Is(err, errRestartSpent):
		// ANOTHER ASKER'S SINCE, OR SPENT: never the unit's start's to act on; another owner's is held to
		// its own start's record below.
		return c, agentRestart{}, false, nil
	}

	// AN OWNER'S TICKET IS TAKEN UP ONLY WHILE ITS START IS UNDER WAY, as the owner's start's record
	// says: one its start has ended on, refused or carried out, is no later start's to act on.
	switch held := ownerTicketHolds(record, r, roots, time.Now()); {
	case errors.Is(held, errOwnerStartOver):
		return c, agentRestart{}, false, nil
	case held != nil:
		return c, agentRestart{}, false, held
	case err != nil:
		return c, agentRestart{}, false, fmt.Errorf("the owner's start of the agent: %w", err)
	}

	// A STOP IS A RELOAD'S: a unit that is not running has no session to end.
	r.Stop = false

	return owned, r, true, nil
}

// endSession ends the agent's session for an owner's restart of attempt, and answers only once its
// agent is proved ended, by the end its own command recorded, within agentStopWait: its own tmux
// session, by its exact name, as the account whose server it is, which hangs the agent up, and its
// command passes a stop on and kills it past its time. Nothing else on that server is ended. THE
// AGENT'S RECORDED END IS THE PROOF, WHATEVER TMUX SAYS: a session renamed, or one gone while its
// agent still ends, is no agent proved ended, and nothing is started over it.
func endSession(ctx context.Context, c agentStartConfig, account agentUser, environment []string,
	attempt string,
) error {
	// NO ATTEMPT RECORDED, NO AGENT EVER STARTED: an attempt is recorded before its session is. Its
	// session up all the same is an agent nothing accounts for, left as it is, and nothing is started
	// over it; JUDGED BEFORE ANYTHING IS ENDED, since a session ended is no longer one tmux shows
	// while its agent may still be ending.
	if attempt == "" {
		if running, err := agentRunning(ctx, c, account, environment); err != nil || running {
			return errors.New("an agent's session runs with no attempt recorded, so nothing is started over it")
		}

		return nil
	}

	//nolint:gosec // G204: the image's own tmux, its socket and a fixed session name.
	cmd := exec.CommandContext(ctx, c.tmux, "-S", c.socket(), "kill-session", "-t", "="+agentSession)
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}

	// NOTHING TMUX SAYS IS READ, as at the start; no server or no such session is no failure here,
	// the recorded end deciding.
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return fmt.Errorf("end the agent's session for its owner's restart: %w", err)
		}
	}

	if _, err := awaitAgentExit(ctx, c.state, attempt, agentStopWait); err != nil {
		return fmt.Errorf("the agent its owner restarts was not proved ended, so nothing is started: %w", err)
	}

	return nil
}

// agentOwnerStart is the last owner's start and what became of it: its identity, when it was
// asked, and its outcome in guestagentstate's closed set.
type agentOwnerStart struct {
	Request string    `json:"request"`
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
}

var ownerStartMembers = map[string]bool{"request": true, "at": true, "outcome": true}

// ownerStartOf is the last owner's start recorded at path, as the state service answers it, at
// now: its identity and outcome, a start still recorded as carried out past ownerStartLapse
// answered could-not-tell; none where there is none or it cannot be read.
func ownerStartOf(path string, roots func(iofs.FileInfo) bool, now time.Time) (string, string) {
	var r agentOwnerStart

	if path == "" || readRootRecord(path, roots, ownerStartMembers, &r) != nil ||
		!guestcheckout.IsStartRequest(r.Request) {
		return "", ""
	}

	switch r.Outcome {
	case guestagentstate.StartStarting:
		// A CLOCK STEPPED BACK PAST A MINUTE IS AN AGE THAT CANNOT BE TOLD, as the unit's start reads it.
		if age := now.Sub(r.At); age < -time.Minute || age > ownerStartLapse {
			return r.Request, guestagentstate.StartUnknown
		}
	case guestagentstate.StartStarted, guestagentstate.StartEnded, guestagentstate.StartNotStarted,
		guestagentstate.StartUnknown:
	default:
		return "", ""
	}

	return r.Request, r.Outcome
}

// agentOwner is the guest's agent as an owner's start judges and carries it out.
type agentOwner struct {
	// settle reads the attempt that runs and its end, and asks systemd's state and reload.
	settle agentSettle
	// serve is the state service's own reading of the agent, the one judge of its session.
	serve agentServeConfig
	// request is the agent's start's request, marker a settle's, record the last owner's start, and
	// lineage what began the attempt recorded now.
	request, marker, record, lineage string
	// startUnit starts the agent's unit, which is not running; unitJob is the job systemd holds for
	// it, "" where none.
	startUnit func(ctx context.Context) error
	unitJob   func(ctx context.Context) (string, error)
	now       func() time.Time
	log       io.Writer
}

var _ guestcheckout.Starter = agentOwner{}

// newAgentOwner is the guest's agentOwner, of unit by systemctl: its session read from that unit's
// own cgroup, as systemd places a service with no slice of its own, by its full name.
func newAgentOwner(systemctl, unit string, log io.Writer) agentOwner {
	u := systemdUnit{systemctl: systemctl, unit: unit}

	service := unit
	if !strings.Contains(service, ".") {
		service += ".service"
	}

	return agentOwner{settle: newAgentSettle(systemctl, unit),
		serve: agentServeConfig{state: defaultAgentState, cgroup: filepath.Join(filepath.Dir(defaultAgentCgroup), service),
			attempt: defaultAgentAttempt, supervision: defaultAgentSupervision, isCgroup2: isCgroup2,
			readEvents: readCgroupEvents, rootOnly: rootOnly},
		request: defaultAgentRequest, marker: guestcheckout.SettledMarker, record: defaultAgentOwnerStart,
		lineage: defaultAgentLineage, startUnit: u.start, unitJob: u.job, now: time.Now, log: log}
}

// Admit judges an owner's start, in this order: a settle that holds the agent (or whose marker
// cannot be read), no agent to start, a start systemd is carrying out or one its workspace's start
// has yet to ask, and the agent's session as the state service would answer it: one being started
// again by its supervisor, one that cannot be told, or, unless restart, one that is up. ALL OF IT OF
// ONE ATTEMPT: the attempt recorded is read before and after, and one recorded meanwhile is a start
// under way. Admitted, the start's identity is recorded, root's, before it is answered.
func (o agentOwner) Admit(ctx context.Context, restart bool) guestcheckout.Admission {
	refuse := func(why string) guestcheckout.Admission { return guestcheckout.Admission{Why: why} }

	if held, _, err := guestcheckout.SettleOf(o.marker, o.now()); err != nil || held {
		return refuse(guestcheckout.WhySettling)
	}

	switch _, err := readRequestFile(o.request, o.settle.rootOnly); {
	case errors.Is(err, os.ErrNotExist):
		return refuse(guestcheckout.WhyNoAgent)
	case err != nil:
		return refuse(guestcheckout.WhyAgent)
	}

	// THE ATTEMPT IT ACTS ON, the one recorded now or none.
	attempt, err := readAttempt(o.settle.attempt, o.settle.rootOnly)

	switch {
	case errors.Is(err, os.ErrNotExist):
		attempt = ""
	case err != nil:
		return refuse(guestcheckout.WhyAgent)
	}

	state, err := o.settle.unitState(ctx)

	switch {
	case err != nil:
		return refuse(guestcheckout.WhyAgent)
	case transitional[state]:
		return refuse(guestcheckout.WhyStarting)
	case state != unitActive && state != unitInactive && state != unitFailed:
		return refuse(guestcheckout.WhyAgent)
	case state == unitInactive && attempt == "":
		// NEVER STARTED, AND NEVER FAILED: its workspace's start, which writes its request first, has
		// yet to ask the unit's, and would end an owner's start it came after.
		return refuse(guestcheckout.WhyStarting)
	}

	// A START OF THE AGENT UNDER WAY, by hand or the supervisor's, holds its lock.
	if starting, err := agentStarting(o.settle.attempt); err != nil {
		return refuse(guestcheckout.WhyAgent)
	} else if starting {
		return refuse(guestcheckout.WhyStarting)
	}

	answer := agentAnswer(o.serve)(ctx)

	switch answer.Session {
	case guestagentstate.SessionRestarting:
		return refuse(guestcheckout.WhyRestarting)
	case guestagentstate.SessionUnknown:
		return refuse(guestcheckout.WhyAgent)
	case guestagentstate.SessionUp:
		switch {
		case attempt == "":
			// AN AGENT UP WITH NO ATTEMPT RECORDED is one nothing accounts for, whose end nothing
			// would prove: nothing is started over it, nor its session ended.
			return refuse(guestcheckout.WhyAgent)
		case state == unitActive && !restart:
			return refuse(guestcheckout.WhyRunning)
		}
	}

	// THE SAME ATTEMPT STILL: one recorded meanwhile is another start's, under way.
	switch now, err := readAttempt(o.settle.attempt, o.settle.rootOnly); {
	case errors.Is(err, os.ErrNotExist) && attempt == "":
	case err != nil:
		if errors.Is(err, os.ErrNotExist) {
			return refuse(guestcheckout.WhyStarting)
		}

		return refuse(guestcheckout.WhyAgent)
	case now != attempt:
		return refuse(guestcheckout.WhyStarting)
	}

	request, err := newRequest()
	if err != nil {
		return refuse(guestcheckout.WhyAgent)
	}

	if err := o.recordOutcome(request, guestagentstate.StartStarting); err != nil {
		return refuse(guestcheckout.WhyAgent)
	}

	return guestcheckout.Admission{Request: request, Start: func(ctx context.Context) error {
		// A SESSION ENDED ONLY WHERE ONE WAS UP: one already down has no end to wait for.
		return o.carry(ctx, request, attempt, state, restart && answer.Session == guestagentstate.SessionUp)
	}, Abandon: func() {
		// NEVER CARRIED OUT, its asker never having heard it accepted.
		if err := o.recordOutcome(request, guestagentstate.StartNotStarted); err != nil {
			o.say(fmt.Sprintf("an owner's start abandoned was not recorded so: %v", err))
		}
	}}
}

// carry carries an admitted start out: its ticket, then the unit's reload where it was active or
// its start where it was not; and records what became of it, judged by the attempt recorded after
// AND WHAT BEGAN IT: only an attempt its lineage says this start began is this start's, ended as it
// started where its agent recorded its end, and started where its start answered done with its
// session up and its attempt still recorded; no attempt recorded since, with nothing still under
// way, is not started; any other attempt is could-not-tell; and a start whose systemctl failed while
// its context ended, or its unit still moves or holds a job, leaves its record starting, which
// lapses to could-not-tell: its job may still run. A systemctl that answered done is proof its job
// is over.
func (o agentOwner) carry(ctx context.Context, request, attempt, state string, stop bool) error {
	outcome := guestagentstate.StartUnknown

	// LEFT STARTING WHERE SYSTEMD'S JOB MAY STILL MOVE: the unit's start still takes up this start's
	// ticket as its own while its record says so, and the record lapses to could-not-tell.
	leave := false

	defer func() {
		if leave {
			o.say("the owner's start of the agent failed while its job may still run; its record is left starting")

			return
		}

		if err := o.recordOutcome(request, outcome); err != nil {
			o.say(fmt.Sprintf("what became of the owner's start of the agent was not recorded: %v", err))
		}
	}()

	active := state == unitActive
	ticket := agentRestart{Attempt: attempt, Request: request, Owner: true, Stop: stop && active}

	// ITS TICKET ALONE: the answer a held restart leaves beside it is its own asker's to read.
	if err := writeRootRecord(o.settle.ticket, ticket); err != nil {
		return fmt.Errorf("ask the owner's start of the agent: %w", err)
	}

	var started error
	if active {
		started = o.settle.reload(ctx)
	} else {
		started = o.startUnit(ctx)
	}

	// THIS START'S JOB MAY STILL RUN only where systemctl failed while its context ended, or its unit
	// still moves or systemd holds a job for it: its record is then left starting, decided once,
	// before anything else is read, so no failed read closes it. A systemctl that answered done is
	// proof its job is over, and a unit moving after it moves for another's job: could-not-tell, the
	// job systemd holds then asked of nobody. Whether anything moves is asked before the attempt is
	// read: a job that ends between the two is read as it ended.
	moving := o.moving(ctx, started != nil)
	if started != nil && (ctx.Err() != nil || moving) {
		leave = true

		return fmt.Errorf("the owner's start of the agent: %w", started)
	}

	now, end, err := o.settle.recordedEnd()
	lineage, began := lineageOf(o.lineage, now, o.settle.rootOnly)
	ours := began && lineage.Owner && lineage.Request == request

	switch {
	case err != nil:
		return errors.Join(started, fmt.Errorf("read the attempt the owner's start began: %w", err))
	case moving:
		// MOVING FOR ANOTHER'S JOB, this start's done: what it did cannot be told.
	case ours && end != nil:
		outcome = guestagentstate.StartEnded
	case ours && started == nil:
		// ANSWERED DONE IS STARTED ONLY ON ITS SESSION UP, AND OF ITS OWN ATTEMPT STILL: a start a
		// settle ended before its agent ran answers done too, and a session read after another
		// attempt replaced it is that attempt's.
		if o.sessionUp(ctx) && o.stillAttempt(now) {
			outcome = guestagentstate.StartStarted
		}
	case now != attempt:
		// ANOTHER ATTEMPT, OR ONE WHOSE ORIGIN CANNOT BE TOLD: this start's may have run between
		// the two, and what became of it is could-not-tell.
	default:
		// NOTHING NEW RECORDED, AND NOTHING UNDER WAY: whatever held it back (a settle, a stop
		// meanwhile, a session that would not end, a ticket another asker's took the place of).
		outcome = guestagentstate.StartNotStarted
	}

	// A CALLER GONE WHILE IT WAS JUDGED IS NO FINAL WORD: what it read may be cut short.
	if ctx.Err() != nil {
		outcome = guestagentstate.StartUnknown
	}

	if started != nil {
		return fmt.Errorf("the owner's start of the agent: %w", started)
	}

	if outcome == guestagentstate.StartStarted {
		o.say("started the agent again at its owner's asking")
	} else {
		o.say("the owner's start of the agent was carried out, and what became of it is " + outcome)
	}

	return nil
}

// stillAttempt says attempt is still the one recorded.
func (o agentOwner) stillAttempt(attempt string) bool {
	now, err := readAttempt(o.settle.attempt, o.settle.rootOnly)

	return err == nil && now == attempt
}

// sessionUp says the agent's session is up, as the state service would answer it now.
func (o agentOwner) sessionUp(ctx context.Context) bool {
	return agentAnswer(o.serve)(ctx).Session == guestagentstate.SessionUp
}

// moving says systemd is still moving the agent's unit, or could not say, asked within its own
// bound whatever ctx says: a start still under way may yet record an attempt; and, where jobs, that
// systemd holds a job for it, or could not say, asked within a bound of its own.
func (o agentOwner) moving(ctx context.Context, jobs bool) bool {
	asked, cancel := context.WithTimeout(context.WithoutCancel(ctx), unitAskBound)
	defer cancel()

	state, err := o.settle.unitState(asked)
	if err != nil || transitional[state] {
		return true
	}

	if !jobs {
		return false
	}

	// A JOB QUEUED AND NOT YET RUN leaves the unit's state as it was: Job names a job waiting
	// behind another while the unit is still inactive, and the job while it runs, and is empty once
	// it is done (measured 2026-12-05, systemd 255). No asker of it is could-not-tell.
	if o.unitJob == nil {
		return true
	}

	asked, cancelJob := context.WithTimeout(context.WithoutCancel(ctx), unitAskBound)
	defer cancelJob()

	job, err := o.unitJob(asked)

	return err != nil || job != ""
}

// recordOutcome records request's outcome, root's, whole.
func (o agentOwner) recordOutcome(request, outcome string) error {
	return writeRootRecord(o.record, agentOwnerStart{Request: request, At: o.now().UTC(), Outcome: outcome})
}

func (o agentOwner) say(msg string) {
	if o.log != nil {
		_, _ = fmt.Fprintln(o.log, msg)
	}
}

// The state of the agent's unit an owner's start acts on, beside unitActive and unitInactive.
const unitFailed = "failed"

// job is the job systemd holds for the unit, its id, or "" where it holds none; anything else
// could not tell. Its caller bounds it.
func (u systemdUnit) job(ctx context.Context) (string, error) {
	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	out, err := exec.CommandContext(ctx, u.systemctl, "show", "--property=Job", "--value", "--", u.unit).Output()
	if err != nil {
		return "", fmt.Errorf("ask %s's job: %w", u.unit, err)
	}

	if len(out) > 32 {
		return "", errors.New("systemctl's answer of the agent's unit's job is past its bound")
	}

	job := strings.TrimSpace(string(out))
	if len(job) > 20 || strings.Trim(job, "0123456789") != "" {
		return "", errors.New("systemctl's answer of the agent's unit's job is not one")
	}

	return job, nil
}

// start starts the unit, within restartBound, never over another job.
func (u systemdUnit) start(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, restartBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	out, err := exec.CommandContext(ctx, u.systemctl, "start", "--job-mode=fail", "--", u.unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("start %s: %w (%d bytes said)", u.unit, err, len(out))
	}

	return nil
}
