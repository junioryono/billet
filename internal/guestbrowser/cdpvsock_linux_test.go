//go:build linux

package guestbrowser

import (
	"bufio"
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

	go func() {
		_ = serveCDP(t.Context(), l, func() (endpoint, bool) { //nolint:errcheck // ends with the test
			return endpoint{port: port, path: testBrowserPath, launch: testLaunch}, true
		}, quiet())
	}()

	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: vport}); err != nil {
		_ = unix.Close(fd)
		t.Fatal(err)
	}

	conn := os.NewFile(uintptr(fd), "vsock-client")
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := io.WriteString(conn, upgrade("/devtools/browser", "")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)

	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade answered %v, %v", resp, err)
	}

	_ = resp.Body.Close()

	// AFTER A PAUSE, as a client that reads the handshake and then sends its first call.
	time.Sleep(200 * time.Millisecond)

	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write after the upgrade: %v", err)
	}

	echo := make([]byte, 4)
	if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "ping" {
		t.Errorf("echoed %q, %v, want ping", echo, err)
	}
}
