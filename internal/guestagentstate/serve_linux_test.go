//go:build linux

package guestagentstate

import (
	"testing"

	"golang.org/x/sys/unix"
)

// ONLY THE HOST IS ANSWERED: a connection from the guest's own CID, any other guest's, the
// hypervisor's or anything that is not vsock is closed unread.
func TestOnlyTheHostIsAnswered(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		peer unix.Sockaddr
		want bool
	}{
		"the host":       {&unix.SockaddrVM{CID: unix.VMADDR_CID_HOST}, true},
		"the hypervisor": {&unix.SockaddrVM{CID: unix.VMADDR_CID_HYPERVISOR}, false},
		"the guest":      {&unix.SockaddrVM{CID: 3}, false},
		"local":          {&unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL}, false},
		"not vsock":      {&unix.SockaddrUnix{Name: "/run/x"}, false},
		"nothing":        {nil, false},
	} {
		if got := fromHost(c.peer); got != c.want {
			t.Errorf("%s: fromHost = %t, want %t", name, got, c.want)
		}
	}
}
