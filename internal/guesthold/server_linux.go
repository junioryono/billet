//go:build linux

package guesthold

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
	// answerBound is how long one connection may take to say what it wants. A node asks
	// and answers at once; a connection that says nothing is dropped, and the guest
	// stays held for the next.
	answerBound = 30 * time.Second
	// acceptRetry is how long the loop waits after a failure of the guest's own.
	acceptRetry = time.Second
)

// Serve holds the guest: it answers every connection on vsock Port "held", one at a
// time, and returns nil once one says "release". It returns ctx's error when ctx ends
// first, and never returns early on what a connection said.
func Serve(ctx context.Context, log *slog.Logger) error {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("guesthold: open a vsock socket: %w", err)
	}
	defer unix.Close(fd)

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return fmt.Errorf("guesthold: bind vsock port %d: %w", Port, err)
	}

	if err := unix.Listen(fd, 1); err != nil {
		return fmt.Errorf("guesthold: listen on vsock port %d: %w", Port, err)
	}

	for ctx.Err() == nil {
		waiting := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}

		ready, err := unix.Poll(waiting, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return fmt.Errorf("guesthold: wait for a connection: %w", err)
		}

		// NON-BLOCKING, so the stream's deadline applies to its reads and writes.
		conn, _, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) || errors.Is(err, unix.EAGAIN) {
				continue
			}

			log.Warn("could not accept a connection at the hold; trying again", "error", err)

			wait := time.NewTimer(acceptRetry)

			select {
			case <-ctx.Done():
			case <-wait.C:
			}

			wait.Stop()

			continue
		}

		if released := answerOne(os.NewFile(uintptr(conn), "vsock-hold"), log); released {
			return nil
		}
	}

	return ctx.Err()
}

// answerOne answers one connection, bounded, and reports whether it released the guest.
// A connection the snapshot cut, or one that says anything else, leaves it held.
func answerOne(stream *os.File, log *slog.Logger) bool {
	defer stream.Close()

	if err := stream.SetDeadline(time.Now().Add(answerBound)); err != nil {
		log.Warn("could not bound a connection at the hold", "error", err)

		return false
	}

	released, err := Answer(stream)
	if err != nil {
		log.Info("a connection at the hold ended without a release", "error", err)
	}

	return released
}
