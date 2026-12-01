package e2e

import (
	"errors"
	"io"
	"net"
	"testing"

	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A WORKSPACE'S TERMINAL IS REACHED OVER THE NODE'S OWN RELAY CHANNEL (#511): the plane opens
// a stream on the channel the node dialled after it registered, the node's runtime answers it
// only for a workspace the ledger charges it, and the guest's bytes come back. Nothing on the
// node listens: the only connection is the one it dialled. A port the workspace does not permit
// is refused by the node's sentinel, carried through the plane, with nothing of the provider's
// error in it.
func TestAWorkspacesTerminalIsReachedOverTheNodesRelayChannel(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "relay",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	compute, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the workspace's compute: %v", err)
	}

	// THE GUEST'S TERMINAL is an echo the harness serves on the workspace's own port, for
	// every VMM the workspace runs in.
	host.ServeGuest(ws.ID, guestattach.Port, func(conn net.Conn) { _, _ = io.Copy(conn, conn) }) //nolint:errcheck // the terminal's reads are what is checked

	stream, err := s.wire.OpenNodeStream(t.Context(), compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceTerminal, Compute: compute.ID,
	})
	if err != nil {
		t.Fatalf("open the workspace's terminal: %v", err)
	}
	defer stream.Close()

	sent := make(chan error, 1)

	go func() {
		_, err := stream.Write([]byte("whoami\n"))
		sent <- err
	}()

	back := make([]byte, len("whoami\n"))
	if _, err := io.ReadFull(stream, back); err != nil || string(back) != "whoami\n" {
		t.Fatalf("the workspace's terminal answered %q, %v", back, err)
	}

	if err := <-sent; err != nil {
		t.Fatalf("write to the terminal: %v", err)
	}

	// A PORT THE WORKSPACE DOES NOT PERMIT is the node's refusal, by its sentinel, however the
	// guest is serving it.
	host.ServeGuest(ws.ID, 22, func(conn net.Conn) { _, _ = conn.Write([]byte("SSH-2.0-guest\r\n")) }) //nolint:errcheck // nothing should ever read it

	_, err = s.wire.OpenNodeStream(t.Context(), compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspacePort, Compute: compute.ID, Port: 22,
	})
	if !errors.Is(err, nodeplane.ErrStreamNotPermitted) {
		t.Fatalf("a port the workspace does not permit answered %v", err)
	}

	// A GOLDEN BUILD IS NO WORKSPACE: the kind is a promise about what it reaches, and a
	// workspace terminal reaches only a running workspace's compute.
	_, err = s.wire.OpenNodeStream(t.Context(), compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceTerminal, Compute: golden.BuilderCompute,
	})
	if !errors.Is(err, nodeplane.ErrStreamNotFound) {
		t.Fatalf("a compute that is no running workspace answered %v", err)
	}

	// THE STREAM IS STILL THE GUEST'S after the refusals beside it.
	go func() { _, _ = stream.Write([]byte("pwd\n")) }() //nolint:errcheck // the read is what is checked

	back = make([]byte, len("pwd\n"))
	if _, err := io.ReadFull(stream, back); err != nil || string(back) != "pwd\n" {
		t.Fatalf("after two refusals the terminal answered %q, %v", back, err)
	}
}
