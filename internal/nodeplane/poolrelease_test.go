package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
)

// releasedPoolRegistrar refuses every registration as the ledger refuses one under a pool
// order whose host is sealed, released or gone.
type releasedPoolRegistrar struct {
	countingRegistrar
}

func (releasedPoolRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1's pool order is sealed", alloc.ErrPoolHostReleased)
}

// A NODE WHOSE POOL HOST WAS RELEASED IS REFUSED FOR GOOD (ADR-030): nothing on it can
// resolve the refusal, so it is ErrRefused, which stops the node, rather than an outage
// it would retry forever.
func TestARegistrationUnderAReleasedPoolHostIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(releasedPoolRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrPoolHostReleased) {
		t.Fatalf("a registration under a released pool host was answered %v, want ErrRefused", err)
	}
}

// heldWorkspacesRegistrar refuses every registration as the ledger refuses a node below
// the wire that knows workspaces on a host holding any.
type heldWorkspacesRegistrar struct {
	countingRegistrar
}

func (heldWorkspacesRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1 registers below the workspaces wire", alloc.ErrWorkspacesHeld)
}

// A NODE THAT DOES NOT KNOW WORKSPACES, ON A HOST HOLDING ANY, IS REFUSED FOR GOOD (#1070):
// it is ErrRefused, which stops the node before it recovers a workspace's VMM as an
// orphan, rather than an outage it would retry forever.
func TestARegistrationThatWouldSweepWorkspacesIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(heldWorkspacesRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrWorkspacesHeld) {
		t.Fatalf("a registration that would sweep workspaces was answered %v, want ErrRefused", err)
	}
}
