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

// agentRestart is the restart asked of the agent's unit's reload: of the attempt its asker
// judged, which the reload's start acts on only while it is still the one recorded, under the
// asker's own Request. Settle is a refused removal's start again (#1463), which starts as its
// request says where it names no conversation, as the unit's restart did, and which may name no
// attempt where a start a settle held back recorded none; the supervisor's starts only a resume
// of the attempt it names. Owner is the workspace's owner's start (#1462), of the attempt
// recorded when it was asked, or none, by the unit's reload or its start: a resume of the
// conversation, never its prompt, and Stop ends a session still running first. Held is the
// start's answer, beside the restart (heldPath), that a settle held that request back, so its
// asker asks again once the settle lets go.
type agentRestart struct {
	Attempt string `json:"attempt"`
	Request string `json:"request"`
	Settle  bool   `json:"settle"`
	Owner   bool   `json:"owner"`
	Stop    bool   `json:"stop"`
	Held    bool   `json:"held"`
}

var restartMembers = map[string]bool{"attempt": true, "request": true, "settle": true, "owner": true,
	"stop": true, "held": true}

// heldPath is where the start acting on the restart at path answers that a settle held it back.
func heldPath(path string) string { return path + ".held" }

// readRestart is the restart at path, as readSupervision reads its record.
func readRestart(path string, rootOnly func(iofs.FileInfo) bool) (agentRestart, error) {
	var r agentRestart

	if err := readRootRecord(path, rootOnly, restartMembers, &r); err != nil {
		return agentRestart{}, err
	}

	switch {
	case !attemptRe.MatchString(r.Request) || !attemptRe.MatchString(r.Attempt) && (r.Attempt != "" ||
		!r.Settle && !r.Owner):
		return agentRestart{}, errors.New("the agent's restart names no attempt it may act on")
	case r.Settle && r.Owner || r.Stop && !r.Owner:
		// ONE ASKER'S, and a stop only an owner's.
		return agentRestart{}, errors.New("the agent's restart is not one asker's")
	}

	return r, nil
}

// agentSupervisor watches the agent c describes and starts it again after a crash.
type agentSupervisor struct {
	// c is where the agent's session, attempt and end are read, and the record kept: the
	// state service's own readers.
	c agentServeConfig
	// request is the root's request the agent's unit starts from, restartFile the restart the
	// supervisor asks of its reload, marker a settle's, settleNote the attempt a settle ended, and
	// lineage the attempt an owner's start began (#1462).
	request, restartFile, marker, settleNote, lineage string
	// finished is where a scheduled run's finish is latched before its agent is started again
	// (#1464), root's.
	finished string
	// unitState asks systemd what state the agent's unit is in, and reload reloads it: the
	// one start every restart goes through.
	unitState func(ctx context.Context) (string, error)
	reload    func(ctx context.Context) error
	log       io.Writer

	// loaded says the record an earlier supervisor left was read, or proved absent: nothing is
	// judged before, so a record that could not be read never resets the count.
	loaded bool
	// seen is the attempt last read, up whether its session was seen up (or a start of the
	// supervisor's own said it was), upSince since when without a break, judged the attempt
	// whose end was decided, settled one whose end was first seen while a settle held, and
	// fresh the owner's attempt whose count was recorded as none.
	seen, judged, settled, fresh string
	// latchSaid is the attempt whose finish could not be latched, said once.
	latchSaid string
	up        bool
	upSince   time.Time
	// restarts is how many times in a row the supervisor has started the agent again, and
	// pending the restart it is waiting to ask, or asked.
	restarts int
	pending  *pendingRestart
}

// pendingRestart is a restart the supervisor decided: of attempt, whose agent ended how, due
// at due, and whether its reload was asked, under request, after which it is never asked again
// but only read back.
type pendingRestart struct {
	attempt, how, request  string
	due, askedAt, answered time.Time
	asked                  bool
}

// run supervises until ctx ends.
func (s *agentSupervisor) run(ctx context.Context) {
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
// charged nothing more, an attempt it judged exited, and one it saw running. It answers whether
// the record was read or proved absent; one that could not be read is asked again.
func (s *agentSupervisor) load() bool {
	r, err := readSupervision(s.c.supervision, s.c.rootOnly)

	switch {
	case errors.Is(err, os.ErrNotExist):
		s.loaded = true

		return true
	case err != nil:
		return false
	}

	s.restarts, s.loaded = r.Restarts, true

	// THE ATTEMPT A RECORD NAMES IS ACCOUNTED FOR BY WHOEVER WROTE IT (#1462): an owner's attempt's
	// record is written after its count was reset, so a successor never resets it again, even where
	// its lineage cannot be read now and can be later. A count kept that its writer could not reset
	// errs toward fewer restarts.
	s.fresh = r.Attempt

	switch r.Phase {
	case phaseRestarting:
		s.pending = &pendingRestart{attempt: r.Attempt, how: r.Exit, due: r.Due}
	case phaseExited:
		s.judged = r.Attempt
	case phaseRunning:
		s.seen, s.up, s.upSince = r.Attempt, true, time.Now()
	}

	return true
}

// step reads the attempt and its session once, carries a pending restart on, and judges an
// attempt whose agent ended: its command recorded its end, or its session, seen up, is down.
func (s *agentSupervisor) step(ctx context.Context) {
	if !s.loaded && !s.load() {
		return
	}

	attempt, err := readAttempt(s.c.attempt, s.c.rootOnly)
	if err != nil {
		// NO ATTEMPT YET, or one that cannot be read: nothing to judge, and nothing pending is
		// let go of; a stretch it could not see is no stretch up.
		s.upSince = time.Time{}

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

	// AN ATTEMPT ITS OWNER'S START BEGAN IS A LINEAGE OF ITS OWN (#1462): its restarts are counted
	// from none, which is recorded before it is believed, so a successor counts from none too. A
	// start by hand, or the supervisor's own, counts on.
	if s.fresh != attempt && !s.scheduled() && ownersAttempt(s.lineage, attempt, s.c.rootOnly) {
		if s.restarts > 0 {
			kept := s.restarts

			s.restarts = 0
			if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
				s.restarts = kept

				return
			}

			s.say("the agent was started again by its owner; its restarts are counted from none")
		}

		s.fresh = attempt
	}

	// ITS COMMAND RECORDED ITS END, whatever its unit's cgroup still holds: a process the agent
	// started and left running (a server it ran in the background) keeps the cgroup populated
	// after the agent itself has ended. A record that cannot be read is no record that is not
	// there: it may say the agent exited by its own choice.
	_, err = readAgentExit(s.c.state, attempt)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// AN UNBROKEN STRETCH UP is what clears the count: one it could not see breaks it.
		s.upSince = time.Time{}

		return
	}

	recorded := err == nil

	switch session := agentSessionOf(s.c); {
	case recorded:
	case session == guestagentstate.SessionUp:
		s.up = true
		if s.upSince.IsZero() {
			s.upSince = time.Now()
		}

		// UP LONG ENOUGH, its restarts no longer count against it: the count kept until that is
		// recorded.
		// A SCHEDULED RUN'S COUNT IS ITS WHOLE RUN'S (#1464): never cleared, so its agent is started
		// again at most MaxRestarts times in all.
		if s.restarts > 0 && time.Since(s.upSince) >= agentStable && !s.scheduled() {
			kept := s.restarts

			s.restarts = 0
			if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
				s.restarts = kept
			}
		}

		return
	case session != guestagentstate.SessionDown || !s.up:
		// NOT SEEN UP YET, or a session that cannot be told: nothing ended that it knows of.
		s.upSince = time.Time{}

		return
	}

	s.upSince = time.Time{}
	s.judge(ctx, attempt)
}

// endOf is how attempt's agent ended, as its command recorded it, read once its end was seen:
// unknown where it recorded nothing, and false where its record could not be read, which may say
// its owner chose it.
func (s *agentSupervisor) endOf(attempt string) (string, bool) {
	end, err := readAgentExit(s.c.state, attempt)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return guestagentstate.ExitUnknown, true
	case err != nil:
		return "", false
	}

	return end.how(), true
}

// judge decides what becomes of attempt, whose agent ended: nothing yet, while a settle holds;
// nothing, with its unit stopped; exited, by its own choice, its stop, a start that named no
// conversation, or a crash past the limit; or a restart, recorded before anything waits on it.
// Whatever it cannot tell is judged again at the next step, and charges nothing.
func (s *agentSupervisor) judge(ctx context.Context, attempt string) {
	// ITS END READ NOW, once its session was seen down: its command writes its record before it
	// exits, so a read before that could have missed an end its owner chose.
	how, read := s.endOf(attempt)
	if !read {
		return
	}

	// THE SETTLE'S END ONLY WHERE IT ENDED AN AGENT (#1463): one that found the agent already
	// ended (idle) made no stop of it.
	if held, endedAgent, err := settleOf(s.marker, time.Now()); err != nil || held {
		if err == nil && endedAgent {
			s.settled = attempt
		}

		return
	}

	// ITS UNIT AS SYSTEMD HAS IT: a unit stopped by a person is never started again, and one
	// systemd is moving is asked again.
	state, err := s.unitState(ctx)
	if err != nil || transitional[state] {
		return
	}

	if how != guestagentstate.ExitCrashed && how != guestagentstate.ExitUnknown {
		// A STOP A SETTLE MADE is the session's alone once the settle lets go: a refused removal's
		// start that took the marker starts it again a moment later. Seen while the settle held,
		// or named by the settle, so a supervisor that looked late, or a successor, knows it too.
		if how == guestagentstate.ExitStopped && state == unitActive &&
			(s.settled == attempt || s.stoppedBySettle(attempt)) {
			s.leave(attempt, "the agent's session was stopped by a settle for its VM's stop")

			return
		}

		s.exited(attempt, how, "it ended by its own choice or its stop")

		return
	}

	if state != unitActive {
		s.leave(attempt, "the agent's unit is "+state+", so it is not started again here")

		return
	}

	// ITS REQUEST READ ONCE for all it decides here: whose conversation, and whether a scheduled run's.
	req, err := readRequestFile(s.request, s.c.rootOnly)

	switch conversation := req.Conversation; {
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

	// A SCHEDULED RUN'S FINISH IS LATCHED BEFORE ITS AGENT IS STARTED AGAIN (#1464), so a finish,
	// a crash and a restart between two of its controller's reads is never lost; one that cannot
	// be latched starts nothing, and is judged again.
	if req.Prompt != "" && finishedBefore(s.c.state, attempt) {
		if err := latchFinish(s.finished, attempt, s.c.rootOnly, time.Now()); err != nil {
			// SAID ONCE AN ATTEMPT, judged again every step.
			if s.latchSaid != attempt {
				s.latchSaid = attempt
				s.say(fmt.Sprintf("the scheduled run's finish could not be latched before its agent is started "+
					"again: %v", err))
			}

			return
		}
	}

	// RECORDED BEFORE ANYTHING WAITS ON IT, or not decided at all: the state service answers
	// restarting, with no record of the ended agent's but its finished, from the moment a restart
	// is pending.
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

// transitional are the states systemd moves a unit through: asked again, never judged.
var transitional = map[string]bool{"activating": true, "deactivating": true, "reloading": true, "refreshing": true}

// settleOf and holdStart are guestcheckout.SettleOf and guestcheckout.HoldStart, this package's
// only calls that take the settle's marker's lock (checkout serve's guestcheckout.SystemdAgent
// takes it within guestcheckout): every read and hold of the marker here goes through them,
// which its tests take with no child process started meanwhile (forksafe_test.go).
var (
	settleOf  = guestcheckout.SettleOf
	holdStart = guestcheckout.HoldStart
)

// carry carries the pending restart on at a step that read attempt: taken up as the start that
// runs once another attempt runs (its own or someone else's), held while a settle holds, let go
// of once a stop decides or its agent's end turns out to be its own choice, and asked of the
// unit's reload, once, when it is due. Whatever it cannot tell is asked again at the next step, and charges
// nothing.
func (s *agentSupervisor) carry(ctx context.Context, attempt string) {
	p := s.pending

	switch {
	case attempt != p.attempt:
		// ANOTHER ATTEMPT RUNS, under the count so far, or from none where its owner's start began it
		// (#1462). One the reload began is up as far as its start said, so an end with nothing
		// recorded (a start whose session never ran) is still judged.
		kept, owners := s.restarts, !s.scheduled() && ownersAttempt(s.lineage, attempt, s.c.rootOnly)
		if owners {
			s.restarts = 0
		}

		if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
			s.restarts = kept

			return
		}

		if owners {
			s.fresh = attempt
		}

		// UP AS FAR AS THIS KNOWS, whoever's it is, so an end with nothing recorded (a start whose
		// session never ran, its successor having lost whether it asked) is still judged.
		s.pending = nil
		s.seen, s.up, s.upSince = attempt, true, time.Time{}

		return
	case p.asked && (s.heldBack(p) || s.settling() || s.settledDuring(p.askedAt, p.answered)):
		// HELD BACK BY A SETTLE that came after its check (#1463), as its start answered, or a
		// settle that holds now, or signalled the unit since it was asked, and may have ended its
		// start before it could answer: the same restart, asked again once the settle lets go, and
		// charged nothing more.
		p.asked = false
		s.say("the agent's restart was held back by a settle for its VM's stop; asked again once it lets go")

		return
	case p.asked:
		// ITS RELOAD BEGAN NO ATTEMPT (refused, or refused by systemd): one more end of the same
		// agent, judged again at the next step.
		s.pending = nil
		s.seen, s.up, s.upSince, s.judged = attempt, true, time.Time{}, ""

		return
	case time.Now().Before(p.due):
		return
	}

	// WAITED OUT WHILE A SETTLE HOLDS: what becomes of the agent is its settle's, a refused
	// removal's start or its VM's stop, until its marker is gone.
	if s.settling() {
		return
	}

	// ITS END READ AGAIN: one its command recorded as its own choice meanwhile is no crash.
	switch how, read := s.endOf(attempt); {
	case !read:
		return
	case how != guestagentstate.ExitCrashed && how != guestagentstate.ExitUnknown:
		s.exited(attempt, how, "it ended by its own choice or its stop")

		return
	}

	state, err := s.unitState(ctx)
	switch {
	case err != nil || transitional[state]:
		return
	case state != unitActive:
		s.leave(attempt, "the agent's unit is "+state+" as the agent was to start again")

		return
	}

	// AN EARLIER ANSWER NEVER STANDS FOR THIS REQUEST, whatever it says: removed first.
	request, err := newRequest()
	if err == nil {
		if err = os.Remove(heldPath(s.restartFile)); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}

	if err == nil {
		err = writeRootRecord(s.restartFile, agentRestart{Attempt: attempt, Request: request})
	}

	if err != nil {
		s.say(fmt.Sprintf("the agent's restart could not be asked: %v", err))

		return
	}

	// ASKED ONCE: what it became is read at the next step, from the attempt then recorded.
	p.asked, p.request, p.askedAt = true, request, time.Now()

	if err := s.reload(ctx); err != nil {
		s.say(fmt.Sprintf("the agent's unit's reload answered: %v", err))
	}

	p.answered = time.Now()
}

// leave lets attempt go to whatever else decides it, saying why: recorded running, its count
// kept, so the state service answers the session alone and a successor counts on; and judged,
// only once that is recorded.
func (s *agentSupervisor) leave(attempt, why string) {
	if err := s.record(attempt, phaseRunning, "", time.Time{}); err != nil {
		return
	}

	s.pending, s.judged = nil, attempt
	s.say(why)
}

// backOff is the wait before the nth restart in a row: 2, 4, 8, 16 and 32 seconds.
func backOff(n int) time.Duration { return restartBackOff << (n - 1) }

// settling says a settle's marker holds, or could not be read: while it does, nothing is decided
// of an agent that ended and nothing is written to the marker. The settle ended the agent or found
// it ended, and its VM is being stopped; a refused removal's start takes the marker (an idle one
// among them, which starts nothing) and that start is the settle's to give, and a marker past its
// deadline is no settle's. An end is judged once it is gone.
func (s *agentSupervisor) settling() bool {
	held, _, err := settleOf(s.marker, time.Now())

	return err != nil || held
}

// stoppedBySettle says attempt's stop came of a settle that signalled the agent's unit, as its note
// records: a supervisor that looked late, or one started again since, knows it too.
func (s *agentSupervisor) stoppedBySettle(attempt string) bool {
	end, err := readAgentExit(s.c.state, attempt)

	return err == nil && bySettle(s.settleNote, end.At, s.c.rootOnly)
}

// settledDuring says a settle signalled the agent's unit while a reload ran, from asked to
// answered: one that may have ended its start before it could answer.
func (s *agentSupervisor) settledDuring(asked, answered time.Time) bool {
	at, ok := settledAt(s.settleNote, s.c.rootOnly)

	return ok && !at.Before(asked) && !at.After(answered)
}

// heldBack says the start the supervisor's restart p asked answered that a settle held it back.
// An answer that cannot be read may say so, and is taken as held: could-not-tell charges nothing.
func (s *agentSupervisor) heldBack(p *pendingRestart) bool {
	r, err := readRestart(heldPath(s.restartFile), s.c.rootOnly)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}

	return r.Request == p.request && r.Attempt == p.attempt && r.Held && !r.Settle && !r.Owner
}

// scheduled says the agent's start is a scheduled run's (#1464), its request carrying a prompt: a
// request that cannot be read may be one, so its count is never cleared on a guess.
func (s *agentSupervisor) scheduled() bool {
	req, err := readRequestFile(s.request, s.c.rootOnly)

	return err != nil || req.Prompt != ""
}

// exited records attempt as exited, how, and says why: decided only once it is recorded.
func (s *agentSupervisor) exited(attempt, how, why string) {
	if err := s.record(attempt, phaseExited, how, time.Time{}); err != nil {
		return
	}

	s.pending, s.judged = nil, attempt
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
// own cgroup, and refused by systemd when the unit is not active. NEVER OVER ANOTHER JOB: the
// default job mode replaces a conflicting job systemd has queued, a person's stop among them,
// and --job-mode=fail refuses the reload instead.
func (u systemdUnit) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, restartBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	out, err := exec.CommandContext(ctx, u.systemctl, "reload", "--job-mode=fail", "--", u.unit).CombinedOutput()
	if err != nil {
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
	fs.StringVar(&s.settleNote, "settle-ended", defaultAgentSettleEnded, "where a settle names the attempt it ended")
	fs.StringVar(&s.lineage, "lineage", defaultAgentLineage, "where an owner's start names the attempt it began")
	fs.StringVar(&s.finished, "finished", defaultAgentFinished,
		"where a scheduled run's finish is latched before its agent is started again, root's")
	fs.StringVar(&unit.unit, "unit", defaultAgentUnit, "the agent's unit")
	fs.StringVar(&unit.systemctl, "systemctl", "/usr/bin/systemctl", "systemctl, by an absolute path")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	for _, path := range []string{s.c.state, s.c.cgroup, s.c.attempt, s.c.supervision, s.request, s.restartFile,
		s.marker, s.settleNote, s.lineage, s.finished, unit.systemctl} {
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
