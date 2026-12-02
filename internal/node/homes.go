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
	// Where says where this attacher's homes are, by the store's own identity (a
	// cluster's fsid, a volume, a group), recorded with each attachment: a detach under
	// another answer, or none, is could-not-tell.
	Where(ctx context.Context) (string, error)
}

// HomeAttachment is a home attached for one compute.
type HomeAttachment struct {
	// Guest is the document the guest's receiver mounts, the key in it.
	Guest agentauth.GuestHome
	// Storage is the network the guest reaches its home on, which its egress is given.
	Storage []netip.Prefix
	// Where is where the attacher gave it, in Where's terms: a home given anywhere but
	// where the record says is not delivered.
	Where string
}

// WithHomes gives this node the home backends it provisions, by kind, and the
// directory it records each compute's home in (under node.state_dir), which outlives
// the backends: a node given none attaches no home, and a start carrying one is
// refused, but a record left from before is still let go of, or refused could-not-tell.
func WithHomes(homes map[string]HomeAttacher, records string) Option {
	return func(r *Runner) { r.homes, r.homeRecords = maps.Clone(homes), records }
}

// HomeBackends are the kinds of home this node provisions, sorted: what its
// registration says.
func (r *Runner) HomeBackends() []string {
	return slices.Sorted(maps.Keys(r.homes))
}

// errNoHomes is a home asked of a node that provisions none on its backend.
var errNoHomes = errors.New("this node provisions no home on that backend")

// errStoreMoved is a home given while its store moved, or given somewhere other than its
// record names: a key may live where no record says, so nothing is released by the record
// and the start is could-not-tell, for an operator.
var errStoreMoved = errors.New("the home's store moved while it was given")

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

	where, err := a.Where(ctx)
	if err != nil {
		return HomeAttachment{}, fmt.Errorf("attach the owner's home: where its store is could not be told: %w", err)
	}

	// RECORDED BEFORE ANYTHING IS GIVEN, so whatever the attach does is let go of by
	// what this record names, whatever a later destroy carries.
	if err := r.recordHome(compute, req, where); err != nil {
		return HomeAttachment{}, fmt.Errorf("attach the owner's home: %w", err)
	}

	att, err := a.Attach(ctx, compute, req)
	if err != nil {
		return HomeAttachment{}, fmt.Errorf("attach the owner's home: %w", err)
	}

	// STILL THE STORE THE RECORD NAMES, by what the home itself says and by the store's
	// answer after: one whose configuration moved while the home was given may have given
	// it elsewhere, and its guest is given nothing; the record stays.
	if att.Where != where {
		// WRITTEN DOWN WHERE IT WAS GIVEN, durably, so no release by the record proves its
		// key absent at the place the record names and forgets the one it was given at; and
		// held in this process first, so a write that fails forgets nothing either.
		marked := homeRecord{Compute: compute, Node: r.node, Backend: req.Backend, Org: req.Owner.Org,
			User: req.Owner.User, Where: where, Given: att.Where}
		r.givenElsewhere.Store(compute, marked)

		given := r.markHomeGiven(marked)

		return HomeAttachment{}, errors.Join(fmt.Errorf("attach the owner's home: it was given at %s, and the record "+
			"says %s, so it is not delivered: %w", att.Where, where, errStoreMoved), given)
	}

	if after, err := a.Where(ctx); err != nil || after != where {
		return HomeAttachment{}, fmt.Errorf("attach the owner's home: where its store is changed or could not be told "+
			"while it was given, so it is not delivered: %w", errors.Join(err, errStoreMoved))
	}

	if err := att.Guest.Validate(); err != nil {
		return HomeAttachment{}, fmt.Errorf("the owner's home is not one a guest mounts: %w", err)
	}

	if len(att.Storage) == 0 {
		return HomeAttachment{}, errors.New("the owner's home names no storage network its guest could reach")
	}

	return att, nil
}
