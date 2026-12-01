//go:build linux

package guestbrowser

import (
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// dialVsock connects to port on the guest's own loopback over a real vsock socket.
func dialVsock(port uint32) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: port}); err != nil {
		_ = unix.Close(fd)

		return nil, err
	}

	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)

		return nil, err
	}

	return newVsockConn(fd, vsockAddr{}, vsockAddr{cid: unix.VMADDR_CID_LOCAL, port: port}), nil
}

// unavailable says err is a host without vsock's loopback transport, which skips; any
// other failure is the listener's, and fails.
func unavailable(err error) bool {
	return errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.ENETUNREACH) ||
		errors.Is(err, unix.EADDRNOTAVAIL) || errors.Is(err, unix.ECONNRESET) || errors.Is(err, unix.ENOENT)
}

// loopbackListener listens on a random high port over vsock's loopback transport,
// admitting peer, or skips where the host has no such transport: vsock is not
// namespaced, so a fixed port would meet another test's.
func loopbackListener(t *testing.T, peer uint32) (net.Listener, uint32) {
	t.Helper()

	for range 8 {
		port := 40000 + rand.Uint32N(20000)

		l, err := listenVsock(unix.VMADDR_CID_LOCAL, port, peer)
		if errors.Is(err, unix.EADDRINUSE) {
			continue
		}

		if err != nil {
			if unavailable(err) {
				t.Skipf("no vsock loopback on this host: %v", err)
			}

			t.Fatal(err)
		}

		t.Cleanup(func() { _ = l.Close() })

		return l, port
	}

	t.Skip("no free vsock port")

	return nil, 0
}

// acceptOne accepts one connection in the background.
func acceptOne(t *testing.T, l net.Listener) <-chan net.Conn {
	t.Helper()

	accepted := make(chan net.Conn, 1)

	go func() {
		c, err := l.Accept()
		if err != nil {
			close(accepted)

			return
		}

		accepted <- c
	}()

	return accepted
}

// THE LISTENER IS A net.Listener ON VSOCK: it accepts, carries bytes both ways with a
// half-close passed through, and a Close ends an accept that is waiting.
func TestTheVsockListenerCarriesAStreamAndEndsOnClose(t *testing.T) {
	t.Parallel()

	l, port := loopbackListener(t, unix.VMADDR_CID_LOCAL)
	accepted := acceptOne(t, l)

	client, err := dialVsock(port)
	if err != nil {
		if unavailable(err) {
			t.Skipf("no vsock loopback on this host: %v", err)
		}

		t.Fatal(err)
	}
	defer client.Close()

	server, ok := <-accepted
	if !ok {
		t.Fatal("no connection was accepted")
	}
	defer server.Close()

	if _, err := io.WriteString(client, "request"); err != nil {
		t.Fatal(err)
	}

	vc, ok := client.(*vsockConn)
	if !ok {
		t.Fatalf("a vsock connection is a %T", client)
	}

	if err := vc.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	got, err := io.ReadAll(server)
	if err != nil || string(got) != "request" {
		t.Fatalf("the server read %q, %v, want the request and then its end", got, err)
	}

	if _, err := io.WriteString(server, "reply"); err != nil {
		t.Fatalf("a write after the client's half-close: %v", err)
	}

	_ = server.Close()

	reply, err := io.ReadAll(client)
	if err != nil || string(reply) != "reply" {
		t.Errorf("the client read %q, %v", reply, err)
	}

	// A CLOSE ENDS AN ACCEPT: one waiting, or one that comes after, with net.ErrClosed.
	waiting := make(chan error, 1)

	go func() {
		_, err := l.Accept()
		waiting <- err
	}()

	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-waiting:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("the accept ended with %v, want net.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closing the listener did not end an accept")
	}
}

// ONLY THE PEER THE LISTENER ADMITS IS HANDED OVER: a connection from any other CID is
// closed and never accepted, as a guest's own processes are on the node's ports.
func TestTheVsockListenerAdmitsOnlyItsPeer(t *testing.T) {
	t.Parallel()

	l, port := loopbackListener(t, unix.VMADDR_CID_HOST)
	accepted := acceptOne(t, l)

	client, err := dialVsock(port)
	if err != nil {
		if unavailable(err) {
			t.Skipf("no vsock loopback on this host: %v", err)
		}

		t.Fatal(err)
	}
	defer client.Close()

	if err := client.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, unix.ECONNRESET) {
		t.Errorf("a peer the listener does not admit read %v, want its connection closed", err)
	}

	select {
	case c, ok := <-accepted:
		if ok {
			_ = c.Close()

			t.Error("a peer the listener does not admit was accepted")
		}
	default:
	}
}

// A DEADLINE ENDS A READ OF A VSOCK CONNECTION, which the control server's bounds rest on.
func TestAVsockConnectionHonoursItsDeadline(t *testing.T) {
	t.Parallel()

	l, port := loopbackListener(t, unix.VMADDR_CID_LOCAL)
	accepted := acceptOne(t, l)

	client, err := dialVsock(port)
	if err != nil {
		if unavailable(err) {
			t.Skipf("no vsock loopback on this host: %v", err)
		}

		t.Fatal(err)
	}
	defer client.Close()

	// THE PEER SAYS NOTHING AND STAYS until the test ends, so only the deadline ends the read.
	if peer, ok := <-accepted; ok {
		t.Cleanup(func() { _ = peer.Close() })
	}

	if err := client.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a read past its deadline: %v, want os.ErrDeadlineExceeded", err)
	}
}

// THE PORTS' LISTENER, AS Serve MAKES IT, ADMITS THE HOST ALONE: a connection from the
// guest's own loopback is closed, and the listener goes on accepting after it.
func TestThePortsListenerAdmitsTheHostAlone(t *testing.T) {
	t.Parallel()

	var (
		l    net.Listener
		port uint32
	)

	for range 8 {
		port = 40000 + rand.Uint32N(20000)

		var err error

		l, err = ListenVsock(port)
		if errors.Is(err, unix.EADDRINUSE) {
			continue
		}

		if err != nil {
			if unavailable(err) {
				t.Skipf("no vsock on this host: %v", err)
			}

			t.Fatal(err)
		}

		break
	}

	if l == nil {
		t.Skip("no free vsock port")
	}

	accepted := make(chan error, 1)

	go func() {
		c, err := l.Accept()
		if err == nil {
			_ = c.Close()
		}

		accepted <- err
	}()

	for range 2 {
		client, err := dialVsock(port)
		if err != nil {
			if unavailable(err) {
				_ = l.Close()

				t.Skipf("no vsock loopback on this host: %v", err)
			}

			t.Fatal(err)
		}

		if err := client.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, unix.ECONNRESET) {
			t.Errorf("the guest's own connection read %v, want it closed", err)
		}

		_ = client.Close()
	}

	select {
	case err := <-accepted:
		t.Fatalf("the accept ended (%v) on a connection it should have closed and passed over", err)
	default:
	}

	_ = l.Close()

	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("the accept ended with %v, want net.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closing the listener did not end its accept")
	}
}
