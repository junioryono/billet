package nodeplane_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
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
