//go:build linux

package egress

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// linkByName asks the kernel for iface's index (SIOCGIFINDEX) in the network namespace of
// the thread that makes the socket: ENODEV is the kernel's word that no device holds it.
func linkByName(iface string) (bool, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("egress: open a socket to ask after %s: %w", iface, err)
	}
	defer syscall.Close(fd)

	// struct ifreq: the name in IFNAMSIZ bytes, then a union the index is written to.
	var req [40]byte

	copy(req[:syscall.IFNAMSIZ-1], iface)

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCGIFINDEX,
		uintptr(unsafe.Pointer(&req[0])))

	switch {
	case errno == 0:
		return true, nil
	case errors.Is(errno, syscall.ENODEV):
		return false, nil
	default:
		return false, fmt.Errorf("egress: ask the kernel after %s: %w", iface, errno)
	}
}
