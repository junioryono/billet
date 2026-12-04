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
// settle's end and the idle marker it leaves). Each second it reads the attempt that runs and
// that cgroup; when an attempt's agent has ended it judges how, from what the agent's own
// command recorded and what systemd and a settle say, and only after a crash asks for a
// restart, backed off, at most guestagentstate.MaxRestarts times in a row. Everything it is
// waiting on is in its record, root's alone, which the state service answers from and a
// successor takes up.
//
// A RESTART IS ITS UNIT'S RELOAD, never its restart: systemd refuses to reload a unit that is
// not active (a person's or a settle's stop stays a stop), runs the reload in the unit's own
// cgroup, and leaves the unit active when it fails (systemd 255, measured 2026-12-04). The
// reload's start (`billet guest agent start --restart`) acts only while the attempt the
// supervisor judged is still the one recorded, under the start's own lock, so a start that
// replaced it meanwhile is never undone.

// The phases of the supervisor's record.
const (
	// phaseRunning is an attempt the supervisor started, or saw stay up: nothing to add to
	// what the state service reads.
	phaseRunning = "running"
	// phaseRestarting is an attempt whose agent ended unexpectedly and that the supervisor is
	// starting again once Due has passed.
	phaseRestarting = "restarting"
	// phaseExited is an attempt whose agent ended and that the supervisor does not start again.
	phaseExited = "exited"
)

// The supervisor's files: its record, and the restart it asks of the agent's unit's reload.
// In /run/billet, which only root writes, outside the agent's account's directory, so the
// account can neither name what the state service answers nor reset the count of restarts.
const (
	defaultAgentSupervision = "/run/billet/agent-supervision"
	defaultAgentRestart     = "/run/billet/agent-restart"
)

const (
	// superviseEvery is how often the supervisor reads the agent's cgroup and attempt: two
	// small files, no process.
	superviseEvery = time.Second
	// agentStable is how long an attempt must stay up for its restarts to stop counting.
	agentStable = 10 * time.Minute
	// restartBackOff is the wait before the first restart, doubled at each after it.
	restartBackOff = 2 * time.Second
	// restartBound bounds one reload of the agent's unit: its start's own minute and the
	// scatter within it.
	restartBound = 3 * time.Minute
	// activeBound bounds systemd's answer whether the agent's unit is active.
	activeBound = 10 * time.Second
	// maxSupervision bounds the supervisor's record as it is read.
	maxSupervision = 512
)

// agentSupervision is the supervisor's record: the attempt its phase concerns, what the
// supervisor decided of it, how its agent ended (none while running), how many times in a row
// the supervisor has started the agent again (whatever attempt runs, until one stays up), and,
// while restarting, when the restart is due.
type agentSupervision struct {
	Attempt  string    `json:"attempt"`
	Phase    string    `json:"phase"`
	Exit     string    `json:"exit"`
	Restarts int       `json:"restarts"`
	Due      time.Time `json:"due"`
	At       time.Time `json:"at"`
}

var supervisionMembers = map[string]bool{"attempt": true, "phase": true, "exit": true, "restarts": true,
	"due": true, "at": true}

// check refuses a record the supervisor would not write.
func (r agentSupervision) check() error {
	ended := map[string]bool{guestagentstate.ExitDeliberate: true, guestagentstate.ExitStopped: true,
		guestagentstate.ExitCrashed: true, guestagentstate.ExitUnknown: true}

	switch {
	case !attemptRe.MatchString(r.Attempt):
		return errors.New("the supervisor's record names no attempt")
	case r.Restarts < 0 || r.Restarts > guestagentstate.MaxRestarts:
		return errors.New("the supervisor's record counts restarts out of bounds")
	case r.Phase != phaseRestarting && !r.Due.IsZero():
		return errors.New("the supervisor's record holds a restart's time beside no restart")
	case r.Phase == phaseRunning && r.Exit == "":
	case r.Phase == phaseRestarting && r.Restarts > 0 && !r.Due.IsZero() &&
		(r.Exit == guestagentstate.ExitCrashed || r.Exit == guestagentstate.ExitUnknown):
	case r.Phase == phaseExited && ended[r.Exit]:
	default:
		return errors.New("the supervisor's record is not one of its phases")
	}

	return nil
}

// readSupervision is the record at path: a regular file root alone may write, reached without
// following a link, one record that check accepts. os.ErrNotExist when there is none.
func readSupervision(path string, rootOnly func(iofs.FileInfo) bool) (agentSupervision, error) {
	var r agentSupervision

	if err := readRootRecord(path, rootOnly, supervisionMembers, &r); err != nil {
		return agentSupervision{}, err
	}

	if r.check() != nil {
		return agentSupervision{}, errors.New("the supervisor's record is not one")
	}

	return r, nil
}

// readRootRecord decodes the record at path into v: a regular file root alone may write,
// reached without following a link, of at most maxSupervision bytes, exactly one object of
// members. os.ErrNotExist when there is none.
func readRootRecord(path string, rootOnly func(iofs.FileInfo) bool, members map[string]bool, v any) error {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}

		return err
	}
	defer f.Close()

	if !rootOnly(st) {
		return fmt.Errorf("%s is not a file root alone may write", path)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxSupervision+1))
	if err != nil || len(raw) > maxSupervision {
		return fmt.Errorf("%s could not be read whole", path)
	}

	if !decodeExact(raw, members, v) {
		return fmt.Errorf("%s is not one record", path)
	}

	return nil
}

// writeRootRecord installs v at path whole, root's, readable by the state service and the
// agent's start.
func writeRootRecord(path string, v any) error {
	out, err := json.Marshal(v)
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

// agentRestart is the restart the supervisor asks of the agent's unit's reload: of the
// attempt it judged, which the reload's start acts on only while it is still the one recorded.
type agentRestart struct {
	Attempt string `json:"attempt"`
}

var restartMembers = map[string]bool{"attempt": true}

// readRestart is the restart at path, as readSupervision reads its record.
func readRestart(path string, rootOnly func(iofs.FileInfo) bool) (agentRestart, error) {
	var r agentRestart

	if err := readRootRecord(path, rootOnly, restartMembers, &r); err != nil {
		return agentRestart{}, err
	}

	if !attemptRe.MatchString(r.Attempt) {
		return agentRestart{}, errors.New("the supervisor's restart names no attempt")
	}

	return r, nil
}

// agentSupervisor watches the agent c describes and starts it again after a crash.
type agentSupervisor struct {
	// c is where the agent's session, attempt and end are read, and the record kept: the
	// state service's own readers.
	c agentServeConfig
	// request is the root's request the agent's unit starts from, restartFile the restart the
	// supervisor asks of its reload, and marker a settle's.
	request, restartFile, marker string
	// unitState asks systemd what state the agent's unit is in, and reload reloads it: the
	// one start every restart goes through.
	unitState func(ctx context.Context) (string, error)
	reload    func(ctx context.Context) error
	log       io.Writer

	// seen is the attempt last read, up whether its session was seen up since, upSince when,
	// and judged the attempt whose end was decided.
	seen, judged string
	up           bool
	upSince      time.Time
	// restarts is how many times in a row the supervisor has started the agent again, and
	// pending the restart it is waiting to ask.
	restarts int
	pending  *pendingRestart
}

// pendingRestart is a restart the supervisor decided: of attempt, whose agent ended how, due
// at due.
type pendingRestart struct {
	attempt, how string
	due          time.Time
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

// load takes up what an earlier supervisor's record says: its count of restarts, which root's
// record alone keeps, a restart it was waiting to ask, which is asked when it was due and
// charged nothing more, and an attempt it judged exited.
func (s *agentSupervisor) load() {
	r, err := readSupervision(s.c.supervision, s.c.rootOnly)
	if err != nil {
		return
	}

	s.restarts = r.Restarts

	switch r.Phase {
	case phaseRestarting:
		s.pending = &pendingRestart{attempt: r.Attempt, how: r.Exit, due: r.Due}
	case phaseExited:
		s.judged = r.Attempt
	}
}

// step reads the attempt and its session once, carries a pending restart on, and judges an
// attempt whose agent ended: its command recorded its end, or its session, seen up, is down.
func (s *agentSupervisor) step(ctx context.Context) {
	attempt, err := readAttempt(s.c.attempt, s.c.rootOnly)
	if err != nil {
		// NO ATTEMPT YET, or one that cannot be read: nothing to judge, and nothing pending is
		// let go of.
		return
	}

	if s.pending != nil {
		s.carry(ctx, attempt)

		return
	}

	if attempt != s.seen {
		s.seen, s.up, s.upSince = attempt, false, time.Time{}
	}

	if s.judged == attempt {
		return
	}

	// ITS COMMAND RECORDED ITS END, whatever its unit's cgroup still holds: a process the agent
	// started and left running (a server it ran in the background) keeps the cgroup populated
	// after the agent itself has ended.
	switch session := agentSessionOf(s.c); {
	case s.endRecorded(attempt):
	case session == guestagentstate.SessionUp:
		if !s.up {
			s.up, s.upSince = true, time.Now()
		}

		// UP LONG ENOUGH, its restarts no longer count against it.
		if s.restarts > 0 && time.Since(s.upSince) >= agentStable {
			s.restarts = 0

			if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
				s.restarts = 1
			}
		}

		return
	case session != guestagentstate.SessionDown || !s.up:
		// NOT SEEN UP YET, or a session that cannot be told: nothing ended that it knows of.
		return
	}

	s.judge(ctx, attempt)
}

// endRecorded says attempt's command left a record of how its agent ended; one that cannot be
// looked up says nothing, and the session decides.
func (s *agentSupervisor) endRecorded(attempt string) bool {
	_, err := os.Lstat(filepath.Join(s.c.state, exitName(attempt)))

	return err == nil
}

// judge decides what becomes of attempt, whose agent ended: nothing, under a settle or a stop
// of its unit; exited, by its own choice, its stop, a start that named no conversation, or a
// crash past the limit; or a restart, recorded before anything waits on it. Whatever it cannot
// tell is judged again at the next step, and charges nothing.
func (s *agentSupervisor) judge(ctx context.Context, attempt string) {
	how := s.how(attempt)
	crash := how == guestagentstate.ExitCrashed || how == guestagentstate.ExitUnknown

	// UNDER A SETTLE for its VM's stop, which ended it, or found it already ended: never a
	// crash to restart here. One that ended unexpectedly is the settle's to start again, so a
	// refused removal does; marked under the marker's own lock, and only while it holds.
	switch held, err := s.settled(crash); {
	case err != nil:
		return
	case held:
		s.judged = attempt
		s.say("the agent's session ended under a settle for its VM's stop; it is not started again here")

		return
	}

	// ITS UNIT STOPPED OR RESTARTING, by systemd for a person or a refused removal: the start
	// that follows is someone else's.
	switch state, err := s.unitState(ctx); {
	case err != nil:
		return
	case state != unitActive:
		s.judged = attempt

		return
	}

	if !crash {
		s.exited(attempt, how, "it ended by its own choice or its stop")

		return
	}

	switch conversation, err := s.conversation(); {
	case err != nil:
		// ITS REQUEST UNREAD IS NO REQUEST THAT NAMED NONE: judged again.
		return
	case conversation == "":
		// NEVER --continue, and a new conversation is not the one its owner was in.
		s.exited(attempt, how, "its start named no conversation to resume")

		return
	case s.restarts >= guestagentstate.MaxRestarts:
		s.exited(attempt, how, fmt.Sprintf("it ended %d times in a row", s.restarts+1))

		return
	}

	// RECORDED BEFORE ANYTHING WAITS ON IT, or not decided at all: the state service answers
	// restarting, never the ended agent's record, from the moment a restart is pending.
	p := &pendingRestart{attempt: attempt, how: how, due: time.Now().Add(backOff(s.restarts + 1))}

	s.restarts++
	if err := s.record(attempt, phaseRestarting, how, p.due); err != nil {
		s.restarts--

		return
	}

	s.pending = p
	s.say(fmt.Sprintf("the agent's session ended (%s); starting it again on its conversation at %s, restart %d "+
		"of %d", how, p.due.UTC().Format(time.RFC3339), s.restarts, guestagentstate.MaxRestarts))
}

// carry carries the pending restart on at a step that read attempt: let go of once another
// attempt runs (its start's or someone else's), or once a settle or a stop decides; asked of
// the unit's reload once it is due and nothing decided otherwise. Whatever it cannot tell is
// asked again at the next step, and charges nothing.
func (s *agentSupervisor) carry(ctx context.Context, attempt string) {
	p := s.pending

	if attempt != p.attempt {
		// ANOTHER ATTEMPT RUNS: what is judged now is it, under the count so far.
		s.pending = nil
		s.seen, s.up, s.upSince = attempt, false, time.Time{}

		if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
			s.say(fmt.Sprintf("the supervisor's record of a new attempt could not be written: %v", err))
		}

		return
	}

	if time.Now().Before(p.due) {
		return
	}

	// A SETTLE THAT CAME WHILE IT WAITED found no agent: it is handed the start, so a refused
	// removal gives it.
	switch held, err := s.settled(true); {
	case err != nil:
		return
	case held:
		s.letGo(attempt, "a settle came as the agent was to start again; a refused removal starts it")

		return
	}

	switch state, err := s.unitState(ctx); {
	case err != nil:
		return
	case state != unitActive:
		s.letGo(attempt, "the agent's unit was stopped as the agent was to start again")

		return
	}

	if err := writeRootRecord(s.restartFile, agentRestart{Attempt: attempt}); err != nil {
		s.say(fmt.Sprintf("the agent's restart could not be asked: %v", err))

		return
	}

	rerr := s.reload(ctx)

	// THE ATTEMPT AFTER IT DECIDES: a new one is the restart's, or a start's that came first,
	// taken up at the next step; the same one is a start that never began an attempt (held
	// back by a settle, refused, or a reload systemd refused), judged again as one more end.
	switch now, err := readAttempt(s.c.attempt, s.c.rootOnly); {
	case err != nil || now != attempt:
		return
	case rerr != nil:
		s.say(fmt.Sprintf("the agent did not start again: %v", rerr))
	default:
		s.say("the agent's start began no attempt")
	}

	s.pending = nil
	s.seen, s.up, s.judged = attempt, true, ""
}

// letGo lets the pending restart of attempt go, saying why: its record is taken away, so the
// state service answers the session alone.
func (s *agentSupervisor) letGo(attempt, why string) {
	s.pending = nil
	s.judged = attempt
	s.say(why)

	if err := os.Remove(s.c.supervision); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.say(fmt.Sprintf("the supervisor's record could not be removed: %v", err))
	}
}

// backOff is the wait before the nth restart in a row: 2, 4, 8, 16 and 32 seconds.
func backOff(n int) time.Duration { return restartBackOff << (n - 1) }

// settled says whether a settle's marker holds now; where owe, the agent's start is handed to
// it, under its lock and only while it holds.
func (s *agentSupervisor) settled(owe bool) (bool, error) {
	if owe {
		return guestcheckout.MarkHeldStartOwed(s.marker, time.Now())
	}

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

// exited records attempt as exited, how, and says why.
func (s *agentSupervisor) exited(attempt, how, why string) {
	if err := s.record(attempt, phaseExited, how, time.Time{}); err != nil {
		return
	}

	s.judged = attempt
	s.say(fmt.Sprintf("the agent's session ended (%s) and is not started again: %s", how, why))
}

// record installs the supervisor's record of attempt; one that cannot be written is said, and
// answered, so nothing proceeds as though the state service could answer from it.
func (s *agentSupervisor) record(attempt, phase, how string, due time.Time) error {
	r := agentSupervision{Attempt: attempt, Phase: phase, Exit: how, Restarts: s.restarts, Due: due,
		At: time.Now().UTC()}

	err := r.check()
	if err == nil {
		err = writeRootRecord(s.c.supervision, r)
	}

	if err != nil {
		s.say(fmt.Sprintf("the supervisor's record could not be written: %v", err))
	}

	return err
}

func (s *agentSupervisor) say(msg string) { _, _ = fmt.Fprintln(s.log, msg) }

// systemdUnit is the agent's unit as systemctl, by an absolute path, answers for it.
type systemdUnit struct{ systemctl, unit string }

// The states of the agent's unit the supervisor acts in.
const unitActive = "active"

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

	//nolint:errcheck // the match is the answer: an exit status of systemctl's own, never a second error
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
var inactiveStates = map[string]bool{"inactive": true, "failed": true, "activating": true, "deactivating": true,
	"reloading": true, "maintenance": true, "refreshing": true}

// reload reloads the unit, within restartBound: its start, asked of a restart, run in the unit's
// own cgroup, and refused by systemd when the unit is not active.
func (u systemdUnit) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, restartBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	if out, err := exec.CommandContext(ctx, u.systemctl, "reload", "--", u.unit).CombinedOutput(); err != nil {
		return fmt.Errorf("reload %s: %w (%d bytes said)", u.unit, err, len(out))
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
	fs.StringVar(&s.restartFile, "restart", defaultAgentRestart, "the restart this asks of the unit's reload, root's")
	fs.StringVar(&s.marker, "marker", guestcheckout.SettledMarker, "a settle's marker")
	fs.StringVar(&unit.unit, "unit", defaultAgentUnit, "the agent's unit")
	fs.StringVar(&unit.systemctl, "systemctl", "/usr/bin/systemctl", "systemctl, by an absolute path")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	for _, path := range []string{s.c.state, s.c.cgroup, s.c.attempt, s.c.supervision, s.request, s.restartFile,
		s.marker, unit.systemctl} {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("billet guest agent supervise: %q is not an absolute path", path)
		}
	}

	s.unitState, s.reload = unit.state, unit.reload

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	s.run(ctx)

	return nil
}
