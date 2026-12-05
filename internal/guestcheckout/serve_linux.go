//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	// EVERY OWNER'S START IT ADMITTED ENDS BEFORE IT RETURNS, after the connections: each runs on
	// past its answer (#1462).
	defer srv.WaitStarts()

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
			if err := srv.write(stream, stream, unread(WhyBusy)); err != nil {
				log.Info("could not refuse a connection beyond the service's slots", "error", err)
			}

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
	// lets go of it, while this one goes on asking.
	Failed func(error)
	// Record, when set, is where a freeze's deadline is kept while it is held, on the
	// guest's tmpfs, so a start after a service that ended holding one lets it go no
	// sooner than its bound (Thaw).
	Record string
	// Bound is how long a freeze is held at most; FreezeBound when zero.
	Bound time.Duration

	// failed is set once a thaw could not be made: no freeze is made after it, whose
	// failure would forget the record the next start lets go by.
	failed atomic.Bool
}

// ext4RootInode is the inode of every ext4 filesystem's root directory.
const ext4RootInode = 2

// thawRetry is how often a thaw that failed is asked again, for as long as the process
// runs.
const thawRetry = time.Second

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

// errThawFailed is a freeze asked after one could not be let go.
var errThawFailed = errors.New("an earlier freeze of the checkout could not be let go")

// errMountedBeneath is a checkout with a filesystem mounted inside it, which hides what is
// under it from a report, or whose mounts could not be read.
var errMountedBeneath = errors.New("the checkout has a filesystem mounted inside it, or its mounts could not be read")

// mountedBeneath reports whether anything is mounted strictly inside dir, by this
// process's mount table.
func mountedBeneath(dir string) (bool, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, fmt.Errorf("guestcheckout: read the mounts: %w", err)
	}

	for line := range strings.Lines(string(data)) {
		// THE KERNEL'S OWN SEPARATOR, a space: a path's other white space, Unicode's
		// included, is part of the field.
		fields := strings.Split(strings.TrimRight(line, "\n"), " ")
		if len(fields) < 5 {
			return false, errors.New("guestcheckout: a mount table line it cannot read")
		}

		if strings.HasPrefix(unescapeMountPoint(fields[4]), strings.TrimSuffix(dir, "/")+"/") {
			return true, nil
		}
	}

	return false, nil
}

// unescapeMountPoint undoes mountinfo's escapes: a space, a tab, a newline and a
// backslash in a path are written as \ and three octal digits.
func unescapeMountPoint(s string) string {
	var b strings.Builder

	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3

			continue
		}

		b.WriteByte(s[i])
	}

	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// errNotTheDevice is a checkout not mounted from its device, or on the guest root's.
var errNotTheDevice = errors.New("the checkout is not mounted from its own device")

// Freeze holds every write to the checkout's filesystem: only one whose root it is, on
// ext4. What it answers lets them go, once, whatever calls it.
func (m *Mount) Freeze() (func(), error) {
	if m.failed.Load() {
		return nil, errThawFailed
	}

	f, err := m.open()
	if err != nil {
		return nil, err
	}

	// ITS DEADLINE IS KEPT BEFORE IT IS FROZEN: a service killed while it holds the freeze
	// leaves it, and its next start must not let go sooner than the bound the node counts
	// on.
	// PENDING UNTIL IT HOLDS: a start that finds it waits the whole bound.
	if err := m.record(true); err != nil {
		return nil, errors.Join(err, f.Close())
	}

	if err := unix.IoctlSetInt(int(f.Fd()), ioctlFreeze, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("guestcheckout: freeze the checkout: %w", err), m.forget(), f.Close())
	}

	var once sync.Once

	thaw := func() {
		once.Do(func() {
			err := thawFD(int(f.Fd()))
			if err == nil {
				m.logForget()
				_ = f.Close()

				return
			}

			if m.Log != nil {
				m.Log.Error("could not thaw the checkout; asking again, and the service ends so its next start "+
					"can", "error", err)
			}

			m.failed.Store(true)

			if m.Failed != nil {
				m.Failed(err)
			}

			// ASKED AGAIN APART FROM EVERYTHING ELSE: what waits on the frozen checkout, a
			// report among them, ends only once it is thawed, and the service cannot end
			// before that. Its record is left: a freeze made since may own it, and a record
			// left over costs a start at most the bound.
			go func() {
				defer f.Close()

				for thawFD(int(f.Fd())) != nil {
					time.Sleep(thawRetry)
				}
			}()
		})
	}

	// AND AGAIN ONCE IT HOLDS: a freeze waits for the filesystem's writers, and its bound
	// counts from when it holds. One that cannot be kept so is let go, as any freeze is,
	// and refused.
	if err := m.record(false); err != nil {
		thaw()

		return nil, err
	}

	return thaw, nil
}

// bound is how long a freeze is held at most.
func (m *Mount) bound() time.Duration {
	if m.Bound > 0 {
		return m.Bound
	}

	return FreezeBound
}

// boottime is the guest's clock that counts on across a service's restart.
func boottime() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, fmt.Errorf("guestcheckout: read the clock: %w", err)
	}

	return time.Duration(ts.Nano()), nil
}

// pendingRecord is a freeze's record before it holds, which a start waits the whole
// bound for.
const pendingRecord = "pending"

// record keeps a freeze's deadline: pending before it holds, and its bound from now once
// it does.
func (m *Mount) record(pending bool) error {
	if m.Record == "" {
		return nil
	}

	body := pendingRecord

	if !pending {
		now, err := boottime()
		if err != nil {
			return err
		}

		body = strconv.FormatInt(int64(now+m.bound()), 10)
	}

	if err := os.WriteFile(m.Record, []byte(body+"\n"), 0o600); err != nil {
		return fmt.Errorf("guestcheckout: keep the freeze's deadline: %w", err)
	}

	return nil
}

// forget removes the record of a freeze no longer held.
func (m *Mount) forget() error {
	if m.Record == "" {
		return nil
	}

	if err := os.Remove(m.Record); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("guestcheckout: forget the freeze's deadline: %w", err)
	}

	return nil
}

func (m *Mount) logForget() {
	if err := m.forget(); err != nil && m.Log != nil {
		m.Log.Warn("could not forget a freeze let go; the next start waits out its bound", "error", err)
	}
}

// heldUntil is how long a freeze a service left is still to be held, by its record:
// zero for none, and the whole bound for one pending or that cannot be read.
func (m *Mount) heldUntil() time.Duration {
	if m.Record == "" {
		return 0
	}

	data, err := os.ReadFile(m.Record)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}

	now, nowErr := boottime()

	deadline, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || nowErr != nil || parseErr != nil {
		return m.bound()
	}

	return min(max(time.Duration(deadline)-now, 0), m.bound())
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

// Thaw lets go of a freeze the service left when it ended, at its start, and no sooner
// than its bound: a node may be stopping the VM on its answer until then. A checkout that
// is not frozen answers EINVAL, which is nothing to let go of.
func (m *Mount) Thaw(ctx context.Context) error {
	// A RECORD DECIDES ONLY HOW LONG IT WAITS: a freeze whose record was lost (one asked
	// while another could not be let go overwrites and forgets it) is let go too, on the
	// filesystem a freeze is made on, where a thaw of nothing frozen is nothing.
	if wait := m.heldUntil(); wait > 0 {
		if m.Log != nil {
			m.Log.Info("an earlier service left a freeze; letting it go at its bound", "in", wait.Round(time.Second))
		}

		pause(ctx, wait)

		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// THE FILESYSTEM A FREEZE IS MADE ON, its root, from its device: whatever was mounted
	// inside it since, a checkout a freeze was left on must be let go. One that cannot be
	// opened so was never frozen by this service; its record, waited out, is forgotten
	// rather than kept, so it keeps no start down.
	f, err := m.openFrozen()

	switch {
	case errors.Is(err, errNotMounted), errors.Is(err, errNotTheDevice), errors.Is(err, errNotExt4):
		// NOT A CHECKOUT A FREEZE IS MADE ON, so none of this service's: it serves, and
		// refuses every freeze.
		m.logForget()

		return nil
	case err != nil:
		// COULD-NOT-TELL KEEPS THE RECORD, and the start fails, so the next one asks again.
		return err
	}
	defer f.Close()

	if err := thawFD(int(f.Fd())); err != nil {
		return err
	}

	// LET GO: a record that cannot be forgotten costs a later start at most the bound, and
	// stops nothing now.
	m.logForget()

	return nil
}

// open opens the checkout's root to freeze it: openFrozen's, with nothing mounted inside
// it.
func (m *Mount) open() (*os.File, error) {
	f, dir, err := m.openFrozenAt()
	if err != nil {
		return nil, err
	}

	if hidden, err := mountedBeneath(dir); err != nil || hidden {
		// A MOUNT INSIDE THE CHECKOUT HIDES WHAT IS UNDER IT from a report.
		return nil, errors.Join(errMountedBeneath, err, f.Close())
	}

	return f, nil
}

// openFrozen opens the filesystem a freeze is made on: the checkout's root, from its own
// device, its filesystem's root inode.
func (m *Mount) openFrozen() (*os.File, error) {
	f, _, err := m.openFrozenAt()

	return f, err
}

// openFrozenAt is openFrozen, and the path it resolved.
func (m *Mount) openFrozenAt() (*os.File, string, error) {
	f, dir, err := m.openRootAt()
	if err != nil {
		return nil, "", err
	}

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, "", errors.Join(errors.New("guestcheckout: the checkout's filesystem could not be read"), f.Close())
	}

	if st.Ino != ext4RootInode {
		// A DIRECTORY OF THE RIGHT FILESYSTEM, BIND-MOUNTED: its freeze holds the whole
		// volume while its report reads only this part of it.
		return nil, "", errors.Join(errNotMounted, f.Close())
	}

	if m.Device != "" {
		var dev unix.Stat_t

		// ONLY A DEVICE READ AND PROVED ANOTHER IS errNotTheDevice: one that cannot be read is
		// could-not-tell, which a start does not take for a checkout not its own.
		// NEVER "NO CHECKOUT YET", which a start tolerates: a device not there now is could-
		// not-tell, kept as such by its words and never by its cause.
		if err := unix.Stat(m.Device, &dev); err != nil {
			return nil, "", errors.Join(fmt.Errorf("guestcheckout: read the checkout's device: %s", err.Error()),
				f.Close())
		}

		if dev.Mode&unix.S_IFMT != unix.S_IFBLK || dev.Rdev != st.Dev {
			return nil, "", errors.Join(errNotTheDevice, f.Close())
		}
	}

	return f, dir, nil
}

// openRootAt opens the checkout's root, refusing one that is not a filesystem's root, the
// guest root's, or one that is not ext4, and answers the path it resolved.
func (m *Mount) openRootAt() (*os.File, string, error) {
	// ABSOLUTE, as the mount table names every mount point.
	abs, err := filepath.Abs(m.Dir)
	if err != nil {
		return nil, "", fmt.Errorf("guestcheckout: resolve the checkout: %w", err)
	}

	dir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, "", fmt.Errorf("guestcheckout: resolve the checkout: %w", err)
	}

	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, "", fmt.Errorf("guestcheckout: open the checkout: %w", err)
	}

	var st, parent, root unix.Stat_t

	var fs unix.Statfs_t

	switch {
	case unix.Fstat(int(f.Fd()), &st) != nil,
		unix.Fstatat(int(f.Fd()), "..", &parent, unix.AT_SYMLINK_NOFOLLOW) != nil,
		unix.Stat("/", &root) != nil,
		unix.Fstatfs(int(f.Fd()), &fs) != nil:
		return nil, "", errors.Join(errors.New("guestcheckout: the checkout's filesystem could not be read"), f.Close())
	case st.Dev == parent.Dev:
		return nil, "", errors.Join(errNotMounted, f.Close())
	case st.Dev == root.Dev:
		// THE GUEST'S OWN ROOT, bind-mounted where the checkout would be: freezing it would
		// freeze the guest.
		return nil, "", errors.Join(errNotTheDevice, f.Close())
	case fs.Type != unix.EXT4_SUPER_MAGIC:
		return nil, "", errors.Join(errNotExt4, f.Close())
	}

	return f, dir, nil
}
