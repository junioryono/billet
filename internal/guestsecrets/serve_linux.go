//go:build linux

package guestsecrets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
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

// Listen binds the receiver's vsock Port. A bind refused (another process holds the
// port, or this one may not bind it) is an error, and the receiver never runs: a port
// another process holds would hand that process every set.
func Listen() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guestsecrets: open a vsock socket: %w", err)
	}

	listener := os.NewFile(uintptr(fd), "vsock-secrets")

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return nil, errors.Join(fmt.Errorf("guestsecrets: bind vsock port %d: %w", Port, err), listener.Close())
	}

	if err := unix.Listen(fd, 1); err != nil {
		return nil, errors.Join(fmt.Errorf("guestsecrets: listen on vsock port %d: %w", Port, err), listener.Close())
	}

	return listener, nil
}

// Serve answers every connection from the host on listener, one at a time, each one
// exchange (Receive), until ctx ends. A connection from anywhere else is closed unread.
func Serve(ctx context.Context, listener *os.File, apply func(Set) Answer, log *slog.Logger) error {
	defer listener.Close()

	fd := int(listener.Fd())

	for ctx.Err() == nil {
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return fmt.Errorf("guestsecrets: wait for a connection: %w", err)
		}

		conn, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.EAGAIN) {
				continue
			}

			log.Warn("could not accept a connection at the receiver; trying again", "error", err)

			pause := time.NewTimer(acceptRetry)

			select {
			case <-ctx.Done():
			case <-pause.C:
			}

			pause.Stop()

			continue
		}

		// ONLY THE HOST HANDS A SET: a process in the guest reaching the port over vsock's
		// loopback, which the guest's kernel is built without, would otherwise write the
		// workspace user's files.
		if !fromHost(peer) {
			log.Warn("a connection at the receiver came from inside the guest, not its host; closing it")

			_ = unix.Close(conn)

			continue
		}

		stream := os.NewFile(uintptr(conn), "vsock-secrets-connection")
		if err := exchange(stream, apply); err != nil {
			log.Info("an exchange at the receiver ended early", "error", err)
		}
	}

	return nil
}

// exchange answers one connection, bounded.
func exchange(stream *os.File, apply func(Set) Answer) error {
	defer stream.Close()

	if err := stream.SetDeadline(time.Now().Add(ExchangeBound)); err != nil {
		return fmt.Errorf("bound the exchange: %w", err)
	}

	return Receive(stream, apply)
}

// fromHost reports whether a connection's peer is the host.
func fromHost(peer unix.Sockaddr) bool {
	vm, ok := peer.(*unix.SockaddrVM)

	return ok && vm.CID == unix.VMADDR_CID_HOST
}

// Notify tells the service manager the receiver is listening, when it runs as a unit
// that waits to be told (NOTIFY_SOCKET); without one it does nothing.
func Notify() error {
	socket := os.Getenv("NOTIFY_SOCKET")
	if socket == "" {
		return nil
	}

	if socket[0] == '@' {
		socket = "\x00" + socket[1:]
	}

	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("guestsecrets: reach the service manager: %w", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("READY=1")); err != nil {
		return fmt.Errorf("guestsecrets: tell the service manager it is ready: %w", err)
	}

	return nil
}
