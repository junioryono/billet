//go:build linux

package guest

import (
	"time"

	"golang.org/x/sys/unix"
)

// setClock sets the guest's realtime clock to t.
func setClock(t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())

	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}
