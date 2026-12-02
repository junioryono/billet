package guestcheckout

import (
	"os"
	"syscall"
)

// forkSafeWriteFile writes an executable a test is about to run.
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
