package a

import "syscall"

// AN ALIAS IN A FILE THAT WRITES NOTHING is reported all the same: the rule is
// file-wide, not only where a write is.
var packageUnlock = syscall.ForkLock.Unlock // want `syscall.ForkLock used other than as a top-level`
