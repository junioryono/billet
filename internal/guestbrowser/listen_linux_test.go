//go:build linux

package guestbrowser

import (
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// dialVsock connects to port at cid over a real vsock socket.
func dialVsock(cid, port uint32) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	if err := unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port}); err != nil {
		_ = unix.Close(fd)

		return nil, err
	}

	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)

		return nil, err
	}

	return newVsockConn(fd, vsockAddr{}, vsockAddr{cid: cid, port: port}), nil
}

// loopbackListener listens on a random high port over vsock's loopback transport, or
// skips where the host has none: vsock is not namespaced, so a fixed port would meet
// another test's.
func loopbackListener(t *testing.T) (net.Listener, uint32) {
	t.Helper()

	for range 8 {
		port := 40000 + rand.Uint32N(20000)

		l, err := listenVsock(unix.VMADDR_CID_LOCAL, port)
		if errors.Is(err, unix.EADDRINUSE) {
			continue
		}

		if err != nil {
			t.Skipf("no vsock loopback on this host: %v", err)
		}

		conn, err := dialVsock(unix.VMADDR_CID_LOCAL, port)
		if err != nil {
			_ = l.Close()

			t.Skipf("no vsock loopback on this host: %v", err)
		}

		accepted, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}

		_ = accepted.Close()
		_ = conn.Close()

		t.Cleanup(func() { _ = l.Close() })

		return l, port
	}

	t.Skip("no free vsock port")

	return nil, 0
}

// THE LISTENER IS A net.Listener ON VSOCK: it accepts, carries bytes both ways with a
// half-close passed through, and a Close ends an accept that is waiting.
func TestTheVsockListenerCarriesAStreamAndEndsOnClose(t *testing.T) {
	t.Parallel()

	l, port := loopbackListener(t)

	accepted := make(chan net.Conn, 1)

	go func() {
		c, err := l.Accept()
		if err != nil {
			close(accepted)

			return
		}

		accepted <- c
	}()

	client, err := dialVsock(unix.VMADDR_CID_LOCAL, port)
	if err != nil {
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

	if err := server.SetReadDeadline(time.Now()); err == nil {
		t.Error("a closed connection took a deadline")
	}

	waiting := make(chan error, 1)

	go func() {
		_, err := l.Accept()
		waiting <- err
	}()

	time.Sleep(50 * time.Millisecond)

	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-waiting:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("the waiting accept ended with %v, want net.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closing the listener did not end a waiting accept")
	}
}

// A DEADLINE ENDS A READ OF A VSOCK CONNECTION, which the control server's bounds rest on.
func TestAVsockConnectionHonoursItsDeadline(t *testing.T) {
	t.Parallel()

	l, port := loopbackListener(t)

	go func() {
		c, err := l.Accept()
		if err == nil {
			defer c.Close()

			time.Sleep(5 * time.Second)
		}
	}()

	client, err := dialVsock(unix.VMADDR_CID_LOCAL, port)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	start := time.Now()

	if _, err := client.Read(make([]byte, 1)); err == nil || time.Since(start) > 4*time.Second {
		t.Errorf("a read past its deadline: %v after %v", err, time.Since(start))
	}
}
