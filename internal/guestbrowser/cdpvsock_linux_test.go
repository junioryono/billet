//go:build linux

package guestbrowser

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A WEBSOCKET IS CARRIED OVER THE ENGINE'S OWN VSOCK LISTENER, as a node reaches CDP in a
// real guest (#1022): upgraded, and then carried both ways for as long as its session, not
// ended once the upgrade is answered. The same proxy over TCP is
// TestAWebSocketIsProxiedToChromesLoopbackEndpoint; this one runs where vsock's loopback
// transport is.
func TestAWebSocketIsCarriedOverTheVsockListener(t *testing.T) {
	t.Parallel()

	f := newFakeDevTools(t)
	port := f.port(t)

	l, vport := loopbackListener(t, unix.VMADDR_CID_LOCAL)

	// THE SERVER ENDS WITH THE TEST, and is joined.
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() {
		served <- serveCDP(ctx, l, func() (endpoint, bool) {
			return endpoint{port: port, path: testBrowserPath, launch: testLaunch}, true
		}, quiet())
	}()

	t.Cleanup(func() {
		cancel()
		<-served
	})

	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: vport}); err != nil {
		_ = unix.Close(fd)
		t.Fatal(err)
	}

	// NON-BLOCKING ONCE CONNECTED, so the file is in the poller and its deadline bounds
	// every read and write below: a proxy that holds the connection without carrying its
	// bytes fails the test rather than stalls it.
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		t.Fatal(err)
	}

	conn := os.NewFile(uintptr(fd), "vsock-client")
	t.Cleanup(func() { _ = conn.Close() })

	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("the client's connection takes no deadline: %v", err)
	}

	if _, err := conn.WriteString(upgrade("/devtools/browser", "")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)

	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade answered %v, %v", resp, err)
	}

	_ = resp.Body.Close()

	if _, err := conn.WriteString("ping"); err != nil {
		t.Fatalf("write after the upgrade: %v", err)
	}

	echo := make([]byte, 4)
	if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "ping" {
		t.Errorf("echoed %q, %v, want ping", echo, err)
	}
}
