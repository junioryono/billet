package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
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

// ownerTicket is where the unit's start looks for an owner's ticket; a variable so a test names its
// own.
var ownerTicket = defaultAgentRestart

// agentStopWait bounds an owner's restart's wait for the session it ends: the agent's command
// passes the stop on after its grace and kills the agent after its own, and records its end then.
const agentStopWait = stopGrace + killGrace + 2*time.Second

// ownerStartLapse is how long past its asking a start still carried out may be: past it, one the
// service never finished recording (killed as it carried it out) reads as could-not-tell.
const ownerStartLapse = guestcheckout.AgentStartBound + time.Minute

// agentLineage names an attempt an owner's start began.
type agentLineage struct {
	Attempt string `json:"attempt"`
	Owner   bool   `json:"owner"`
}

var lineageMembers = map[string]bool{"attempt": true, "owner": true}

// ownersAttempt says attempt is one an owner's start began, as its lineage at path records; one
// that cannot be read says nothing.
func ownersAttempt(path, attempt string, roots func(iofs.FileInfo) bool) bool {
	var l agentLineage

	if err := readRootRecord(path, roots, lineageMembers, &l); err != nil {
		return false
	}

	return l.Owner && attemptRe.MatchString(l.Attempt) && l.Attempt == attempt
}

// ownersStart is c as the owner's ticket at path asks it of the unit's start, true only for an
// owner's ticket its start may act on: none, one that is not an owner's, or one spent or
// unreadable is false, and the start goes as its request says.
func ownersStart(c agentStartConfig, path string, roots func(iofs.FileInfo) bool) (agentStartConfig,
	agentRestart, bool,
) {
	if r, err := readRestart(path, roots); err != nil || !r.Owner {
		return c, agentRestart{}, false
	}

	owned, r, err := restartOf(c, path, roots)
	if err != nil {
		return c, agentRestart{}, false
	}

	// A STOP IS A RELOAD'S: a unit that is not running has no session to end.
	r.Stop = false

	return owned, r, true
}

// endSession ends the agent's session for an owner's restart of attempt, and answers only once
// its agent is proved ended, by the end its own command recorded, within agentStopWait: its tmux
// server is ended, as the account whose server it is, which hangs up the agent; its command passes
// a stop on and kills it past its time. A session that is not there is nothing to end.
func endSession(ctx context.Context, c agentStartConfig, account agentUser, environment []string,
	attempt string,
) error {
	running, err := agentRunning(ctx, c, account, environment)
	if err != nil || !running {
		return err
	}

	//nolint:gosec // G204: the image's own tmux, and the agent's own socket.
	cmd := exec.CommandContext(ctx, c.tmux, "-S", c.socket(), "kill-server")
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}

	// NOTHING TMUX SAYS IS READ, as at the start; a server already gone is no failure.
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return fmt.Errorf("end the agent's session for its owner's restart: %w", err)
		}
	}

	// ITS AGENT'S END, AS ITS COMMAND RECORDED IT: a session gone says nothing of an agent its
	// command still waits on. An attempt never recorded has no agent to wait for.
	if attempt == "" {
		return nil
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
		if now.Sub(r.At) > ownerStartLapse {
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
	// request is the agent's start's request, marker a settle's, and record the last owner's start.
	request, marker, record string
	// startUnit starts the agent's unit, which is not running.
	startUnit func(ctx context.Context) error
	now       func() time.Time
	log       io.Writer
}

var _ guestcheckout.Starter = agentOwner{}

// newAgentOwner is the guest's agentOwner, of unit by systemctl.
func newAgentOwner(systemctl, unit string, log io.Writer) agentOwner {
	u := systemdUnit{systemctl: systemctl, unit: unit}

	return agentOwner{settle: newAgentSettle(systemctl, unit),
		serve: agentServeConfig{state: defaultAgentState, cgroup: defaultAgentCgroup, attempt: defaultAgentAttempt,
			supervision: defaultAgentSupervision, isCgroup2: isCgroup2, readEvents: readCgroupEvents,
			rootOnly: rootOnly},
		request: defaultAgentRequest, marker: guestcheckout.SettledMarker, record: defaultAgentOwnerStart,
		startUnit: u.start, now: time.Now, log: log}
}

// Admit judges an owner's start, in this order: a settle that holds the agent (or whose marker
// cannot be read), no agent to start, a start systemd is carrying out, and the agent's session as
// the state service would answer it: one being started again by its supervisor, one that cannot be
// told, or, unless restart, one that is up. Admitted, the start's identity is recorded, root's,
// before it is answered.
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

	state, err := o.settle.unitState(ctx)

	switch {
	case err != nil:
		return refuse(guestcheckout.WhyAgent)
	case transitional[state]:
		return refuse(guestcheckout.WhyStarting)
	case state != unitActive && state != unitInactive && state != unitFailed:
		return refuse(guestcheckout.WhyAgent)
	}

	// A START OF THE AGENT UNDER WAY, by hand or the supervisor's, holds its lock.
	if starting, err := agentStarting(o.settle.attempt); err != nil {
		return refuse(guestcheckout.WhyAgent)
	} else if starting {
		return refuse(guestcheckout.WhyStarting)
	}

	switch answer := agentAnswer(o.serve)(ctx); answer.Session {
	case guestagentstate.SessionRestarting:
		return refuse(guestcheckout.WhyRestarting)
	case guestagentstate.SessionUnknown:
		return refuse(guestcheckout.WhyAgent)
	case guestagentstate.SessionUp:
		if state == unitActive && !restart {
			return refuse(guestcheckout.WhyRunning)
		}
	}

	// THE ATTEMPT IT ACTS ON, the one recorded now or none.
	attempt, err := readAttempt(o.settle.attempt, o.settle.rootOnly)

	switch {
	case errors.Is(err, os.ErrNotExist):
		attempt = ""
	case err != nil:
		return refuse(guestcheckout.WhyAgent)
	}

	request, err := newRequest()
	if err != nil {
		return refuse(guestcheckout.WhyAgent)
	}

	if err := o.recordOutcome(request, guestagentstate.StartStarting); err != nil {
		return refuse(guestcheckout.WhyAgent)
	}

	return guestcheckout.Admission{Request: request, Start: func(ctx context.Context) error {
		return o.carry(ctx, request, attempt, state, restart)
	}}
}

// carry carries an admitted start out: its ticket, then the unit's reload where it was active or
// its start where it was not; and records what became of it, judged by the attempt recorded after:
// none new is not started, a new one whose agent recorded its end ended as it started, and a new
// one that runs started, only where its start answered done.
func (o agentOwner) carry(ctx context.Context, request, attempt, state string, restart bool) error {
	outcome := guestagentstate.StartUnknown

	defer func() {
		if err := o.recordOutcome(request, outcome); err != nil {
			o.say(fmt.Sprintf("what became of the owner's start of the agent was not recorded: %v", err))
		}
	}()

	active := state == unitActive
	ticket := agentRestart{Attempt: attempt, Request: request, Owner: true, Stop: restart && active}

	// AN EARLIER ANSWER NEVER STANDS FOR THIS START: removed first.
	if err := os.Remove(heldPath(o.settle.ticket)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear an earlier start's answer: %w", err)
	}

	if err := writeRootRecord(o.settle.ticket, ticket); err != nil {
		return fmt.Errorf("ask the owner's start of the agent: %w", err)
	}

	var started error
	if active {
		started = o.settle.reload(ctx)
	} else {
		started = o.startUnit(ctx)
	}

	now, end, err := o.settle.recordedEnd()

	switch {
	case err != nil:
		return errors.Join(started, fmt.Errorf("read the attempt the owner's start began: %w", err))
	case now == "" || now == attempt:
		// NO NEW ATTEMPT: nothing was started, whatever held it back (a settle, a stop meanwhile, a
		// session that would not end, its attempt replaced first).
		outcome = guestagentstate.StartNotStarted
	case end != nil:
		outcome = guestagentstate.StartEnded
	case started == nil:
		outcome = guestagentstate.StartStarted
	}

	if started != nil {
		return fmt.Errorf("the owner's start of the agent: %w", started)
	}

	o.say("started the agent again at its owner's asking")

	return nil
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
