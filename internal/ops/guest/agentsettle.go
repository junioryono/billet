package guest

import (
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"

	"github.com/junioryono/billet/internal/guestcheckout"
)

// THE SETTLE'S SIDE OF THE AGENT (#1316, #1463). A settle before the VM's stop ends the agent's
// unit's processes, and a refused removal asks for it to be started again. Both read the agent
// by its attempt, as the supervisor does: a settle found no agent where the attempt that runs
// recorded its agent's end, and the start again is the unit's reload of that attempt, which
// systemd refuses for a unit somebody stopped.

// agentSettle is what a settle reads and does of the agent: the attempt that runs and where its
// end is recorded, the restart the unit's reload acts on, and systemd's word on the unit.
type agentSettle struct {
	// attempt is the attempt's record, root's; state the account's directory its end is recorded
	// in; ticket the restart the unit's reload acts on, root's.
	attempt, state, ticket string
	rootOnly               func(iofs.FileInfo) bool
	// unitState, reload and restart are systemd's: the unit's state, its reload, and its restart.
	unitState func(ctx context.Context) (string, error)
	reload    func(ctx context.Context) error
	restart   func(ctx context.Context) error
}

// newAgentSettle is the guest's agentSettle, of unit by systemctl.
func newAgentSettle(systemctl, unit string) agentSettle {
	u := systemdUnit{systemctl: systemctl, unit: unit}

	return agentSettle{attempt: defaultAgentAttempt, state: defaultAgentState, ticket: defaultAgentRestart,
		rootOnly: rootOnly, unitState: u.state, reload: u.reload, restart: u.restart}
}

// attemptEnded says whether the attempt that runs now recorded its agent's end: false where no
// attempt is recorded, or none was recorded for it; an error where either cannot be read.
func (s agentSettle) attemptEnded() (bool, error) {
	attempt, err := readAttempt(s.attempt, s.rootOnly)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}

	_, err = readAgentExit(s.state, attempt)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// startAgain starts the agent a settle ended again, by its unit's state (#1463):
//
//   - active: the unit's reload, on a restart of the attempt recorded now, which systemd refuses
//     if the unit is stopped meanwhile and the start acts on only while that attempt runs;
//   - inactive: nothing, guestcheckout.ErrNotEnded, where the attempt recorded now recorded its
//     agent's end, so a stop stands; could-not-tell where there is no such attempt or end;
//   - failed, a start the settle held back at the guest's boot: the unit's restart, from its
//     request;
//   - anything else, or a state that could not be told: could-not-tell.
func (s agentSettle) startAgain(ctx context.Context) error {
	state, err := s.unitState(ctx)
	if err != nil {
		return err
	}

	switch state {
	case unitActive:
		attempt, err := readAttempt(s.attempt, s.rootOnly)
		if err != nil {
			return fmt.Errorf("read the attempt the agent's unit runs: %w", err)
		}

		if err := writeRootRecord(s.ticket, agentRestart{Attempt: attempt, Settle: true}); err != nil {
			return fmt.Errorf("ask the agent's restart: %w", err)
		}

		if err := s.reload(ctx); err != nil {
			// A STOP THAT CAME MEANWHILE, which systemd refused the reload for, stands as any other.
			if after, stateErr := s.unitState(ctx); stateErr == nil && after == unitInactive {
				return errors.Join(err, s.stopped())
			}

			return err
		}

		return nil
	case unitInactive:
		return s.stopped()
	case unitFailed:
		return s.restart(ctx)
	default:
		return fmt.Errorf("the agent's unit is %s, so it is not started again", state)
	}
}

// stopped is an inactive unit's answer: guestcheckout.ErrNotEnded only on proof its stop was of
// an agent that ended, the attempt recorded now having recorded its end; could-not-tell
// otherwise, never an agent that is not there.
func (s agentSettle) stopped() error {
	ended, err := s.attemptEnded()

	switch {
	case err != nil:
		return fmt.Errorf("the agent's unit is stopped, and whether its agent's end was recorded could not be read: %w",
			err)
	case !ended:
		return errors.New("the agent's unit is stopped with no end of its agent recorded, so whether it was " +
			"stopped could not be told")
	}

	return fmt.Errorf("the agent's unit is stopped, its agent's end recorded, so it is not started again: %w",
		guestcheckout.ErrNotEnded)
}

// The states of the agent's unit a settle's start acts on, beside unitActive.
const (
	unitInactive = "inactive"
	unitFailed   = "failed"
)

// restart restarts the unit, within restartBound, from its request: NEVER OVER ANOTHER JOB, as
// reload.
func (u systemdUnit) restart(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, restartBound)
	defer cancel()

	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	out, err := exec.CommandContext(ctx, u.systemctl, "restart", "--job-mode=fail", "--", u.unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("restart %s: %w (%d bytes said)", u.unit, err, len(out))
	}

	return nil
}
