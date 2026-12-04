package guestclone

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// A CHECKOUT REACHED THROUGH A MOUNT IS NEVER EMPTIED (#518): the walk from the root crosses
// no mount at any component, so one mounted on the way (the repository's code mounting over
// /work) is refused as the kernel refuses the crossing, not emptied. /proc is the mount every
// Linux host has on its root; past it, /proc/self is a link, so a walk that crossed the mount
// would still stop before anything.
func TestACheckoutReachedThroughAMountIsNeverEmptied(t *testing.T) {
	t.Parallel()

	var root, proc unix.Stat_t
	if err := unix.Stat("/", &root); err != nil {
		t.Fatal(err)
	}

	if err := unix.Stat("/proc", &proc); err != nil {
		t.Fatal(err)
	}

	if root.Dev == proc.Dev {
		t.Skip("/proc is not a mount of its own on this host")
	}

	if err := EmptyCheckout("/proc/self/fdinfo"); !errors.Is(err, unix.EXDEV) {
		t.Errorf("EmptyCheckout through /proc: %v, want refused as crossing a mount (EXDEV)", err)
	}
}
