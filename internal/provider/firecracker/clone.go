package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// A new workspace's clone of its repository (#1150): the host asks for it with one
// metadata key the guest's agent reads once its checkout is mounted, before anything of
// the owner's runs, and the guest's status service says what became of it.
var _ provider.CloneReporter = (*Provider)(nil)

// checkoutCloneKey is the metadata key that asks the guest to clone, written before the
// guest is told its checkout (checkout-bytes): the agent reads it only after the mount,
// so its absence then is final.
const checkoutCloneKey = "checkout-clone"

// cloneStatusBound bounds one ask of the guest's status service: the connection, its
// handshake and the one line each way. Short, since a node answers its commands one at a
// time and an ask the guest leaves unanswered holds up the next.
const cloneStatusBound = 5 * time.Second

// errCloneUnasked is a create's clone whose request could not be put in its guest's
// metadata, or recorded asked: whether the guest will read it cannot be told, so a launch
// leaves its fork running, held at its checkout, and is asked again (attachCheckout),
// never ended as one that started nothing over a write the VMM did not answer.
var errCloneUnasked = errors.New("the guest's clone could not be asked for")

// clonesCheckout reports whether the fork's proof says its guest clones a new workspace's
// repository when asked.
func (u *uniqueRecord) clonesCheckout() bool {
	return u != nil && guesthold.ClonesCheckout(u.Barrier)
}

// askCloneLocked writes the clone's request into the guest's metadata and records it
// asked, under the lease's lock, for a fork recorded proved unique and released, of the
// workspace's own repository by the host's record, never the command's word. It asks
// only before the checkout is marked attached, the moment before the guest is told its
// checkout: once it may have been told, it may have passed the stage that reads the key,
// and a key written then would be read by nothing, so it is not asked at all (NotAsked).
// A guest whose golden predates the clone is asked nothing (GoldenPredates).
func (p *Provider) askCloneLocked(ctx context.Context, j jail, res *resources, clone provider.CheckoutClone) error {
	// ASKED ALREADY, by a launch whose answer was lost: the key the guest may be reading
	// is never written again. NOR ONCE MARKED, nor of a guest that clones nothing.
	if res.CloneAsked || res.CheckoutMarked || !res.Unique.clonesCheckout() || res.Workspace == nil ||
		res.Workspace.Repository == "" {
		return nil
	}

	doc, err := guestclone.Request{Repository: res.Workspace.Repository, Ref: clone.Ref}.Encode()
	if err != nil {
		return fmt.Errorf("firecracker: the clone of %s: %w: %w", j.id, errCloneUnasked, err)
	}

	if err := p.mergeMetadataLocked(ctx, j, checkoutCloneKey, doc, "checkout's clone"); err != nil {
		return fmt.Errorf("%w: %w", errCloneUnasked, err)
	}

	res.CloneAsked = true

	if err := p.writeResources(j, *res); err != nil {
		return fmt.Errorf("%w: %w", errCloneUnasked, err)
	}

	return nil
}

// CloneOutcome says what became of instance's clone, as its guest's status service says,
// for the named workspace's fork, proved unique and released. Its connection is made
// under the lease's lock, to the VMM the record describes, and the exchange with the
// lock let go, so a guest slow to answer holds up no teardown.
func (p *Provider) CloneOutcome(ctx context.Context, instance, workspace string) (provider.CloneOutcome, error) {
	conn, res, out, done, err := p.cloneConn(ctx, instance, workspace)
	if err != nil || done {
		return out, err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, cloneStatusBound)
	defer cancel()

	var stream io.ReadWriteCloser = conn

	if p.cloneDialer == nil {
		if stream, err = handshakeVsock(ctx, conn.(net.Conn), res.UID, guestclone.Port); err != nil {
			return provider.CloneOutcome{}, fmt.Errorf("firecracker: reach %s's clone status: %w", instance, err)
		}
	}

	o, err := guestclone.Status(ctx, stream)
	if err != nil {
		// THE GUEST'S ANSWER IS NEVER QUOTED: could-not-tell, which is a clone pending.
		return provider.CloneOutcome{}, fmt.Errorf("firecracker: %s's clone status: %w", instance,
			guestclone.ErrUnanswered)
	}

	return provider.CloneOutcome{Outcome: o}, nil
}

// cloneConn judges instance's record under the lease's lock and, when its guest is to be
// asked, connects to its VMM's vsock socket. done is an answer the record alone gives.
func (p *Provider) cloneConn(ctx context.Context, instance, workspace string) (
	io.ReadWriteCloser, resources, provider.CloneOutcome, bool, error,
) {
	unlock, err := p.lockLease(ctx, instance)
	if err != nil {
		return nil, resources{}, provider.CloneOutcome{}, false, err
	}
	defer unlock()

	j, res, _, err := p.workspaceJail(instance)
	if err != nil {
		return nil, resources{}, provider.CloneOutcome{}, false, err
	}

	switch {
	case res.Browser != "":
		return nil, resources{}, provider.CloneOutcome{}, false, fmt.Errorf("firecracker: %w: %s is a browser "+
			"session's microVM, which clones nothing", provider.ErrNotWorkspace, instance)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return nil, resources{}, provider.CloneOutcome{}, false, fmt.Errorf("firecracker: %s is not recorded as "+
			"workspace %s's microVM: %w", instance, bounded(workspace), errNotThisWorkspace)
	case !res.Unique.proved() || !res.Released:
		return nil, resources{}, provider.CloneOutcome{}, false, fmt.Errorf("firecracker: %w: %s is not yet "+
			"recorded proved unique and released", provider.ErrWorkspaceNotRunning, instance)
	case !res.Unique.clonesCheckout():
		return nil, res, provider.CloneOutcome{GoldenPredates: true}, true, nil
	case !res.CloneAsked:
		return nil, res, provider.CloneOutcome{NotAsked: true}, true, nil
	}

	if p.cloneDialer != nil {
		stream, err := p.cloneDialer(ctx, instance)

		return stream, res, provider.CloneOutcome{}, false, err
	}

	dial, cancel := context.WithTimeout(ctx, cloneStatusBound)
	defer cancel()

	var d net.Dialer

	conn, err := d.DialContext(dial, "unix", j.vsockPath())
	if err != nil {
		return nil, resources{}, provider.CloneOutcome{}, false, fmt.Errorf("firecracker: reach %s's vsock: %w",
			instance, err)
	}

	return conn, res, provider.CloneOutcome{}, false, nil
}

// errCloneStatusPort refuses a relayed stream to the clone's status service, which only
// the provider reaches.
var errCloneStatusPort = errors.New("the clone's status service, which no stream reaches")
