//go:build !linux

package guestunique

import (
	"fmt"
	"log/slog"
	"runtime"
)

// New refuses: a fork is made unique inside a Linux guest, and this is not Linux.
func New(*slog.Logger) (*Barrier, error) {
	return nil, fmt.Errorf("guestunique: a fork is made unique inside a Linux guest, and this is %s", runtime.GOOS)
}
