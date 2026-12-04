package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/regularfile"
)

// THE AGENT'S SUPERVISOR (#1391). The coding agent runs in a tmux session whose server ends
// with it, in the cgroup of its oneshot unit, which stays active once its start returns: so an
// agent that ends, by its owner's /exit or a crash, left nothing to start it again. The
// supervisor is a unit of its own, OUTSIDE THE AGENT'S CGROUP, since three readers take that
// cgroup holding a process to mean an agent is there (the state service's session, and a
// settle's end and the idle marker it leaves): it watches that cgroup and the attempt that
// runs, and when the attempt's session ends it judges how, from what the agent's own command
// recorded and what systemd and a settle say, and starts the agent again, through its unit's
// one start, only after a crash, backed off, at most guestagentstate.MaxRestarts times in a
// row. What it decided is its record, root's alone, which the state service answers from.

// The phases of the supervisor's record.
const (
	// phaseRunning is an attempt the supervisor started, or saw stay up: nothing to add to
	// what the state service reads.
	phaseRunning = "running"
	// phaseRestarting is an attempt whose agent ended unexpectedly and that the supervisor is
	// starting again.
	phaseRestarting = "restarting"
	// phaseExited is an attempt whose agent ended and that the supervisor does not start again.
	phaseExited = "exited"
)

// defaultAgentSupervision is where the supervisor keeps its record: in /run/billet, which only
// root writes, outside the agent's account's directory, so the account can neither name what
// the state service answers nor reset the count of restarts.
const defaultAgentSupervision = "/run/billet/agent-supervision"

const (
	// superviseEvery is how often the supervisor reads the agent's cgroup and attempt: two
	// small files, no process.
	superviseEvery = time.Second
	// agentStable is how long an attempt must stay up for its restarts to stop counting.
	agentStable = 10 * time.Minute
	// restartBackOff is the wait before the first restart, doubled at each after it.
	restartBackOff = 2 * time.Second
	// restartBound bounds one restart of the agent's unit, its start's own minute and the
	// scatter within it, and systemd's stop of what it held.
	restartBound = 3 * time.Minute
	// activeBound bounds systemd's answer whether the agent's unit is active.
	activeBound = 10 * time.Second
	// maxSupervision bounds the supervisor's record as it is read.
	maxSupervision = 512
)

// agentSupervision is the supervisor's record: the attempt it concerns, what the supervisor
// decided of it, how its agent ended (none while running), and how many times in a row the
// supervisor has started it again.
type agentSupervision struct {
	Attempt  string    `json:"attempt"`
	Phase    string    `json:"phase"`
	Exit     string    `json:"exit"`
	Restarts int       `json:"restarts"`
	At       time.Time `json:"at"`
}

var supervisionMembers = map[string]bool{"attempt": true, "phase": true, "exit": true, "restarts": true,
	"at": true}

// check refuses a record the supervisor would not write.
func (r agentSupervision) check() error {
	ended := map[string]bool{guestagentstate.ExitDeliberate: true, guestagentstate.ExitStopped: true,
		guestagentstate.ExitCrashed: true, guestagentstate.ExitUnknown: true}

	switch {
	case !attemptRe.MatchString(r.Attempt):
		return errors.New("the supervisor's record names no attempt")
	case r.Restarts < 0 || r.Restarts > guestagentstate.MaxRestarts:
		return errors.New("the supervisor's record counts restarts out of bounds")
	case r.Phase == phaseRunning && r.Exit == "":
	case r.Phase == phaseRestarting && (r.Exit == guestagentstate.ExitCrashed || r.Exit == guestagentstate.ExitUnknown):
	case r.Phase == phaseExited && ended[r.Exit]:
	default:
		return errors.New("the supervisor's record is not one of its phases")
	}

	return nil
}

// readSupervision is the supervisor's record at path: a regular file root alone may write,
// reached without following a link, one record that check accepts. os.ErrNotExist when
// there is none.
func readSupervision(path string, rootOnly func(iofs.FileInfo) bool) (agentSupervision, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentSupervision{}, os.ErrNotExist
		}

		return agentSupervision{}, err
	}
	defer f.Close()

	if !rootOnly(st) {
		return agentSupervision{}, errors.New("the supervisor's record is not a file root alone may write")
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxSupervision+1))
	if err != nil || len(raw) > maxSupervision {
		return agentSupervision{}, errors.New("the supervisor's record could not be read whole")
	}

	var r agentSupervision
	if !decodeExact(raw, supervisionMembers, &r) || r.check() != nil {
		return agentSupervision{}, errors.New("the supervisor's record is not one")
	}

	return r, nil
}

// writeSupervision installs r at path whole, root's, readable by the state service.
func writeSupervision(path string, r agentSupervision) error {
	if err := r.check(); err != nil {
		return err
	}

	out, err := json.Marshal(r)
	if err != nil {
		return err
	}

	_, err = (durablefile.Installer{}).Install(filepath.Dir(path), filepath.Base(path), 0o644,
		func(w io.Writer) error {
			_, err := w.Write(append(out, '\n'))

			return err
		})

	return err
}

// agentSupervisor watches the agent c describes and starts it again after a crash.
type agentSupervisor struct {
	// c is where the agent's session, attempt and end are read, and the record kept: the
	// state service's own readers.
	c agentServeConfig
	// request is the root's request the agent's unit starts from, and marker a settle's.
	request, marker string
	// unitState asks systemd what state the agent's unit is in, and restart restarts it: the
	// one start every attempt goes through.
	unitState func(ctx context.Context) (string, error)
	restart   func(ctx context.Context) error
	log       io.Writer

	// seen is the attempt last read, up whether its session was seen up since, upSince when,
	// and restarts how many times in a row the supervisor has started the agent again.
	seen     string
	up       bool
	upSince  time.Time
	restarts int
}

// run supervises until ctx ends.
func (s *agentSupervisor) run(ctx context.Context) {
	s.load()

	tick := time.NewTicker(superviseEvery)
	defer tick.Stop()

	for {
		s.step(ctx)

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// load takes up the record an earlier supervisor left for the attempt that runs now: its
// count of restarts, which root's record alone keeps, and a restart it was waiting on, which
// is judged again.
func (s *agentSupervisor) load() {
	attempt, err := readAttempt(s.c.attempt, s.c.rootOnly)
	if err != nil {
		return
	}

	r, err := readSupervision(s.c.supervision, s.c.rootOnly)
	if err != nil || r.Attempt != attempt {
		return
	}

	s.seen, s.restarts, s.up = attempt, r.Restarts, r.Phase == phaseRestarting
}

// step reads the attempt and its session once, and judges an attempt whose session it saw up
// and now sees down.
func (s *agentSupervisor) step(ctx context.Context) {
	attempt, err := readAttempt(s.c.attempt, s.c.rootOnly)
	if err != nil {
		// NO ATTEMPT YET, or one that cannot be read: nothing to judge.
		return
	}

	if attempt != s.seen {
		// ANOTHER START'S ATTEMPT, its own count: a start by hand, a refused removal's or a
		// restart's that the record already names.
		s.seen, s.up, s.upSince, s.restarts = attempt, false, time.Time{}, 0

		if r, err := readSupervision(s.c.supervision, s.c.rootOnly); err == nil && r.Attempt == attempt {
			s.restarts = r.Restarts
		}
	}

	switch agentSessionOf(s.c) {
	case guestagentstate.SessionUp:
		if !s.up {
			s.up, s.upSince = true, time.Now()
		}

		// UP LONG ENOUGH, its restarts no longer count against it.
		if s.restarts > 0 && time.Since(s.upSince) >= agentStable {
			s.restarts = 0
			s.record(attempt, phaseRunning, "")
		}

		return
	case guestagentstate.SessionDown:
		if s.up {
			s.judge(ctx, attempt)
		}
	}
}

// judge decides what becomes of attempt, whose session ended: nothing, under a settle or a
// stop of its unit; exited, by its own choice, its stop, a start that named no conversation
// or a crash past the limit; or started again.
func (s *agentSupervisor) judge(ctx context.Context, attempt string) {
	// A SETTLE ENDED IT for its VM's stop, and a refused removal starts it again: never a crash.
	if held, err := s.settled(); err != nil || held {
		if err == nil {
			s.up = false
			s.say("the agent's session ended under a settle for its VM's stop; it is not started again here")
		}

		return
	}

	// ITS UNIT STOPPED OR RESTARTING, by systemd for a person or a refused removal: the start
	// that follows is someone else's. One that cannot be told is judged again.
	if state, err := s.unitState(ctx); err != nil || state != unitActive {
		if err == nil {
			s.up = false
		}

		return
	}

	// A RETRY follows a restart of the supervisor's own that ended as it started, which left
	// the unit failed rather than active.
	retry := false

	for {
		how := s.how(attempt)

		switch conversation, err := s.conversation(); {
		case how == guestagentstate.ExitDeliberate || how == guestagentstate.ExitStopped:
			s.exited(attempt, how, "it ended by its own choice or its stop")

			return
		case err != nil || conversation == "":
			// NEVER --continue, and a new conversation is not the one its owner was in.
			s.exited(attempt, how, "its start named no conversation to resume")

			return
		case s.restarts >= guestagentstate.MaxRestarts:
			s.exited(attempt, how, fmt.Sprintf("it ended %d times in a row", s.restarts+1))

			return
		}

		s.restarts++
		s.record(attempt, phaseRestarting, how)

		next, started, ok := s.restartAfter(ctx, attempt, backOff(s.restarts), retry)
		if !ok {
			return
		}

		if started {
			s.seen, s.up, s.upSince = next, true, time.Now()
			s.record(next, phaseRunning, "")

			return
		}

		// A START THAT ENDED AS IT STARTED is one more end of the same agent.
		attempt, retry = next, true
	}
}

// restartAfter waits out wait, then, if the agent is still the ended attempt and nothing
// else holds it, restarts its unit on a resume of its conversation. It answers the attempt
// that runs after, whether the restart started the agent, and false when it gave up on
// restarting: ctx ended, or something else now decides (another start, a settle, its unit
// stopped). A retry takes the unit failed, as its own restart that ended left it.
func (s *agentSupervisor) restartAfter(ctx context.Context, attempt string, wait time.Duration, retry bool,
) (string, bool, bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return attempt, false, false
	case <-timer.C:
	}

	// AGAIN, AFTER THE WAIT: whatever started it meanwhile, or stopped its VM, decides.
	if now, err := readAttempt(s.c.attempt, s.c.rootOnly); err != nil || now != attempt ||
		agentSessionOf(s.c) != guestagentstate.SessionDown {
		s.up = false
		s.clear()

		return attempt, false, false
	}

	if until, held, err := guestcheckout.SettledUntil(s.marker, time.Now()); err != nil || held {
		// ITS START IS OWED: a settle that found it between attempts found no agent, and a
		// refused removal starts it only where its marker says one is owed.
		if err == nil {
			if err := guestcheckout.MarkStartOwed(s.marker, until); err != nil {
				s.say(fmt.Sprintf("a settle came as the agent was to start again, and its start could not be "+
					"marked owed: %v", err))
			}
		}

		s.up = false
		s.clear()

		return attempt, false, false
	}

	if state, err := s.unitState(ctx); err != nil || (state != unitActive && (!retry || state != unitFailed)) {
		s.up = false
		s.clear()

		return attempt, false, false
	}

	if err := s.resumeRequest(); err != nil {
		s.say(fmt.Sprintf("the agent's start could not be made a resume, so it is not started again: %v", err))

		return attempt, false, true
	}

	s.say(fmt.Sprintf("starting the agent again on its conversation, restart %d of %d", s.restarts,
		guestagentstate.MaxRestarts))

	rerr := s.restart(ctx)

	next, err := readAttempt(s.c.attempt, s.c.rootOnly)
	if err != nil {
		next = attempt
	}

	switch {
	case rerr == nil:
		return next, true, true
	case ctx.Err() != nil:
		return next, false, false
	}

	// A SETTLE THAT CAME MEANWHILE held the start back, and marked it owed itself.
	if _, held, err := guestcheckout.SettledUntil(s.marker, time.Now()); err != nil || held {
		s.up = false
		s.clear()

		return next, false, false
	}

	s.say(fmt.Sprintf("the agent did not start again: %v", rerr))

	return next, false, true
}

// backOff is the wait before the nth restart in a row: 2, 4, 8, 16 and 32 seconds.
func backOff(n int) time.Duration { return restartBackOff << (n - 1) }

// settled says whether a settle's marker holds now.
func (s *agentSupervisor) settled() (bool, error) {
	_, held, err := guestcheckout.SettledUntil(s.marker, time.Now())

	return held, err
}

// how is how attempt's agent ended, as its command recorded it: unknown where it recorded
// nothing this reads.
func (s *agentSupervisor) how(attempt string) string {
	e, err := readAgentExit(s.c.state, attempt)
	if err != nil {
		return guestagentstate.ExitUnknown
	}

	return e.how()
}

// conversation is the conversation the agent's start names.
func (s *agentSupervisor) conversation() (string, error) {
	req, err := readRequestFile(s.request, s.c.rootOnly)
	if err != nil {
		return "", err
	}

	return req.Conversation, nil
}

// resumeRequest makes the agent's start a resume of its conversation, whole: its prompt
// dropped, since a scheduled run asks it once, its permission mode kept, and, where this
// guest's own start began the conversation, said so, so a resume of one Claude Code never
// kept is begun under its id instead.
func (s *agentSupervisor) resumeRequest() error {
	req, err := readRequestFile(s.request, s.c.rootOnly)
	if err != nil {
		return err
	}

	if req.Conversation == "" {
		return errors.New("its start names no conversation")
	}

	req.BeganHere = req.BeganHere || !req.Resume
	req.Resume, req.Prompt = true, ""

	out, err := json.Marshal(req)
	if err != nil {
		return err
	}

	// ROOT'S, AS THE WORKSPACE'S START WROTE IT, which the unit's start reads alone.
	_, err = (durablefile.Installer{}).Install(filepath.Dir(s.request), filepath.Base(s.request), 0o644,
		func(w io.Writer) error {
			_, err := w.Write(out)

			return err
		})

	return err
}

// exited records attempt as exited, how, and says why.
func (s *agentSupervisor) exited(attempt, how, why string) {
	s.up = false
	s.record(attempt, phaseExited, how)
	s.say(fmt.Sprintf("the agent's session ended (%s) and is not started again: %s", how, why))
}

// record installs the supervisor's record of attempt; one that cannot be written is said,
// and the state service answers from the session alone.
func (s *agentSupervisor) record(attempt, phase, how string) {
	r := agentSupervision{Attempt: attempt, Phase: phase, Exit: how, Restarts: s.restarts, At: time.Now().UTC()}

	if err := writeSupervision(s.c.supervision, r); err != nil {
		s.say(fmt.Sprintf("the supervisor's record could not be written: %v", err))
	}
}

// clear removes the supervisor's record, whose restart something else now decides.
func (s *agentSupervisor) clear() {
	if err := os.Remove(s.c.supervision); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.say(fmt.Sprintf("the supervisor's record could not be removed: %v", err))
	}
}

func (s *agentSupervisor) say(msg string) { _, _ = fmt.Fprintln(s.log, msg) }

// systemdUnit is the agent's unit as systemctl, by an absolute path, answers for it.
type systemdUnit struct{ systemctl, unit string }

// The states of the agent's unit the supervisor acts in.
const (
	unitActive = "active"
	unitFailed = "failed"
)

// state is systemd's word on the unit's state: "active" with status 0, another state it names
// with any status, and anything else could not tell.
func (u systemdUnit) state(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, activeBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	out, err := exec.CommandContext(ctx, u.systemctl, "is-active", "--", u.unit).Output()

	state := strings.TrimSpace(string(out))
	if len(out) > 64 {
		return "", errors.New("systemctl's answer whether the agent's unit is active is past its bound")
	}

	_, isExit := errors.AsType[*exec.ExitError](err)

	switch {
	case err == nil && state == unitActive:
		return state, nil
	case (err == nil || isExit) && inactiveStates[state]:
		return state, nil
	default:
		return "", fmt.Errorf("could not tell whether the agent's unit is active: %w", errors.Join(err,
			errors.New("systemctl named no state it has")))
	}
}

// inactiveStates are the states systemctl is-active names other than active.
var inactiveStates = map[string]bool{"inactive": true, unitFailed: true, "activating": true, "deactivating": true,
	"reloading": true, "maintenance": true, "refreshing": true}

// restart restarts the unit, within restartBound: its one start, and its stop before.
func (u systemdUnit) restart(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, restartBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	if out, err := exec.CommandContext(ctx, u.systemctl, "restart", "--", u.unit).CombinedOutput(); err != nil {
		return fmt.Errorf("restart %s: %w (%d bytes said)", u.unit, err, len(out))
	}

	return nil
}

// agentSupervise is `billet guest agent supervise` (#1391): root, by the image's
// billet-guest-agent-supervise unit, which a workspace's start starts beside the agent's state
// service, outside the agent's unit's cgroup.
func agentSupervise(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent supervise", env.Stdout)

	s := agentSupervisor{c: agentServeConfig{isCgroup2: isCgroup2, readEvents: readCgroupEvents, rootOnly: rootOnly},
		log: env.Stderr}
	unit := systemdUnit{}

	fs.StringVar(&s.c.state, "state", defaultAgentState, "where the agent's command records how it ended")
	fs.StringVar(&s.c.cgroup, "cgroup", defaultAgentCgroup, "the cgroup of the unit that starts the agent")
	fs.StringVar(&s.c.attempt, "attempt", defaultAgentAttempt, "where the agent's start records its attempt, root's")
	fs.StringVar(&s.c.supervision, "supervision", defaultAgentSupervision, "where this keeps its record, root's")
	fs.StringVar(&s.request, "request", defaultAgentRequest, "the agent's start's request, root's")
	fs.StringVar(&s.marker, "marker", guestcheckout.SettledMarker, "a settle's marker")
	fs.StringVar(&unit.unit, "unit", defaultAgentUnit, "the agent's unit")
	fs.StringVar(&unit.systemctl, "systemctl", "/usr/bin/systemctl", "systemctl, by an absolute path")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	for _, path := range []string{s.c.state, s.c.cgroup, s.c.attempt, s.c.supervision, s.request, s.marker,
		unit.systemctl} {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("billet guest agent supervise: %q is not an absolute path", path)
		}
	}

	s.unitState, s.restart = unit.state, unit.restart

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	s.run(ctx)

	return nil
}
