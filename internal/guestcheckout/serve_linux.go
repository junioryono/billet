//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The ioctls that hold and let go of a filesystem's writes: _IOWR('X', 119, int) and
// _IOWR('X', 120, int) in linux/fs.h, the same on amd64 and arm64. x/sys/unix names
// neither.
const (
	ioctlFreeze = 0xC0045877
	ioctlThaw   = 0xC0045878
)

const (
	// acceptPollMillis is how often the accept loop looks at whether it should stop: a
	// listening vsock socket cannot be shut down to wake it.
	acceptPollMillis = 1000
	// acceptRetry is how long the loop waits after a failure of the guest's own.
	acceptRetry = time.Second
	// maxConnections bounds the connections answered at once: a freeze held is one, and
	// a report asked meanwhile is answered beside it.
	maxConnections = 4
)

// Listen binds the service's vsock Port. A bind refused (another process holds the port,
// or this one may not bind it) is an error, and the service never runs.
func Listen() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: open a vsock socket: %w", err)
	}

	listener := os.NewFile(uintptr(fd), "vsock-checkout")

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return nil, errors.Join(fmt.Errorf("guestcheckout: bind vsock port %d: %w", Port, err), listener.Close())
	}

	if err := unix.Listen(fd, maxConnections); err != nil {
		return nil, errors.Join(fmt.Errorf("guestcheckout: listen on vsock port %d: %w", Port, err),
			listener.Close())
	}

	return listener, nil
}

// Serve answers every connection from the host on listener, at most maxConnections at
// once, until ctx ends, and returns once every one it began has ended. A connection from
// anywhere else is closed unread.
func Serve(ctx context.Context, listener *os.File, srv *Server, log *slog.Logger) error {
	defer listener.Close()

	var wg sync.WaitGroup
	defer wg.Wait()

	slots := make(chan struct{}, maxConnections)
	fd := int(listener.Fd())

	for ctx.Err() == nil {
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return fmt.Errorf("guestcheckout: wait for a connection: %w", err)
		}

		conn, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.EAGAIN) {
				continue
			}

			log.Warn("could not accept a connection at the checkout service; trying again", "error", err)
			pause(ctx, acceptRetry)

			continue
		}

		// ONLY THE HOST ASKS: a process in the guest reaching the port over vsock's
		// loopback, which the guest's kernel is built without, could otherwise freeze its
		// own checkout under its owner.
		if !fromHost(peer) {
			log.Warn("a connection at the checkout service came from inside the guest, not its host; closing it")

			_ = unix.Close(conn)

			continue
		}

		stream := os.NewFile(uintptr(conn), "vsock-checkout-connection")

		select {
		case slots <- struct{}{}:
		default:
			// AS MANY AS IT ANSWERS AT ONCE: refused at once rather than queued, so a
			// freeze is never answered after its asker has gone.
			_ = srv.write(stream, stream, unread(WhyBusy))
			_ = stream.Close()

			continue
		}

		wg.Go(func() {
			defer func() { <-slots }()
			defer stream.Close()

			if err := srv.Answer(ctx, stream); err != nil {
				log.Info("an exchange at the checkout service ended early", "error", err)
			}
		})
	}

	return nil
}

func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// fromHost reports whether a connection's peer is the host.
func fromHost(peer unix.Sockaddr) bool {
	vm, ok := peer.(*unix.SockaddrVM)

	return ok && vm.CID == unix.VMADDR_CID_HOST
}

// Mount is a guest's checkout as its service holds it: Git reports it, and its writes
// are held by its filesystem's freeze.
type Mount struct {
	Git
	// Device is the block device the checkout must be mounted from, its agent's
	// /dev/vdb; empty takes any but the guest root's.
	Device string
	Log    *slog.Logger
	// Failed is told a freeze could not be let go: the service ends, and its next start
	// lets go of it.
	Failed func(error)
}

// thawTries is how many times a thaw is asked before the freeze is given up on, and
// thawPause how long apart.
const (
	thawTries = 5
	thawPause = 100 * time.Millisecond
)

var _ Checkout = (*Mount)(nil)

// errNotMounted is a checkout that is not the root of a filesystem of its own: freezing
// it would freeze whatever it is on, the guest's own root among them.
var errNotMounted = errors.New("the checkout is not the root of a filesystem of its own")

// errNotExt4 is a checkout on a filesystem other than the ext4 its guest made.
var errNotExt4 = errors.New("the checkout is not on ext4")

// errNotTheDevice is a checkout not mounted from its device, or on the guest root's.
var errNotTheDevice = errors.New("the checkout is not mounted from its own device")

// Freeze holds every write to the checkout's filesystem: only one whose root it is, on
// ext4. What it answers lets them go, once, whatever calls it.
func (m *Mount) Freeze() (func(), error) {
	f, err := m.open()
	if err != nil {
		return nil, err
	}

	if err := unix.IoctlSetInt(int(f.Fd()), ioctlFreeze, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("guestcheckout: freeze the checkout: %w", err), f.Close())
	}

	var once sync.Once

	return func() {
		once.Do(func() {
			defer f.Close()

			err := thawFD(int(f.Fd()))
			if err == nil {
				return
			}

			if m.Log != nil {
				m.Log.Error("could not thaw the checkout; the service ends so its next start can", "error", err)
			}

			if m.Failed != nil {
				m.Failed(err)
			}
		})
	}, nil
}

// thawFD lets go of the freeze on fd's filesystem, asking again a few times: EINVAL is a
// filesystem not frozen, which is let go already.
func thawFD(fd int) error {
	var err error

	for range thawTries {
		err = unix.IoctlSetInt(fd, ioctlThaw, 0)
		if err == nil || errors.Is(err, unix.EINVAL) {
			return nil
		}

		time.Sleep(thawPause)
	}

	return fmt.Errorf("guestcheckout: thaw the checkout: %w", err)
}

// Thaw lets go of a freeze the service left when it ended, at its start: a checkout that
// is not frozen answers EINVAL, which is nothing to let go of.
func (m *Mount) Thaw() error {
	f, err := m.open()
	if err != nil {
		return err
	}
	defer f.Close()

	return thawFD(int(f.Fd()))
}

// open opens the checkout's root, refusing one that is not a filesystem's root, or one
// that is not ext4.
func (m *Mount) open() (*os.File, error) {
	dir, err := filepath.EvalSymlinks(m.Dir)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: resolve the checkout: %w", err)
	}

	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: open the checkout: %w", err)
	}

	var st, parent, root unix.Stat_t

	var fs unix.Statfs_t

	switch {
	case unix.Fstat(int(f.Fd()), &st) != nil,
		unix.Fstatat(int(f.Fd()), "..", &parent, unix.AT_SYMLINK_NOFOLLOW) != nil,
		unix.Stat("/", &root) != nil,
		unix.Fstatfs(int(f.Fd()), &fs) != nil:
		return nil, errors.Join(errors.New("guestcheckout: the checkout's filesystem could not be read"), f.Close())
	case st.Dev == parent.Dev:
		return nil, errors.Join(errNotMounted, f.Close())
	case st.Dev == root.Dev:
		// THE GUEST'S OWN ROOT, bind-mounted where the checkout would be: freezing it would
		// freeze the guest.
		return nil, errors.Join(errNotTheDevice, f.Close())
	case fs.Type != unix.EXT4_SUPER_MAGIC:
		return nil, errors.Join(errNotExt4, f.Close())
	}

	if m.Device != "" {
		var dev unix.Stat_t

		if err := unix.Stat(m.Device, &dev); err != nil || dev.Mode&unix.S_IFMT != unix.S_IFBLK || dev.Rdev != st.Dev {
			return nil, errors.Join(errNotTheDevice, f.Close())
		}
	}

	return f, nil
}
