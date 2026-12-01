//go:build !linux

package regularfile

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openForIdentity has no identity-only open to use: the file is opened read-only
// and NON-BLOCKING, which returns at once on a FIFO instead of waiting for a
// writer, and nothing is read through the descriptor until reopen has applied
// the regular-file rule. A device is opened by this call and then refused; that
// is the limit of what this platform offers, and the package comment says so.
// There is no pseudo-filesystem rule here either: the platform has no procfs
// and its inspector observes no services.
func openForIdentity(path string, opts Options) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	if opts.NoFollow {
		flags |= syscall.O_NOFOLLOW
	}
	return os.OpenFile(path, flags, 0)
}

// openIdentityAt is openForIdentity relative to a directory descriptor: a
// non-blocking read-only open of the entry ITSELF, O_SYMLINK making a link at
// the name the link's own inode (which Stat reports as a symlink and reopen
// refuses) rather than an ELOOP or a followed target.
func openIdentityAt(dirFD int, name string) (int, error) {
	return unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
}

// pseudoFilesystemName names no filesystem here: the denylist is Linux's.
func pseudoFilesystemName(int64) string { return "" }

// reopen duplicates the descriptor after the regular-file rule, so the readable
// descriptor is THE SAME OPEN FILE and no pathname is resolved a second time; a
// regular file reads normally through a non-blocking descriptor.
//
// CLOSE-ON-EXEC IN THE SAME CALL (#988). A dup and then a second call to set the
// flag leave a window in which a fork by another goroutine (a `tart run` the tart
// provider starts, which lives as long as its VM) inherits the descriptor and keeps
// the file open in a process billet does not own: a replaced file's space stays
// allocated, a lock or an evidence file stays open. F_DUPFD_CLOEXEC has no window.
func reopen(id *os.File) (*os.File, os.FileInfo, error) {
	info, err := requireRegular(id)
	if err != nil {
		return nil, nil, err
	}
	if reopenFailure != nil {
		if err := reopenFailure(); err != nil {
			return nil, nil, reopenError(id, err)
		}
	}
	fd, err := unix.FcntlInt(id.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, nil, reopenError(id, err)
	}
	return os.NewFile(uintptr(fd), id.Name()), info, nil
}
