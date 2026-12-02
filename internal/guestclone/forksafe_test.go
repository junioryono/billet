package guestclone

import (
	"os"
	"syscall"
)

// forkSafeWriteFile writes a file a test may give an executable mode.
//
// UNDER syscall.ForkLock, which every os/exec start holds while it creates its child:
// a fork by another parallel test while this file is open for writing inherits the
// descriptor, and exec of the file then fails with ETXTBSY until that child execs (Go
// issue 22315).
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}
