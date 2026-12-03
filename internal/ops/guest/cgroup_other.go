//go:build !linux

package guest

import (
	"errors"
	"runtime"
)

// errNoCgroup2 is a cgroup asked of outside Linux, which has none.
var errNoCgroup2 = errors.New("cgroup2 is Linux's, and this is " + runtime.GOOS)

// isCgroup2 cannot say outside Linux.
func isCgroup2(string) (bool, error) { return false, errNoCgroup2 }

// readCgroupEvents cannot read outside Linux.
func readCgroupEvents(string, int) ([]byte, error) { return nil, errNoCgroup2 }
