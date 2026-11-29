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

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode()&os.ModeDevice == 0 {
		return "", fmt.Errorf("%s is not a device", path)
	}

	// The kernel's encoding of a dev_t (major in bits 8 to 19 and 32 to 43, minor in
	// bits 0 to 7 and 12 to 31), as glibc's major() and minor() read it.
	rdev := st.Rdev
	major := (rdev>>8)&0xfff | (rdev>>32)&^uint64(0xfff)
	minor := rdev&0xff | (rdev>>12)&^uint64(0xff)

	return fmt.Sprintf("%d:%d", major, minor), nil
}
