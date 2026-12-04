package guest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// THE SETTLE'S SIDE OF THE AGENT (#1316, #1463). A settle before the VM's stop ends the agent's
// unit's processes, and a refused removal asks for it to be started again. Both read the agent
// by its attempt, as the supervisor does: a settle found no agent where the attempt that runs
// recorded its agent's end and no start of it is under way, and the start again is the unit's
// reload of that attempt, which systemd refuses for a unit somebody stopped.

// defaultAgentSettleEnded is where a settle that ends a running agent names its attempt, root's,
// so the supervisor takes that attempt's stop as the settle's however late it looks.
const defaultAgentSettleEnded = "/run/billet/agent-settle-ended"

// agentSettle is what a settle reads and does of the agent: the attempt that runs and where its
// end is recorded, the restart the unit's reload acts on, the note of the attempt a settle ended,
// and systemd's word on the unit.
type agentSettle struct {
	// attempt is the attempt's record, root's, beside its start's lock; state the account's
	// directory its end is recorded in; ticket the restart the unit's reload acts on, and note the
	// attempt a settle ended, each root's.
	attempt, state, ticket, note string
	rootOnly                     func(iofs.FileInfo) bool
	// unitState and reload are systemd's: the unit's state, and its reload.
	unitState func(ctx context.Context) (string, error)
	reload    func(ctx context.Context) error
}

// newAgentSettle is the guest's agentSettle, of unit by systemctl.
func newAgentSettle(systemctl, unit string) agentSettle {
	u := systemdUnit{systemctl: systemctl, unit: unit}

	return agentSettle{attempt: defaultAgentAttempt, state: defaultAgentState, ticket: defaultAgentRestart,
		note: defaultAgentSettleEnded, rootOnly: rootOnly, unitState: u.state, reload: u.reload}
}

// attemptEnded says whether the attempt that runs now recorded its agent's end, for a settle
// deciding whether it found an agent: false while a start of the agent is under way (its unit
// anything but settled in systemd's word, a start or a reload running before it takes its lock
// among them, or its lock held by one), where no attempt is recorded, or none was recorded for
// it; an error where any of them cannot be read. Bounded by unitAskBound, since a settle holds
// the marker's lock as it asks.
func (s agentSettle) attemptEnded(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, unitAskBound)
	defer cancel()

	switch state, err := s.unitState(ctx); {
	case err != nil:
		return false, err
	case state != unitActive && state != unitInactive && state != "failed":
		return false, nil
	}

	if starting, err := agentStarting(s.attempt); err != nil || starting {
		return false, err
	}

	_, end, err := s.recordedEnd()
	if err != nil || end == nil {
		return false, err
	}

	return true, nil
}

// recordedEnd is the attempt recorded now and how its agent ended, as its command recorded it:
// "" where no attempt is recorded, and a nil end where none was recorded for it.
func (s agentSettle) recordedEnd() (string, *agentExit, error) {
	attempt, err := readAttempt(s.attempt, s.rootOnly)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil, nil
	case err != nil:
		return "", nil, err
	}

	end, err := readAgentExit(s.state, attempt)

	switch {
	case err == nil:
		return attempt, &end, nil
	case errors.Is(err, os.ErrNotExist):
		return attempt, nil, nil
	default:
		return attempt, nil, err
	}
}

// agentStarting says whether a start of the agent holds its lock, beside the attempt's record at
// attempt: asked without waiting, and let go of at once.
func agentStarting(attempt string) (bool, error) {
	f, err := os.OpenFile(attempt+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return false, fmt.Errorf("open the agent's start lock: %w", err)
	}
	defer f.Close()

	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); {
	case err == nil:
		return false, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true, nil
	default:
		return false, fmt.Errorf("ask the agent's start lock: %w", err)
	}
}

// ending records when a settle ends a running agent, before it signals the agent's unit: what it
// ended may be an attempt a start records as it is signalled, so the time is what is named.
func (s agentSettle) ending() error {
	return writeRootRecord(s.note, agentSettleEnded{At: time.Now().UTC()})
}

// agentSettleEnded is when a settle signalled the agent's unit.
type agentSettleEnded struct {
	At time.Time `json:"at"`
}

// settledAt is when a settle last signalled the agent's unit, and false where none is recorded or
// its record cannot be read.
func settledAt(note string, roots func(iofs.FileInfo) bool) (time.Time, bool) {
	var r agentSettleEnded

	if err := readRootRecord(note, roots, map[string]bool{"at": true}, &r); err != nil || r.At.IsZero() {
		return time.Time{}, false
	}

	return r.At, true
}

// bySettle says something at at came of a settle that signalled the agent's unit, as its note
// records: at or after its signal, and within the settle's hold.
func bySettle(note string, at time.Time, roots func(iofs.FileInfo) bool) bool {
	signalled, ok := settledAt(note, roots)

	return ok && !at.Before(signalled) && at.Sub(signalled) < guestcheckout.SettledFor
}

// startAgain starts the agent a settle ended again, by its unit's state (#1463):
//
//   - active: the unit's reload, on a restart of the attempt recorded now (none, where a start a
//     settle held back recorded none), which systemd refuses if the unit is stopped meanwhile and
//     the start acts on only while that attempt runs; nothing, guestcheckout.ErrNotEnded, where
//     its owner exited it; and guestcheckout.ErrHandedOver where the start answered for an agent
//     that crashed as it started, which its supervisor starts again;
//   - inactive: guestcheckout.ErrNotEnded where the attempt recorded now recorded its agent's end,
//     so a stop stands; could-not-tell where there is no such attempt or end;
//   - anything else, or a state that could not be told: could-not-tell, never a start.
func (s agentSettle) startAgain(ctx context.Context) error {
	// A UNIT SYSTEMD IS MOVING (a start a settle held back, still returning) is waited out, bounded,
	// never answered for in passing.
	state, err := s.settledState(ctx)
	if err != nil {
		return err
	}

	switch state {
	case unitActive:
	case unitInactive:
		return s.stopped()
	default:
		return fmt.Errorf("the agent's unit is %s, so it is not started again", state)
	}

	attempt, end, err := s.recordedEnd()
	if err != nil {
		return fmt.Errorf("read the attempt the agent's unit runs: %w", err)
	}

	if chose(end) {
		return fmt.Errorf("the agent's owner exited it: %w", guestcheckout.ErrNotEnded)
	}

	request, err := newRequest()
	if err != nil {
		return err
	}

	if err := writeRootRecord(s.ticket, agentRestart{Attempt: attempt, Request: request, Settle: true}); err != nil {
		return fmt.Errorf("ask the agent's restart: %w", err)
	}

	if err := s.reload(ctx); err != nil {
		// A STOP THAT CAME MEANWHILE, which systemd refused the reload for, and an exit its owner
		// chose as the start watched it, each stand as any other.
		if after, stateErr := s.unitState(ctx); stateErr == nil && after == unitInactive {
			return errors.Join(err, s.stopped())
		}

		if _, end, endErr := s.recordedEnd(); endErr == nil && chose(end) {
			return fmt.Errorf("the agent's owner exited it as it started: %w", errors.Join(err,
				guestcheckout.ErrNotEnded))
		}

		return err
	}

	// STARTED ONLY ON A NEW ATTEMPT THAT RUNS: one that ended as it started is not started, its
	// start having handed a crash to the supervisor, or its owner exiting it; anything unread is
	// could-not-tell, and stays owed.
	now, end, err := s.recordedEnd()

	switch {
	case err != nil:
		return fmt.Errorf("read the attempt the agent's restart began: %w", err)
	case now == "" || now == attempt:
		return errors.New("the agent's restart answered with no new attempt recorded, so whether it started " +
			"could not be told")
	case chose(end):
		return fmt.Errorf("the agent's owner exited it as it started again: %w", guestcheckout.ErrNotEnded)
	case end != nil:
		return fmt.Errorf("the agent ended as it started again, and its supervisor starts it: %w",
			guestcheckout.ErrHandedOver)
	}

	return nil
}

// settledState is the unit's state once systemd has stopped moving it, asked every
// agentWatchEvery for at most unitSettleBound and within ctx: a state it is still moving through
// past that is answered as it is.
func (s agentSettle) settledState(ctx context.Context) (string, error) {
	// ITS BOUND HOLDS EVERY QUESTION ASKED IN IT, never one begun just before it ends.
	ctx, cancel := context.WithTimeout(ctx, unitSettleBound)
	defer cancel()

	tick := time.NewTicker(agentWatchEvery)
	defer tick.Stop()

	for {
		state, err := s.unitState(ctx)
		if err != nil || !transitional[state] {
			return state, err
		}

		select {
		case <-ctx.Done():
			return state, fmt.Errorf("wait for the agent's unit to settle: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

const (
	// unitAskBound bounds a settle's question of systemd while it holds the marker's lock, within
	// the lock's own bound for whoever waits on it.
	unitAskBound = time.Second
	// unitSettleBound bounds a start again's wait for systemd to stop moving the unit.
	unitSettleBound = 30 * time.Second
)

// chose says an end its agent's command recorded was its owner's choice.
func chose(end *agentExit) bool {
	return end != nil && end.how() == guestagentstate.ExitDeliberate
}

// stopped is an inactive unit's answer: guestcheckout.ErrNotEnded only on proof its stop was of
// an agent that ended, the attempt recorded now having recorded its end; could-not-tell
// otherwise, never an agent that is not there.
func (s agentSettle) stopped() error {
	_, end, err := s.recordedEnd()

	switch {
	case err != nil:
		return fmt.Errorf("the agent's unit is stopped, and whether its agent's end was recorded could not be read: %w",
			err)
	case end == nil:
		return errors.New("the agent's unit is stopped with no end of its agent recorded, so whether it was " +
			"stopped could not be told")
	}

	return fmt.Errorf("the agent's unit is stopped, its agent's end recorded, so it is not started again: %w",
		guestcheckout.ErrNotEnded)
}

// newRequest is a restart's own identity, which the start that acts on it answers by.
func newRequest() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("draw the agent's restart: %w", err)
	}

	return fmt.Sprintf("%x", raw), nil
}

// The state of the agent's unit a settle's start acts on, beside unitActive.
const unitInactive = "inactive"
