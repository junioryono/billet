package thinpool

import (
	"fmt"
	"os"
	"syscall"
)

// deviceNumber is a block device's major:minor as a device-mapper table names it;
// a variable so a test stands devices in.
var deviceNumber = func(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}

	// A BLOCK DEVICE, never a character one, whose numbers overlap a block device's
	// (/dev/vcs and /dev/loop0 are both 7:0).
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return "", fmt.Errorf("%s is not a block device", path)
	}

	return numberOf(st.Rdev), nil
}

// numberOf is a dev_t as major:minor, by the kernel's encoding (major in bits 8 to 19
// and 32 to 43, minor in bits 0 to 7 and 12 to 31), as glibc's major() and minor()
// read it.
func numberOf(rdev uint64) string {
	major := (rdev>>8)&0xfff | (rdev>>32)&^uint64(0xfff)
	minor := rdev&0xff | (rdev>>12)&^uint64(0xff)

	return fmt.Sprintf("%d:%d", major, minor)
}
