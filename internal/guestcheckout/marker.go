package guestcheckout

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// settledOwed follows the deadline in a marker whose agent is owed its start again: a start
// the marker held back, or a start again that failed (#1316).
const settledOwed = "owed"

// lockMarker holds the settle's marker at path against every other reader and writer of it
// (#1316): a settle's End, a start again and the agent's own start are separate root
// processes, each writing the marker on what it read of it. Held across that read and write
// alone, never across a kill, a sync or a start, so a start's own check never waits on one.
// The unlock is closing the lock file, which releases its lock.
func lockMarker(path string) (func(), error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: open the settle's marker lock: %w", err)
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("guestcheckout: lock the settle's marker: %w", err)
	}

	return func() { _ = f.Close() }, nil
}

// MarkStartOwed rewrites the settle's marker at path, keeping its deadline (until is used
// when it holds none), as one whose agent is owed its start again (#1316): a start again
// that failed, so a later settle that finds no agent keeps it, and a refused removal starts
// the agent.
func MarkStartOwed(path string, until time.Time) error {
	unlock, err := lockMarker(path)
	if err != nil {
		return err
	}
	defer unlock()

	return markOwedLocked(path, until)
}

// HoldStart is the agent's own start's reading of the settle's marker at path at now, under
// its lock (#1316): held until the deadline it answers, the start it holds back marked owed
// so a refused removal starts the agent; past its deadline, removed, since this start gives
// whatever it owed and an agent its owner later stops is not restarted for it; absent,
// nothing. A marker that cannot be looked up is an error.
func HoldStart(path string, now time.Time) (time.Time, bool, error) {
	unlock, err := lockMarker(path)
	if err != nil {
		return time.Time{}, false, err
	}
	defer unlock()

	until, held, err := SettledUntil(path, now)
	if err != nil {
		return time.Time{}, false, err
	}

	switch {
	case held:
		return until, true, markOwedLocked(path, until)
	case !until.IsZero():
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return until, false, fmt.Errorf("guestcheckout: clear the settle's lapsed marker: %w", err)
		}
	}

	return until, false, nil
}

// markOwedLocked is MarkStartOwed with the marker's lock held.
func markOwedLocked(path string, until time.Time) error {
	deadline := strconv.FormatInt(until.Unix(), 10)

	if raw, err := os.ReadFile(path); err == nil { //nolint:gosec // G304: the marker's fixed path, root's
		if fields := strings.Fields(string(raw)); len(fields) > 0 {
			if _, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
				deadline = fields[0]
			}
		}
	}

	//nolint:gosec // G306: root's, read by root's start
	if err := os.WriteFile(path, []byte(deadline+" "+settledOwed+"\n"), 0o644); err != nil {
		return fmt.Errorf("guestcheckout: mark the coding agent's start owed: %w", err)
	}

	return nil
}
