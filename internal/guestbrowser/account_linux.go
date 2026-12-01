//go:build linux

package guestbrowser

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// EVERY PROCESS OF THE BROWSER ACCOUNT IS THE LAUNCH'S. Chrome starts helpers its
// process group does not hold (its crash handler is started in a session of its own),
// and a helper that outlived its launch would run on beside the next one's profile as
// the same account. The account is the engine's alone (the image gate holds its uid to
// no other account's), so a launch is over only once no process of the account remains,
// and one is not started while any does.

// The bounds of ending the account's processes.
const (
	accountBound = 5 * time.Second
	accountPoll  = 50 * time.Millisecond
)

// errAccountNotEnded is an account with a process that would not end.
var errAccountNotEnded = errors.New("guestbrowser: a process of the browser account did not end")

// endAccount ends every process whose real uid is uid, and answers once none remains,
// or that one did within accountBound. A zombie is gone: it holds nothing and runs
// nothing. Each is signalled through a descriptor of its own, opened before its owner
// is read, so a pid reused meanwhile is never signalled. It refuses root's account and
// the engine's own, which are never a browser's.
func endAccount(uid uint32) error {
	if uid == 0 || uid == uint32(os.Getuid()) {
		return errors.New("guestbrowser: the browser account is root's or the engine's own")
	}

	deadline := time.Now().Add(accountBound)

	for {
		left, err := signalAccount(uid)
		if err != nil {
			return err
		}

		if left == 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return errAccountNotEnded
		}

		time.Sleep(accountPoll)
	}
}

// signalAccount kills every live process of uid it finds, and answers how many it found.
func signalAccount(uid uint32) (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}

	found := 0

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}

		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}

		if err != nil {
			return 0, fmt.Errorf("guestbrowser: open a process to end it: %w", err)
		}

		owner, live, err := processOwner(pid)

		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			_ = unix.Close(fd)

			return 0, err
		case owner == uid && live:
			found++

			if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				_ = unix.Close(fd)

				return 0, fmt.Errorf("guestbrowser: end a process of the browser account: %w", err)
			}
		}

		_ = unix.Close(fd)
	}

	return found, nil
}

// processOwner reads pid's real uid and whether it still runs, from its status.
func processOwner(pid int) (uint32, bool, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, false, err
	}
	defer f.Close()

	var (
		uid     uint32
		live    = true
		haveUID bool
		sc      = bufio.NewScanner(f)
	)

	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}

		fields := strings.Fields(value)

		switch {
		case key == "State" && len(fields) > 0:
			live = fields[0] != "Z" && fields[0] != "X"
		case key == "Uid" && len(fields) > 0:
			n, err := strconv.ParseUint(fields[0], 10, 32)
			if err != nil {
				return 0, false, err
			}

			uid, haveUID = uint32(n), true
		}
	}

	if err := sc.Err(); err != nil {
		return 0, false, err
	}

	if !haveUID {
		return 0, false, errors.New("guestbrowser: a process's status names no uid")
	}

	return uid, live, nil
}
