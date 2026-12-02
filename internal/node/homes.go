package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/junioryono/billet/internal/agentauth"
)

// A WORKSPACE OWNER'S HOME (#513, ADR-017). A start carries its owner by GitHub's ids
// and the backend the home lives on; this node attaches it, which provisions a key for
// the compute alone, and the provider pushes it to the guest's receiver to mount. A
// destroy names the home again, and once the VMM is proved gone the compute's key is
// revoked, which never touches the owner's other workspaces.

// HomeAttacher attaches an owner's home on one backend for one compute. internal/app
// builds it, since the backend's client is a store this package does not import.
type HomeAttacher interface {
	// Attach provisions the owner's home and what compute's guest mounts it with, and
	// answers the guest's document and the storage network the guest must reach. Any
	// error is could-not-tell, and the start is asked again.
	Attach(ctx context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment, error)
	// Detach ends what compute was given to its owner's home, once its VMM is proved
	// gone: nil only on proof it is ended, or was never given.
	Detach(ctx context.Context, compute string, req agentauth.HomeRequest) error
}

// HomeAttachment is a home attached for one compute.
type HomeAttachment struct {
	// Guest is the document the guest's receiver mounts, the key in it.
	Guest agentauth.GuestHome
	// Storage is the network the guest reaches its home on, which its egress is given.
	Storage []netip.Prefix
}

// WithHomes gives this node the home backends it provisions, by kind. A node given
// none attaches no home, and a start carrying one is refused.
func WithHomes(homes map[string]HomeAttacher) Option {
	return func(r *Runner) { r.homes = maps.Clone(homes) }
}

// HomeBackends are the kinds of home this node provisions, sorted: what its
// registration says.
func (r *Runner) HomeBackends() []string {
	return slices.Sorted(maps.Keys(r.homes))
}

// errNoHomes is a home asked of a node that provisions none on its backend.
var errNoHomes = errors.New("this node provisions no home on that backend")

// homeAttacher is this node's attacher for req's backend.
func (r *Runner) homeAttacher(req agentauth.HomeRequest) (HomeAttacher, error) {
	a, ok := r.homes[req.Backend]
	if !ok || a == nil {
		return nil, fmt.Errorf("%w: a home on %s", errNoHomes, req.Backend)
	}

	return a, nil
}

// attachHome attaches req for compute, refusing an attachment whose guest's document
// is not whole or whose storage network is none: a guest that could not reach its home
// would wait on a mount that never answers.
func (r *Runner) attachHome(ctx context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment, error) {
	a, err := r.homeAttacher(req)
	if err != nil {
		return HomeAttachment{}, err
	}

	att, err := a.Attach(ctx, compute, req)
	if err != nil {
		return HomeAttachment{}, fmt.Errorf("attach the owner's home: %w", err)
	}

	if err := att.Guest.Validate(); err != nil {
		return HomeAttachment{}, fmt.Errorf("the owner's home is not one a guest mounts: %w", err)
	}

	if len(att.Storage) == 0 {
		return HomeAttachment{}, errors.New("the owner's home names no storage network its guest could reach")
	}

	return att, nil
}
