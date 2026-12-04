package guestcheckout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
//
// Waited for at most markerLockBound: a holder only reads and writes a file in /run, so
// one held longer is could-not-tell, and its caller refuses rather than wait on it.
func lockMarker(path string) (func(), error) {
	// ITS DIRECTORY MADE FIRST: an agent started by hand, outside its unit, may come before
	// anything wrote under /run/billet.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("guestcheckout: make the settle's marker directory: %w", err)
	}

	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: open the settle's marker lock: %w", err)
	}

	deadline := time.Now().Add(markerLockBound)

	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = f.Close()

			return nil, fmt.Errorf("guestcheckout: lock the settle's marker: %w", err)
		}

		time.Sleep(markerLockPoll)
	}
}

const (
	// markerLockBound is the longest a reader or writer of the settle's marker waits for its
	// lock, and markerLockPoll how often it tries.
	markerLockBound = 2 * time.Second
	markerLockPoll  = 5 * time.Millisecond
)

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
// when owe says so, so a refused removal starts the agent; past its deadline, removed, since
// this start gives whatever it owed and an agent its owner later stops is not restarted for
// it; absent, nothing. A marker that cannot be read is an error.
//
// Only a start queued at the guest's boot owes: the supervisor's restart (#1391, #1463) is
// held back without a word to the marker, since its restart is its own to ask again once the
// settle lets go, and an idle settle's marker made owed would have a refused removal start an
// agent the settle never ended.
func HoldStart(path string, now func() time.Time, owe bool) (time.Time, bool, error) {
	unlock, err := lockMarker(path)
	if err != nil {
		return time.Time{}, false, err
	}
	defer unlock()

	// JUDGED AT A TIME READ UNDER THE LOCK, never one read before a wait for it.
	until, held, err := SettledUntil(path, now())
	if err != nil {
		return time.Time{}, false, err
	}

	switch {
	case held && owe:
		return until, true, markOwedLocked(path, until)
	case held:
		return until, true, nil
	case !until.IsZero():
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return until, false, fmt.Errorf("guestcheckout: clear the settle's lapsed marker: %w", err)
		}
	}

	return until, false, nil
}

// SettleOf is the settle's marker at path as the agent's supervisor reads it at now, under its
// lock (#1463): whether it holds, and whether its settle ended an agent (a marker that says
// anything but idle), so an end seen while it holds is that settle's only when it did. A marker
// that cannot be read is an error.
func SettleOf(path string, now time.Time) (held, endedAgent bool, err error) {
	unlock, err := lockMarker(path)
	if err != nil {
		return false, false, err
	}
	defer unlock()

	_, held, err = SettledUntil(path, now)
	if err != nil || !held {
		return held, false, err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false, fmt.Errorf("guestcheckout: read the settle's marker: %w", err)
	}

	return true, endedBefore(raw), nil
}

// endedBefore is whether a marker's bytes say its settle ended the agent: there, and not
// idle.
func endedBefore(raw []byte) bool {
	fields := strings.Fields(string(raw))

	return len(fields) > 0 && (len(fields) < 2 || fields[1] != settledIdle)
}

// settledIdle follows the deadline in a marker whose settle found no agent running: the
// settle's own word, which only it writes and reads.
const settledIdle = "idle"

// markOwedLocked is MarkStartOwed with the marker's lock held.
func markOwedLocked(path string, until time.Time) error {
	deadline := strconv.FormatInt(until.Unix(), 10)

	if raw, err := os.ReadFile(path); err == nil {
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
