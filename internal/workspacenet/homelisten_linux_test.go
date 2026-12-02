//go:build linux

package workspacenet

import (
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// THE HOME'S LISTENER IS THE NAMESPACE'S: a connection made inside the namespace reaches
// it, and one from the node's own namespace to the same address does not. Needs root, to
// make a namespace.
func TestTheHomesListenerIsTheNamespaces(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("making a network namespace needs root")
	}

	ns, err := Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Cleanup(func() { _ = ns.Close() })

	// ITS LOOPBACK UP, from a command forked on the namespace's own thread.
	if err := ns.Do(func() error { return exec.CommandContext(t.Context(), "ip", "link", "set", "lo", "up").Run() }); err != nil {
		t.Fatalf("bring the namespace's loopback up: %v", err)
	}

	loopback := netip.MustParseAddr("127.0.0.1")

	ln, err := ns.ListenHome(t.Context(), "lo", loopback)
	if err != nil {
		t.Fatalf("ListenHome: %v", err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan error, 1)

	go func() {
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
		}

		accepted <- err
	}()

	c, err := ns.Dial(t.Context(), netip.AddrPortFrom(loopback, HomePort))
	if err != nil {
		t.Fatalf("a connection inside the namespace: %v", err)
	}

	_ = c.Close()

	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the listener did not take a connection made inside its namespace")
	}

	d := net.Dialer{Timeout: time.Second}
	if outside, err := d.DialContext(t.Context(), "tcp4", net.JoinHostPort(loopback.String(),
		strconv.Itoa(HomePort))); err == nil {
		_ = outside.Close()

		t.Error("a connection from the node's own namespace reached the home's listener")
	}
}

// A DEVICE OR A GATEWAY THE LISTENER COULD NOT BE BOUND TO IS REFUSED before anything is
// made.
func TestAHomeListenerOnAnUnnamedDeviceIsRefused(t *testing.T) {
	t.Parallel()

	ns := &Namespace{}

	for name, tc := range map[string]struct {
		device  string
		gateway netip.Addr
	}{
		"a device with a space": {"tap 0", netip.MustParseAddr("169.254.0.1")},
		"an IPv6 gateway":       {"tap0", netip.MustParseAddr("fe80::1")},
		"no gateway":            {"tap0", netip.Addr{}},
	} {
		if _, err := ns.ListenHome(t.Context(), tc.device, tc.gateway); err == nil {
			t.Errorf("%s: a listener was made", name)
		}
	}
}
