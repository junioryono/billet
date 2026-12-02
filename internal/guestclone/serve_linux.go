//go:build linux

package guestclone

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

// Listen binds the status service's vsock Port. A bind refused (another process holds
// the port, or this one may not bind it) is an error, and the service never runs: a port
// another process holds would let it answer for the clone.
func Listen() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guestclone: open a vsock socket: %w", err)
	}

	listener := os.NewFile(uintptr(fd), "vsock-clone")

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return nil, errors.Join(fmt.Errorf("guestclone: bind vsock port %d: %w", Port, err), listener.Close())
	}

	if err := unix.Listen(fd, 4); err != nil {
		return nil, errors.Join(fmt.Errorf("guestclone: listen on vsock port %d: %w", Port, err), listener.Close())
	}

	return listener, nil
}

// Serve answers every connection from the host on listener, one at a time, each with
// the outcome recorded in dir, until ctx ends. A connection from anywhere else is closed
// unread. It writes nothing.
func Serve(ctx context.Context, listener *os.File, dir string, log *slog.Logger) error {
	defer listener.Close()

	fd := int(listener.Fd())

	for ctx.Err() == nil {
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return fmt.Errorf("guestclone: wait for a connection: %w", err)
		}

		conn, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.EAGAIN) {
				continue
			}

			log.Warn("could not accept a connection at the clone's status service; trying again", "error", err)

			pause := time.NewTimer(acceptRetry)

			select {
			case <-ctx.Done():
			case <-pause.C:
			}

			pause.Stop()

			continue
		}

		// ONLY THE HOST IS ANSWERED: what the clone became is the node's to ask.
		if !fromHost(peer) {
			log.Warn("a connection at the clone's status service came from inside the guest, not its host; " +
				"closing it")

			_ = unix.Close(conn)

			continue
		}

		stream := os.NewFile(uintptr(conn), "vsock-clone-connection")
		if err := exchange(stream, dir); err != nil {
			log.Info("an exchange at the clone's status service ended early", "error", err)
		}
	}

	return nil
}

// exchange answers one connection, bounded.
func exchange(stream *os.File, dir string) error {
	defer stream.Close()

	if err := stream.SetDeadline(time.Now().Add(ExchangeBound)); err != nil {
		return fmt.Errorf("bound the exchange: %w", err)
	}

	return Answer(stream, func() (Outcome, error) { return ReadOutcome(dir) })
}

// fromHost reports whether a connection's peer is the host.
func fromHost(peer unix.Sockaddr) bool {
	vm, ok := peer.(*unix.SockaddrVM)

	return ok && vm.CID == unix.VMADDR_CID_HOST
}
