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
	// stays held for the next. One that asks for a proof is given ProveBound for it
	// (Answer).
	answerBound = 30 * time.Second
	// acceptRetry is how long the loop waits after a failure of the guest's own.
	acceptRetry = time.Second
)

// Serve holds the guest: it answers every connection on vsock Port as fork says
// (Answer), one at a time, and once one releases it returns the listener, still open,
// for its caller to hand to ServeReleased. It returns ctx's error when ctx ends first,
// and never returns early on what a connection said.
func Serve(ctx context.Context, fork *Fork, log *slog.Logger) (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guesthold: open a vsock socket: %w", err)
	}

	listener := os.NewFile(uintptr(fd), "vsock-hold")

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}); err != nil {
		return nil, errors.Join(fmt.Errorf("guesthold: bind vsock port %d: %w", Port, err), listener.Close())
	}

	if err := unix.Listen(fd, 1); err != nil {
		return nil, errors.Join(fmt.Errorf("guesthold: listen on vsock port %d: %w", Port, err), listener.Close())
	}

	released, err := accepting(ctx, fd, log, true, func(stream *os.File) bool { return answerOne(stream, fork, log) })
	if err != nil || !released {
		return nil, errors.Join(err, ctx.Err(), listener.Close())
	}

	return listener, nil
}

// ServeReleased answers every connection on a released guest's listener "released",
// until ctx ends, so a node whose "released" was lost hears it when it asks again. It
// closes the listener when it returns.
func ServeReleased(ctx context.Context, listener *os.File, log *slog.Logger) error {
	defer listener.Close()

	// ANYONE MAY HEAR "released": it releases nothing, and it is the same for every asker.
	_, err := accepting(ctx, int(listener.Fd()), log, false, func(stream *os.File) bool {
		defer stream.Close()

		if err := stream.SetDeadline(time.Now().Add(answerBound)); err == nil {
			if err := AnswerReleased(stream); err != nil {
				log.Info("a connection after the release ended early", "error", err)
			}
		}

		return false
	})
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil
	}

	return err
}

// accepting accepts connections on fd until ctx ends or answer reports true, handing
// each to answer, only one from the host where hostOnly says so, and reports whether
// one did.
func accepting(ctx context.Context, fd int, log *slog.Logger, hostOnly bool, answer func(*os.File) bool) (bool, error) {
	for ctx.Err() == nil {
		waiting := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}

		ready, err := unix.Poll(waiting, acceptPollMillis)
		if errors.Is(err, unix.EINTR) || (err == nil && ready == 0) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("guesthold: wait for a connection: %w", err)
		}

		// NON-BLOCKING, so the stream's deadline applies to its reads and writes.
		conn, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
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

		var stream *os.File
		if hostOnly {
			stream = admit(conn, peer, log)
		} else {
			stream = os.NewFile(uintptr(conn), "vsock-hold-connection")
		}

		if stream == nil {
			continue
		}

		if answer(stream) {
			return true, nil
		}
	}

	return false, ctx.Err()
}

// admit is an accepted connection as a stream to answer, or nil, the connection closed,
// for one that did not come from the host.
//
// ONLY THE HOST SPEAKS FOR THE NODE: a process in the guest reaching the hold over
// vsock's loopback could otherwise release a fork its node had not recorded.
func admit(conn int, peer unix.Sockaddr, log *slog.Logger) *os.File {
	if !fromHost(peer) {
		log.Warn("a connection at the hold came from inside the guest, not its host; closing it")

		_ = unix.Close(conn)

		return nil
	}

	return os.NewFile(uintptr(conn), "vsock-hold-connection")
}

// fromHost reports whether a connection's peer is the host.
func fromHost(peer unix.Sockaddr) bool {
	vm, ok := peer.(*unix.SockaddrVM)

	return ok && vm.CID == unix.VMADDR_CID_HOST
}

// answerOne answers one connection, bounded, and reports whether it released the guest.
// A connection the snapshot cut, or one that says anything else, leaves it held.
func answerOne(stream *os.File, fork *Fork, log *slog.Logger) bool {
	defer stream.Close()

	if err := stream.SetDeadline(time.Now().Add(answerBound)); err != nil {
		log.Warn("could not bound a connection at the hold", "error", err)

		return false
	}

	released, err := Answer(stream, fork)
	if err != nil {
		log.Info("a connection at the hold ended without a release", "error", err)
	}

	return released
}
