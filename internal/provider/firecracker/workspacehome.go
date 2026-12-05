package firecracker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// A running workspace's nfs home is served here; this fails the build if it stops.
var _ provider.WorkspaceHomeServer = (*Provider)(nil)

// A WORKSPACE'S HOME REACHES ITS GUEST HERE (#513, ADR-017): its owner's credential home,
// whose document carries the key that mounts it, pushed to the guest's root receiver over
// the jail's vsock, never its metadata, only once the fork is recorded proved unique and
// released, and before the guest is told its checkout. The receiver mounts it and answers
// whether it did, so a workspace whose home is configured never starts without it.

// homeMetadataKey is the guest's metadata key that says a home comes, its kind: written by
// the restore, which names no credential, so the guest's agent knows to wait for its
// home's mount before it starts the agent, and to start none without it.
const homeMetadataKey = "home"

// homePersistMetadataKey is the guest's metadata key naming the directories its home
// persists (#1339), a JSON array of paths under the workspace account's ~, written beside
// homeMetadataKey and only with it.
const homePersistMetadataKey = "home-persist"

// errHomeUnanswered is a push whose receiver did not answer, or did not mount the home:
// whether the guest has it cannot be told, so a launch leaves its fork running, unmarked
// and held at its checkout, and is asked again, as errSecretsUnanswered does.
var errHomeUnanswered = errors.New("the guest's receiver did not mount the workspace's home")

// errHomeUnsupported is a fork whose proof says its receiver mounts no home: its golden
// was captured from a guest image that predates homes, and asking again changes nothing,
// so the fork is ended and the golden must be built again.
var errHomeUnsupported = errors.New("its golden's guest mounts no home; build the golden again from a guest " +
	"image of this billet or later")

// pushHomeLocked hands home to the receiver in j's guest, whose resources res were read
// under the lease's lock the caller holds, only when j is the named workspace's fork,
// proved unique and released (#938): the record is the host's own, never the command's
// word. A guest whose proof says its receiver mounts none is errHomeUnsupported, before
// anything is pushed.
//
// THE RECEIVER'S ANSWER IS ITS GUEST'S WORD: mounted is done, and anything else, a guest
// that does not answer among it, is errHomeUnanswered, could-not-tell.
func (p *Provider) pushHomeLocked(ctx context.Context, j jail, res resources, workspace string,
	home agentauth.GuestHome,
) error {
	document, err := home.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}
	defer clear(document)

	switch {
	case res.Workspace == nil || res.Browser != "":
		return fmt.Errorf("firecracker: %s is not a workspace's microVM, and only a workspace is given a home", j.id)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return fmt.Errorf("firecracker: %s is not recorded as workspace %s's microVM, so it is given no home", j.id,
			bounded(workspace))
	case !res.Unique.proved() || !res.Released:
		return fmt.Errorf("firecracker: %s was never recorded proved unique and released, so it is given no home",
			j.id)
	case !res.Unique.receivesHome():
		return fmt.Errorf("firecracker: %s: %w", j.id, errHomeUnsupported)
	}

	ctx, cancel := context.WithTimeout(ctx, secretsPushBound)
	defer cancel()

	stream, err := p.dialReceiver(ctx, j, res)
	if err != nil {
		return fmt.Errorf("%w: %w", errHomeUnanswered, err)
	}
	defer stream.Close()

	answer, err := guestsecrets.PushHome(ctx, stream, document)
	if err != nil {
		return fmt.Errorf("firecracker: hand %s its home: %w: %w", j.id, errHomeUnanswered, err)
	}

	// THE REASON IS ONE OF A CLOSED SET, the guest's word, never anything it wrote. A home
	// the guest's own rules refuse, or one it says it mounts none of, is its golden's billet
	// older than this one's, and asking again changes nothing; a mount that failed may
	// succeed when asked again.
	switch {
	case answer.Outcome == guestsecrets.Mounted:
		return nil
	case answer.Reason == guestsecrets.HomeReasonRules || answer.Reason == guestsecrets.HomeReasonUnsupported:
		return fmt.Errorf("firecracker: %s's receiver refused its home (%s): %w", j.id, answer.Reason,
			errHomeUnsupported)
	default:
		return fmt.Errorf("firecracker: %s's receiver did not mount its home (%s): %w", j.id, answer.Reason,
			errHomeUnanswered)
	}
}

// mountedHomeOf is home's identity as a jail records it mounted: its kind and where it is,
// never its key, and for an nfs home what it reaches, never the gateway it is served on.
func mountedHomeOf(home agentauth.GuestHome) string {
	switch {
	case home.Ceph != nil:
		return strings.Join([]string{home.Kind, home.Ceph.FSID, home.Ceph.FS, home.Ceph.Path, home.Ceph.Entity}, " ")
	case home.NFS != nil:
		return strings.Join([]string{home.Kind, home.NFS.FileSystem, home.NFS.AccessPoint,
			strconv.FormatInt(home.NFS.UID, 10)}, " ")
	default:
		return home.Kind
	}
}

// ServeWorkspaceHome serves a running workspace's nfs home under the lease's lock, as its
// launch's delivery stage does (serveHomeLocked): again after this node's process
// restarted under a guest whose mount outlived its tunnel.
func (p *Provider) ServeWorkspaceHome(ctx context.Context, id, workspace string, home agentauth.GuestHome,
	t provider.HomeTunnel,
) error {
	return p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		// THE HOME ITS GUEST WAS RECORDED TO MOUNT, and none other: a tunnel to another
		// access point or uid would be carried to the mount the guest already holds.
		if home.Kind != agentauth.HomeKindNFS || res.MountedHome != mountedHomeOf(home) {
			return fmt.Errorf("firecracker: %s's guest was never recorded to mount this nfs home, so it is not served",
				j.id)
		}

		// ITS VMM RUNS, IN THE NAMESPACE THIS PROCESS HOLDS FOR IT, proved by its pid before
		// and after the open: a renewal for a guest that is gone is no renewal. A HANDLE
		// PROVED ANOTHER NAMESPACE THAN THE VMM'S IS LET GO here, under the lease's lock, so
		// the next recovery serves the VMM's own rather than find the stale one still
		// answering its DHCP; the home's tunnel is served again there.
		if err := p.vmmInHeldNamespace(j); err != nil {
			if errors.Is(err, errOtherNamespace) {
				p.dropStaleWorkspace(j.id)
			}

			return fmt.Errorf("firecracker: %w: %s: %w", errHomeUnanswered, j.id, err)
		}

		_, err = p.serveHomeLocked(ctx, j, res, workspace, home, t)

		return err
	})
}

// dropStaleWorkspace lets go of the namespace handle held for instance once it is proved
// not its VMM's, and the home's listener this process made in it: the tunnel's accept
// ends with it, and with that what the listener admitted, even when no recovery serves
// the VMM's own namespace after. Called under the lease's lock.
func (p *Provider) dropStaleWorkspace(instance string) {
	if w := p.workspaces.get(instance); w != nil {
		w.ready.Store(false)

		w.homeMu.Lock()
		if w.homeListener != nil {
			_ = w.homeListener.Close()
		}

		w.homeTunnel, w.homeListener = nil, nil
		w.homeMu.Unlock()
	}

	p.workspaces.drop(instance)
}

// vmmInHeldNamespace says j's VMM is running in the namespace this process holds for it.
func (p *Provider) vmmInHeldNamespace(j jail) error {
	w := p.workspaces.get(j.id)
	if w == nil {
		return errors.New("this process holds no namespace for it")
	}

	ns, err := p.namespaceOfVMM(j)
	if err != nil {
		return err
	}
	defer ns.Close()

	return sameNamespace(ns, w.ns)
}

// serveHomeLocked hands t a listener on the guest's gateway, port 2049, made inside its
// workspace's namespace and bound to its tap, under the lease's lock the caller holds,
// and answers home naming that gateway as its server: only for the named workspace's
// fork, proved unique and released, whose record says it mounts an nfs home, in a
// namespace this process holds and has marked ready. A tunnel already served is answered
// again with nothing made.
//
// THE TUNNEL OWNS THE LISTENER AND OUTLIVES THE CALL: it is served without the caller's
// cancellation, and stops only when its attacher closes it, which is the home's
// revocation on this node.
func (p *Provider) serveHomeLocked(ctx context.Context, j jail, res resources, workspace string,
	home agentauth.GuestHome, t provider.HomeTunnel,
) (agentauth.GuestHome, error) {
	switch {
	case t == nil:
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %s's nfs home is carried by no tunnel", j.id)
	case res.Workspace == nil || res.Browser != "":
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %s is not a workspace's microVM, and only a workspace "+
			"is served a home", j.id)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %s is not recorded as workspace %s's microVM, so it "+
			"is served no home", j.id, bounded(workspace))
	case !res.Unique.proved() || !res.Released:
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %s was never recorded proved unique and released, "+
			"so it is served no home", j.id)
	case !res.Workspace.Home:
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %s's namespace was made admitting no home, so none "+
			"is served", j.id)
	}

	n, err := res.Workspace.parse()
	if err != nil {
		return agentauth.GuestHome{}, err
	}

	w := p.workspaces.get(j.id)
	if w == nil {
		return agentauth.GuestHome{}, fmt.Errorf("firecracker: %w: %s's namespace is not held by this process",
			errHomeUnanswered, j.id)
	}

	// ONE HELD AND NOT MARKED READY (a launch whose unwind could not stop its VMM, #1070) IS
	// SERVED ONCE PROVED THE VMM'S, as a preview's dial proves it, and let go once proved
	// another's: otherwise nothing in this process would ever serve it, since a recovery
	// passes over a handle still answering its DHCP.
	if !w.ready.Load() {
		if err := p.vmmInHeldNamespace(j); err != nil {
			if errors.Is(err, errOtherNamespace) {
				p.dropStaleWorkspace(j.id)
			}

			return agentauth.GuestHome{}, fmt.Errorf("firecracker: %w: %s's namespace is not proved its VMM's: %w",
				errHomeUnanswered, j.id, err)
		}
	}

	gateway := n.lease.Gateway.Addr()

	w.homeMu.Lock()
	defer w.homeMu.Unlock()

	// SERVED AGAIN UNLESS THIS TUNNEL STILL CARRIES THE LISTENER IT WAS HANDED: one closed
	// under it, or replaced, serves nothing, and its port is free to bind.
	if w.homeTunnel != t || !t.Carrying(w.homeListener) {
		ln, err := w.ns.ListenHome(ctx, res.Tap, gateway)
		if err != nil {
			return agentauth.GuestHome{}, fmt.Errorf("firecracker: %w: %s: %w", errHomeUnanswered, j.id, err)
		}

		// TAKEN BEFORE IT IS RECORDED SERVED: a tunnel closed meanwhile (its home let go)
		// carries nothing, and is not taken for one that does.
		if err := t.Carry(context.WithoutCancel(ctx), ln); err != nil {
			return agentauth.GuestHome{}, fmt.Errorf("firecracker: %w: %s: its tunnel would not carry the home: %w",
				errHomeUnanswered, j.id, err)
		}

		w.homeTunnel, w.homeListener = t, ln
	}

	if home.NFS != nil {
		nfs := *home.NFS
		nfs.Server = gateway
		home.NFS = &nfs
	}

	return home, nil
}
