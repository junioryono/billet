//go:build !linux

package guest

import (
	"errors"
	"runtime"
)

// isCgroup2 cannot say outside Linux, which has no cgroup2.
func isCgroup2(string) (bool, error) {
	return false, errors.New("cgroup2 is Linux's, and this is " + runtime.GOOS)
}
