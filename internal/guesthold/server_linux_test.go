//go:build linux

package guesthold

import (
	"log/slog"
	"testing"

	"golang.org/x/sys/unix"
)

// ONLY THE HOST SPEAKS FOR THE NODE: a connection from the guest itself, over vsock's
// loopback or from another guest's CID, and one that is not vsock at all, are not the
// node's.
func TestOnlyTheHostSpeaksForTheNode(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		peer unix.Sockaddr
		want bool
	}{
		{&unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: 1024}, true},
		{&unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: 1024}, false},
		{&unix.SockaddrVM{CID: 3, Port: 1024}, false},
		{&unix.SockaddrUnix{Name: "/run/hold"}, false},
		{nil, false},
	} {
		if got := fromHost(c.peer); got != c.want {
			t.Errorf("fromHost(%#v) = %v, want %v", c.peer, got, c.want)
		}
	}
}

// A CONNECTION FROM ANYWHERE BUT THE HOST IS CLOSED BEFORE IT IS ANSWERED: the hold
// never reads a word from it, and its other end finds it gone.
func TestAConnectionNotFromTheHostIsClosedUnanswered(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	for _, c := range []struct {
		peer     unix.Sockaddr
		answered bool
	}{
		{&unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: 1024}, false},
		{&unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: 1024}, true},
	} {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}

		stream := admit(fds[0], c.peer, log)

		if (stream != nil) != c.answered {
			t.Errorf("a connection from %#v was answered: %v, want %v", c.peer, stream != nil, c.answered)
		}

		// THE OTHER END READS THE CONNECTION'S END when it was closed unanswered.
		buf := make([]byte, 1)

		if stream == nil {
			if n, err := unix.Read(fds[1], buf); n != 0 || err != nil {
				t.Errorf("the other end of a refused connection read %d, %v; want its end", n, err)
			}
		} else if err := stream.Close(); err != nil {
			t.Error(err)
		}

		if err := unix.Close(fds[1]); err != nil {
			t.Error(err)
		}
	}
}
