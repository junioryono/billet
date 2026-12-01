package nodeplane_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/relay/mux"
)

// A SUCCESSOR REGISTERING OVER THE WIRE CLOSES THE SUPERSEDED PROCESS'S CHANNEL, with the
// terminal on it, by its registration alone: before the successor dials a channel of its
// own and before anything is opened again. The route every node takes, not only the
// in-process one.
func TestARegistrationOverTheWireClosesTheSupersededChannel(t *testing.T) {
	t.Parallel()

	p, base := serve(t, &fakeStore{})
	old := dial(t, base)

	conn, err := old.DialChannel(t.Context(), nodeapi.ChannelInteractive)
	if err != nil {
		t.Fatalf("dial the channel: %v", err)
	}

	// THE OLD PROCESS'S NODE SIDE: every stream is an echo.
	node := mux.Accept(t.Context(), conn, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()

		go func() {
			defer far.Close()

			_, _ = io.Copy(far, far) //nolint:errcheck // the test reads what comes back
		}()

		return near, nil
	})
	t.Cleanup(func() { _ = node.Close() })

	stream, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal,
		Lease: "lease-1"})
	if err != nil {
		t.Fatalf("open a terminal on the old process's channel: %v", err)
	}
	defer stream.Close()

	if _, err := stream.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}

	back := make([]byte, 2)
	if _, err := io.ReadFull(stream, back); err != nil {
		t.Fatalf("the terminal did not answer before the successor registered: %v", err)
	}

	// THE SUCCESSOR REGISTERS, and does nothing else.
	_ = dial(t, base)

	ended := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(stream)
		ended <- err
	}()

	select {
	case err := <-ended:
		if !errors.Is(err, mux.ErrClosed) {
			t.Fatalf("the terminal on the superseded channel ended with %v, want mux.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a successor's registration left the superseded process's terminal open")
	}
}

// rawDial dials a relay channel by hand as the node process with incarnation would, with
// dial as its number, and answers the connection once upgraded, or nil if the plane did not
// upgrade it.
func rawDial(t *testing.T, base, incarnation, dial string) net.Conn {
	t.Helper()

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	if _, err := io.WriteString(conn, "POST /v1/nodes/n1/channels/interactive HTTP/1.1\r\nHost: plane\r\n"+
		"Connection: Upgrade\r\nUpgrade: "+nodeapi.ChannelProtocol+"\r\n"+
		nodeapi.HeaderIncarnation+": "+incarnation+"\r\n"+nodeapi.HeaderChannelDial+": "+dial+"\r\n"+
		"Content-Length: 0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	r := bufio.NewReader(conn)

	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatalf("read the plane's answer to dial %s: %v", dial, err)
	}

	// AN UPGRADE'S ANSWER HAS NO BODY; the connection after it is the channel.
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil
	}

	return &bufferedConn{Conn: conn, r: r}
}

// bufferedConn is a connection whose first bytes may already be in r.
type bufferedConn struct {
	net.Conn

	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// echoNode answers every stream on conn with an echo, as a node process would.
func echoNode(t *testing.T, conn net.Conn) *mux.Session {
	t.Helper()

	node := mux.Accept(t.Context(), conn, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()

		go func() {
			defer far.Close()

			_, _ = io.Copy(far, far) //nolint:errcheck // the test reads what comes back
		}()

		return near, nil
	})
	t.Cleanup(func() { _ = node.Close() })

	return node
}

// THE NODE'S OWN NUMBER DECIDES WHICH DIAL STANDS, through the route every node takes: dial
// 2 carries a terminal, and dial 1 arriving late, a duplicate of 2, and dial 1 again after
// the same process registered again are each upgraded and dropped, with the terminal still
// answering. The number is the header's, not one the plane gives as each arrives.
func TestTheNodesNumberDecidesWhichDialStandsOverTheWire(t *testing.T) {
	t.Parallel()

	p, base := serve(t, &fakeStore{})
	c := dial(t, base)

	second := rawDial(t, base, c.Incarnation(), "2")
	if second == nil {
		t.Fatal("dial 2 was not upgraded")
	}

	echoNode(t, second)

	stream, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal,
		Lease: "lease-1"})
	if err != nil {
		t.Fatalf("open a terminal on dial 2: %v", err)
	}
	defer stream.Close()

	answers := func(why string) {
		t.Helper()

		if _, err := stream.Write([]byte("hi")); err != nil {
			t.Fatalf("%s: %v", why, err)
		}

		back := make([]byte, 2)
		if _, err := io.ReadFull(stream, back); err != nil || string(back) != "hi" {
			t.Fatalf("%s: read %q, %v", why, back, err)
		}
	}

	answers("dial 2's terminal")

	for _, late := range []string{"1", "2"} {
		if conn := rawDial(t, base, c.Incarnation(), late); conn != nil {
			// UPGRADED, then dropped: the plane hears the number only after the upgrade.
			if _, err := io.ReadAll(conn); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Logf("dial %s ended with %v", late, err)
			}
		}

		answers("after dial " + late + " arrived")
	}

	// THE SAME PROCESS REGISTERS AGAIN, and its numbering goes on: dial 1 is still old.
	if err := c.Register(t.Context(), nodeclient.Registration{Provider: config.ProviderDocker,
		GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory}); err != nil {
		t.Fatalf("register again: %v", err)
	}

	if conn := rawDial(t, base, c.Incarnation(), "1"); conn != nil {
		_, _ = io.ReadAll(conn) //nolint:errcheck // dropped; the terminal's answer is what is checked
	}

	answers("after dial 1 arrived once the same process registered again")
}
