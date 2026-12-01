//go:build linux

package workspacenet

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// Namespace is a node's handle on one workspace's network namespace: an open
// descriptor of it, which keeps it alive while it is held.
//
// NEVER A NAMED NAMESPACE. A node runs under ProtectSystem=strict, where /run/netns is
// read-only, and a name is a mount that would outlive the guest. The namespace lives
// as long as something holds it: this handle until the guest's VMM has joined it
// (through Path), then the VMM itself. So a node that dies before the VMM starts
// leaves nothing, and a namespace is gone, its veth with it, once its VMM is and every
// handle and socket in it is closed.
type Namespace struct {
	file *os.File
}

// Create makes a new network namespace and answers a handle on it. The calling
// goroutine's namespace is not changed.
func Create() (*Namespace, error) {
	var ns *Namespace

	err := onLockedThread(func() error {
		// UNSHARE MOVES THIS THREAD, and only this one: the handle is taken from it, and
		// onLockedThread puts it back, or retires it if it cannot.
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			return fmt.Errorf("workspacenet: make a network namespace: %w", err)
		}

		f, err := os.Open(threadNamespace)
		if err != nil {
			return fmt.Errorf("workspacenet: open the new network namespace: %w", err)
		}

		ns = &Namespace{file: f}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return ns, nil
}

// Current answers a handle on the network namespace this process's threads run in: the
// host's, for a node.
//
// A HANDLE, NEVER A PID. Naming a namespace by a pid names the namespace of that pid's
// main thread, which is not always the one its other threads run in: a thread locked
// into another namespace that ends stays there if it was the main one, since the
// runtime never ends the main thread. A device sent to a pid could land in a workspace's
// namespace that way; one sent to this handle lands where it was taken.
func Current() (*Namespace, error) {
	var ns *Namespace

	err := onLockedThread(func() error {
		f, err := os.Open(threadNamespace)
		if err != nil {
			return fmt.Errorf("workspacenet: open this process's network namespace: %w", err)
		}

		ns = &Namespace{file: f}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return ns, nil
}

// Open answers a handle on the network namespace process pid is in. THE CALLER PROVES
// pid IS THE PROCESS IT MEANS, before and after, because a pid is a number the kernel
// hands out again.
func Open(pid int) (*Namespace, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/ns/net")
	if err != nil {
		return nil, fmt.Errorf("workspacenet: open the network namespace of pid %d: %w", pid, err)
	}

	return &Namespace{file: f}, nil
}

// Path names the namespace for a process this one starts, the jailer's --netns or
// nsenter's --net: this process's descriptor of it, which a child running as root can
// open while the handle is held. ONLY WHILE THE CALLER HOLDS IT: a closed handle's number
// is the next open's, so a path read before a Close names whatever that is.
func (n *Namespace) Path() string {
	return "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/" + strconv.Itoa(int(n.file.Fd()))
}

// Inode identifies the namespace: two handles with one inode are one namespace.
func (n *Namespace) Inode() (uint64, error) {
	var st unix.Stat_t

	err := n.withFD(func(fd int) error { return unix.Fstat(fd, &st) })
	if err != nil {
		return 0, fmt.Errorf("workspacenet: read the network namespace's identity: %w", err)
	}

	return st.Ino, nil
}

// Do runs fn on a thread inside the namespace. A socket fn creates is the namespace's
// for its whole life, wherever it is used from afterwards.
func (n *Namespace) Do(fn func() error) error {
	return onLockedThread(func() error {
		if err := n.withFD(func(fd int) error { return unix.Setns(fd, unix.CLONE_NEWNET) }); err != nil {
			return fmt.Errorf("workspacenet: enter the network namespace: %w", err)
		}

		return fn()
	})
}

// withFD runs fn with the handle's descriptor HELD OPEN for the call.
//
// NEVER A BARE Fd(): a Close on another goroutine between reading the number and using it
// frees the number, the next open anywhere in the process can take it, and setns would
// then enter whatever namespace that open is, another workspace's included. The raw
// connection's Control holds a reference on the descriptor: a Close during the call
// returns at once (an nsfs file is not pollable, so nothing waits), but the number is not
// given back to the kernel until Control returns, and a Control after a Close fails.
func (n *Namespace) withFD(fn func(fd int) error) error {
	raw, err := n.file.SyscallConn()
	if err != nil {
		return err
	}

	var fnErr error

	if err := raw.Control(func(fd uintptr) { fnErr = fn(int(fd)) }); err != nil {
		return err
	}

	return fnErr
}

// Close lets the namespace go, as far as this handle keeps it.
func (n *Namespace) Close() error {
	if n == nil || n.file == nil {
		return nil
	}

	return n.file.Close()
}

// threadNamespace is the calling thread's own network namespace, not its process's.
const threadNamespace = "/proc/thread-self/ns/net"

// errThreadLost says a thread could not be put back in its namespace, so it was
// retired with the goroutine that ran on it.
var errThreadLost = errors.New("workspacenet: a thread could not return to its network namespace")

// onLockedThread runs fn on a goroutine locked to its own thread, and puts the thread
// back in the namespace it started in afterwards.
//
// A THREAD THAT CANNOT GO BACK IS RETIRED, NEVER REUSED. The goroutine exits still
// locked, which ends its thread, because the runtime would otherwise schedule other
// goroutines on a thread in a workspace's namespace: a socket any of them made would be
// the workspace's.
func onLockedThread(fn func() error) error {
	result := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		home, err := os.Open(threadNamespace)
		if err != nil {
			runtime.UnlockOSThread()

			result <- fmt.Errorf("workspacenet: open this thread's network namespace: %w", err)

			return
		}
		defer home.Close()

		fnErr := fn()

		if err := unix.Setns(int(home.Fd()), unix.CLONE_NEWNET); err != nil {
			result <- errors.Join(fnErr, fmt.Errorf("%w: %w", errThreadLost, err))

			return
		}

		runtime.UnlockOSThread()

		result <- fnErr
	}()

	return <-result
}
