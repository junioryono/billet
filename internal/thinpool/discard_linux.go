//go:build linux && (amd64 || arm64)

package thinpool

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// blkDiscard is BLKDISCARD, _IO(0x12, 119), on amd64 and arm64: discard the byte range
// its argument names, a pair of offset and length, of the block device it is asked of.
const blkDiscard = 0x1277

// discardBlocks opens path, requires the open descriptor to be the block device want
// (major:minor), and discards length bytes from offset through that descriptor, so the
// device the discard reaches is the one proved, whatever the path names by then.
func discardBlocks(ctx context.Context, path, want string, offset, length int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// NONBLOCKING, so no FIFO at the path holds the volumes' lock; the type is
	// checked on the descriptor after.
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("thinpool: open %s to discard its blocks: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return fmt.Errorf("thinpool: read the device %s opened: %w", path, err)
	}

	if st.Mode&syscall.S_IFMT != syscall.S_IFBLK {
		return fmt.Errorf("thinpool: %s opened no block device, so nothing is discarded", path)
	}

	if got := numberOf(st.Rdev); got != want {
		return fmt.Errorf("thinpool: %s opened device %s, not %s, so nothing is discarded", path, got, want)
	}

	span := [2]uint64{uint64(offset), uint64(length)}

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), blkDiscard, uintptr(unsafe.Pointer(&span[0])))
	if errno != 0 {
		return fmt.Errorf("thinpool: discard %d bytes of %s from %d: %w", length, path, offset, errno)
	}

	return nil
}
