package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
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

// HomeRenewer is a HomeAttacher whose homes' credentials lapse, renewed on a running
// compute by a deliver (an EFS home's hour, #1177): given the compute's home again, from
// the same store and for the same owner, it answers the attachment the guest's mount is
// carried by, made again when this process holds none (a node restarted under a running
// guest). Any error is could-not-tell, and the deliver is asked again.
type HomeRenewer interface {
	Renew(ctx context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment, error)
}

// HomeProber is an attacher that proves this node reaches its homes' store (#1184): a
// tunnel made under the home's credential to every mount target it names, each asked an
// NFS NULL call, and each target's outcome answered from nodeapi's closed set, in the
// home's order. Nothing is attached and no listener is made. Any error is the whole probe's
// refusal, as a home on another file system than this node's.
type HomeProber interface {
	Probe(ctx context.Context, home agentauth.EFSHome) ([]nodeapi.HomeProbeTarget, error)
}

// homesProbe answers the plane's probe of this node's EFS homes with each mount target's
// outcome, refusing a probe that is not whole, a node that attaches no EFS home, and an
// answer that is not one outcome for each target the probe named.
func (r *Runner) homesProbe(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	if cmd.HomeProbe == nil {
		return errors.New("the probe names nothing to probe")
	}

	if err := cmd.HomeProbe.Check(); err != nil {
		return fmt.Errorf("the probe is refused: %w", err)
	}

	prober, ok := r.homes[config.HomesEFS].(HomeProber)
	if !ok {
		return fmt.Errorf("%w: an EFS home", errNoHomes)
	}

	home, err := efsHomeOf(*cmd.HomeProbe.EFS)
	if err != nil {
		return fmt.Errorf("the probe is refused: %w", err)
	}

	got, err := prober.Probe(ctx, home)
	if err != nil {
		return fmt.Errorf("probe the EFS homes' mount targets: %w", err)
	}

	if err := nodeapi.CheckProbes(cmd.HomeProbe.EFS.MountTargets, got); err != nil {
		return err
	}

	out.Probes = got

	return nil
}

// HomeAttachment is a home attached for one compute.
type HomeAttachment struct {
	// Guest is the document the guest's receiver mounts, the key in it.
	Guest agentauth.GuestHome
	// Storage is the network the guest reaches its home on, which its egress is given:
	// none for an nfs home, which the guest reaches on its own gateway.
	Storage []netip.Prefix
	// Tunnel carries an nfs home from the guest's gateway to its store, and is required
	// for one and refused for any other kind.
	Tunnel provider.HomeTunnel
	// Made says the attach made Tunnel, where the attacher held none for the compute: one
	// a renewal made and its backend then refused to serve carries nothing, and is let go.
	Made bool
	// Commit, when a renewal stages one, gives the tunnel the renewal's credential and mount
	// targets: called only once the backend served the home, so a renewal it refused changes
	// nothing the guest's home runs through.
	Commit func() error
	// Release, with Made, lets go of the tunnel this attach made and no other: a renewal
	// that fails after making one calls it, never a Detach that would close whatever the
	// compute's tunnel is by then.
	Release func() error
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

	if err := att.reachable(); err != nil {
		return HomeAttachment{}, err
	}

	return att, nil
}

// reachable refuses an attachment its guest could not reach: a home on the storage
// network names one and no tunnel, and an nfs home a tunnel and no storage network, since
// its guest reaches nothing but its gateway for it.
func (a HomeAttachment) reachable() error {
	if a.Guest.Kind == agentauth.HomeKindNFS {
		if a.Tunnel == nil || len(a.Storage) > 0 {
			return errors.New("the owner's nfs home is carried by no tunnel, or names a storage network its guest " +
				"never reaches")
		}

		return nil
	}

	switch {
	case a.Tunnel != nil:
		return errors.New("the owner's home is a kind no tunnel carries, and names one")
	case len(a.Storage) == 0:
		return errors.New("the owner's home names no storage network its guest could reach")
	}

	return nil
}

// renewHome gives a running compute its home's renewed credential (#1177), and has the
// backend serve the tunnel that carries it, which after this process restarted is a new
// one: only a home this node recorded giving compute, of the same backend and owner, at
// the store its attacher says now, never one held for an operator.
func (r *Runner) renewHome(ctx context.Context, compute, name, workspaceID string, req agentauth.HomeRequest) (
	err error,
) {
	a, err := r.homeAttacher(req)
	if err != nil {
		return err
	}

	renewer, ok := a.(HomeRenewer)
	if !ok {
		return fmt.Errorf("a home on %s is never renewed", req.Backend)
	}

	if err := r.homeHeldForOperator(compute); err != nil {
		return err
	}

	rec, found, err := r.readHomeRecord(compute)

	switch {
	case err != nil:
		return fmt.Errorf("renew the owner's home: %w", err)
	case !found:
		return errors.New("renew the owner's home: this node never recorded giving it to the compute, so it " +
			"gives none now")
	case rec.Node != r.node:
		return errors.New("renew the owner's home: another node recorded giving it, so this one gives none")
	case rec.Given != "":
		r.rememberHeld(rec)

		return heldForOperator(rec)
	case rec.Backend != req.Backend || rec.Org != req.Owner.Org || rec.User != req.Owner.User:
		return errors.New("renew the owner's home: the compute was given another backend's or another owner's home")
	}

	where, err := a.Where(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("renew the owner's home: where its store is could not be told: %w", err)
	case where != rec.Where:
		return fmt.Errorf("renew the owner's home: it was given at %s, and its store is %s now: %w", rec.Where, where,
			errStoreMoved)
	}

	att, err := renewer.Renew(ctx, compute, req)
	if err != nil {
		return fmt.Errorf("renew the owner's home: %w", err)
	}

	// A TUNNEL THIS RENEWAL MADE IS LET GO ON ANY FAILURE AFTER: it was served nothing, or
	// its credential was refused, and kept it would refuse the next renewal's home as
	// another one's.
	defer func() {
		if err != nil && att.Made && att.Release != nil {
			err = errors.Join(err, att.Release())
		}
	}()

	if att.Where != where {
		return fmt.Errorf("renew the owner's home: it was renewed at %s, and the record says %s: %w", att.Where, where,
			errStoreMoved)
	}

	if err := att.reachable(); err != nil {
		return err
	}

	if att.Tunnel == nil {
		return nil
	}

	server, err := capability[provider.WorkspaceHomeServer](r.provider, "serve a workspace's home")
	if err != nil {
		return err
	}

	if err := server.ServeWorkspaceHome(ctx, name, workspaceID, att.Guest, att.Tunnel); err != nil {
		return err
	}

	if att.Commit != nil {
		if err := att.Commit(); err != nil {
			return fmt.Errorf("renew the owner's home: %w", err)
		}
	}

	return nil
}
