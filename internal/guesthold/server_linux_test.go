//go:build linux

package guesthold

import (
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
