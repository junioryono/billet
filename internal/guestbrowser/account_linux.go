//go:build linux

package guestbrowser

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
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
	empty := 0

	for {
		left, err := signalAccount(uid)
		if err != nil {
			return err
		}

		// TWICE EMPTY, so a process its parent started while the first scan was being read,
		// and that the scan passed over, is seen by the second.
		if left == 0 {
			empty++
		} else {
			empty = 0
		}

		if empty == 2 {
			return nil
		}

		if time.Now().After(deadline) {
			return errAccountNotEnded
		}

		time.Sleep(accountPoll)
	}
}

// signalAccount kills every process of uid it finds, and answers how many it found that
// had not yet exited. A process is judged through its own descriptor, which reads ready
// only once its whole thread group has exited (a zombie, which holds and runs nothing,
// among them), so a leader that exited before its threads still counts. A process that
// went between the listing and its reading is no process: a race with its reaping is
// never this walk's failure.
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
		if gone(err) {
			continue
		}

		if err != nil {
			return 0, fmt.Errorf("guestbrowser: open a process to end it: %w", err)
		}

		running, err := endIfOwned(fd, pid, uid)
		_ = unix.Close(fd)

		if err != nil {
			return 0, err
		}

		if running {
			found++
		}
	}

	return found, nil
}

// endIfOwned kills the process fd holds if its real uid is uid, and answers whether it
// had not yet exited.
func endIfOwned(fd, pid int, uid uint32) (bool, error) {
	owner, err := processOwner(pid)
	if gone(err) {
		return false, nil
	}

	if err != nil || owner != uid {
		return false, err
	}

	exited, err := pidfdExited(fd)
	if err != nil || exited {
		return false, err
	}

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !gone(err) {
		return false, fmt.Errorf("guestbrowser: end a process of the browser account: %w", err)
	}

	return true, nil
}

// pidfdExited says the process fd holds has exited, whole: a pidfd reads ready then.
func pidfdExited(fd int) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}

	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("guestbrowser: ask whether a process has exited: %w", err)
		}

		return n > 0 && fds[0].Revents&unix.POLLIN != 0, nil
	}
}

// gone says err is a process that went while it was being read: no such process, a pid
// whose task was reaped as its descriptor was opened, or its status read after it went.
func gone(err error) bool {
	return errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EINVAL) || errors.Is(err, os.ErrNotExist)
}

// processOwner reads pid's real uid from its status.
func processOwner(pid int) (uint32, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)

	for sc.Scan() {
		value, ok := strings.CutPrefix(sc.Text(), "Uid:")
		if !ok {
			continue
		}

		fields := strings.Fields(value)
		if len(fields) == 0 {
			break
		}

		n, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return 0, err
		}

		return uint32(n), nil
	}

	if err := sc.Err(); err != nil {
		return 0, err
	}

	return 0, errors.New("guestbrowser: a process's status names no uid")
}

// extendedAccess says f carries a POSIX access list, which may grant what its mode bits
// deny; a file system without them has none.
func extendedAccess(f *os.File) (bool, error) {
	_, err := unix.Fgetxattr(int(f.Fd()), "system.posix_acl_access", nil)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP):
		return false, nil
	default:
		return false, err
	}
}

// accessList is the POSIX access list of the name at path, nil for one without, a link's
// none: what may grant an account what its mode bits deny.
func accessList(path string, info fs.FileInfo) ([]byte, error) {
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, nil
	}

	buf := make([]byte, 4096)

	n, err := unix.Lgetxattr(path, "system.posix_acl_access", buf)

	switch {
	case err == nil:
		return buf[:n], nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP):
		return nil, nil
	default:
		return nil, err
	}
}
