//go:build linux

package guestagentstate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// acceptPollMillis is how often the accept loop looks at whether it should stop: a
	// listening vsock socket cannot be shut down to wake it.
	acceptPollMillis = 1000
	// acceptRetry is how long the loop waits after a failure of the guest's own.
	acceptRetry = time.Second
)

// Listen binds the service's vsock Port. A bind refused (another process holds the port,
// or this one may not bind it) is an error, and the service never runs: a port another
// process holds would let it answer for the agent.
func Listen() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guestagentstate: open a vsock socket: %w", err)
	}

	listener := os.NewFile(uintptr(fd), "vsock-agent-state")

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return nil, errors.Join(fmt.Errorf("guestagentstate: bind vsock port %d: %w", Port, err), listener.Close())
	}

	if err := unix.Listen(fd, 4); err != nil {
		return nil, errors.Join(fmt.Errorf("guestagentstate: listen on vsock port %d: %w", Port, err),
			listener.Close())
	}

	return listener, nil
}

// Serve answers every connection from the host on listener, one at a time, each with
// what read says, until ctx ends. A connection from anywhere else is closed unread. It
// writes nothing but its answers.
func Serve(ctx context.Context, listener *os.File, read func(context.Context) Answer, log *slog.Logger) error {
	defer listener.Close()

	// A DESCRIPTOR OF ITS OWN, duplicated inside Control and never through Fd(), which puts
	// the socket back into blocking mode: an accept whose connection went between the poll and
	// it would then wait for the next, and the service would see neither its stop nor anything
	// else until one came. The duplicate shares the listener's non-blocking flag and is this
	// loop's to close, so no close elsewhere hands its number to something else.
	raw, err := listener.SyscallConn()
	if err != nil {
		return fmt.Errorf("guestagentstate: reach the listener: %w", err)
	}

	fd, derr := -1, error(nil)
	// CLOSE-ON-EXEC, as the listener is: a plain dup would make it inheritable.
	if err := raw.Control(func(d uintptr) {
		fd, derr = unix.FcntlInt(d, unix.F_DUPFD_CLOEXEC, 0)
	}); err != nil || derr != nil {
		return fmt.Errorf("guestagentstate: reach the listener: %w", errors.Join(err, derr))
	}
	defer unix.Close(fd)

	for ctx.Err() == nil {
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return fmt.Errorf("guestagentstate: wait for a connection: %w", err)
		}

		conn, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.EAGAIN) {
				continue
			}

			log.Warn("could not accept a connection at the agent's state service; trying again", "error", err)

			pause := time.NewTimer(acceptRetry)

			select {
			case <-ctx.Done():
			case <-pause.C:
			}

			pause.Stop()

			continue
		}

		// ONLY THE HOST IS ANSWERED: what the agent is doing is its node's to ask.
		if !fromHost(peer) {
			log.Warn("a connection at the agent's state service came from inside the guest, not its host; " +
				"closing it")

			_ = unix.Close(conn)

			continue
		}

		stream := os.NewFile(uintptr(conn), "vsock-agent-state-connection")

		if err := Reply(ctx, stream, read); err != nil {
			log.Info("an exchange at the agent's state service ended early", "error", err)
		}

		_ = stream.Close()
	}

	return nil
}

// fromHost reports whether a connection's peer is the host.
func fromHost(peer unix.Sockaddr) bool {
	vm, ok := peer.(*unix.SockaddrVM)

	return ok && vm.CID == unix.VMADDR_CID_HOST
}
