package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
)

var _ provider.WorkspaceHost = (*Provider)(nil)

// A WORKSPACE IS A RESTORE OF A GOLDEN WITH A CHECKOUT OF ITS OWN (ADR-017, #976): a
// fork in a network namespace of its own (#510), and a volume in the site's Ceph cache
// pool, named for the workspace, that no golden ever saw. The volume is attached after
// the restore by replacing cache slot 0, whose placeholder every golden declares, and
// the guest mounts it only once the host has said so (checkout-bytes) and the device
// has that size, which the empty placeholder never has. Measured on ubuntu-01
// (Firecracker v1.16.1, 2026-11-30): the restored guest saw the replaced slot's new
// capacity with no rescan and mounted it within about a second.

// checkoutSlot is the cache slot a workspace's checkout replaces: /dev/vdb in the
// guest, which is what the agent waits on.
const checkoutSlot = 0

// checkoutBytesKey is the metadata key that tells the guest its checkout is attached,
// and how large it is. Written only after the slot holds the volume.
const checkoutBytesKey = "checkout-bytes"

// workspaceVolumePrefix begins a workspace volume's name: the store's
// ceph.WorkspaceVolumePrefix and the control plane's workspace.VolumeName, spelled here
// because a provider imports neither; a test on each side pins the spelling.
const workspaceVolumePrefix = "workspace-"

// WorkspaceVolumes is a root disk whose store keeps workspaces' checkout volumes: a
// volume created on its first use, mapped on one host at a time, and discarded through
// the store's trash. A disk without it runs no workspace.
type WorkspaceVolumes interface {
	// ClaimWorkspaceVolume makes the volume deployment's, creating it at sizeBytes if
	// it does not exist, and refuses one another deployment holds. It maps nothing.
	ClaimWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) error
	// MapWorkspaceVolume answers the host device deployment's volume is mapped at here,
	// mapping it, and refuses one another host or client has open.
	MapWorkspaceVolume(ctx context.Context, name, deployment string) (string, error)
	// UnmapWorkspaceVolume lets go of every mapping of deployment's volume on this
	// host, keeping the volume, and answers nil only once none is left.
	UnmapWorkspaceVolume(ctx context.Context, name, deployment string) error
	// DiscardWorkspaceVolume removes deployment's volume, which nothing may have
	// open; one already gone is success.
	DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error
	// MarkWorkspaceVolumeAttached records on deployment's volume that its guest is
	// about to be told it, and WorkspaceVolumeAttached whether it ever was: false only
	// for one never marked or proved absent, an error for anything unread.
	MarkWorkspaceVolumeAttached(ctx context.Context, name, deployment string) error
	WorkspaceVolumeAttached(ctx context.Context, name, deployment string) (bool, error)
}

// workspaceVolumes is this provider's disk as WorkspaceVolumes, or why it cannot be.
func (p *Provider) workspaceVolumes() (WorkspaceVolumes, error) {
	volumes, ok := p.disk.(WorkspaceVolumes)
	if !ok {
		return nil, fmt.Errorf("%w: this node's root disk keeps no workspace volumes",
			provider.ErrWorkspaceNotReady)
	}

	return volumes, nil
}

// WorkspaceReady is nil when this node can start a workspace now: a range for its
// veths, an egress host that can apply its list, the routes and the host's rules
// around every workspace proved in force, a root disk that restores goldens and one
// that keeps checkout volumes. Anything missing or unproved refuses every launch
// (ADR-017).
func (p *Provider) WorkspaceReady(ctx context.Context) error {
	if !p.pool.IsValid() {
		return fmt.Errorf("%w: this node has no node.firecracker.workspace_network to give a workspace's veth "+
			"an address in", provider.ErrWorkspaceNotReady)
	}

	if err := p.EgressReady(); err != nil {
		return fmt.Errorf("%w: a workspace's allowlist cannot be applied: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return fmt.Errorf("%w: the host's rules around workspaces are not in force: %w",
			provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.goldens(); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.workspaceVolumes(); err != nil {
		return err
	}

	return nil
}

// checkWorkspaceLaunch refuses a launch that is not a workspace's with its own
// checkout, before anything is asked of the host.
func checkWorkspaceLaunch(spec provider.Spec) error {
	switch {
	case spec.Workload != provider.WorkloadWorkspace:
		return fmt.Errorf("firecracker: %s asks LaunchWorkspace to run a %s", spec.Name, spec.Workload)
	case spec.Workspace == nil:
		return fmt.Errorf("firecracker: %s asks to run a workspace and names none", spec.Name)
	case !isWorkspaceID(spec.Workspace.WorkspaceID):
		return fmt.Errorf("firecracker: %s names workspace %s, which is not a workspace's id", spec.Name,
			bounded(spec.Workspace.WorkspaceID))
	case spec.Workspace.Volume != workspaceVolumePrefix+spec.Workspace.WorkspaceID:
		// THE VOLUME IS DERIVED FROM THE WORKSPACE, never taken as given: a command
		// naming another workspace's volume would attach its checkout to this one.
		return fmt.Errorf("firecracker: workspace %s names volume %s, and a workspace's checkout is %s%s",
			spec.Workspace.WorkspaceID, bounded(spec.Workspace.Volume), workspaceVolumePrefix,
			spec.Workspace.WorkspaceID)
	case spec.Workspace.Deliveries.Home != nil && spec.Workspace.Deliveries.Home.Kind == agentauth.HomeKindNFS:
		// AN NFS HOME IS REACHED ON THE GUEST'S OWN GATEWAY, carried by its tunnel, and by
		// nothing on the storage network (#1178).
		if spec.Workspace.Deliveries.HomeTunnel == nil || len(spec.Egress.Storage()) > 0 {
			return fmt.Errorf("firecracker: workspace %s carries an nfs home with no tunnel, or with a storage "+
				"network its guest never reaches", spec.Workspace.WorkspaceID)
		}
	case spec.Workspace.Deliveries.HomeTunnel != nil:
		return fmt.Errorf("firecracker: workspace %s carries a home tunnel and no nfs home", spec.Workspace.WorkspaceID)
	case spec.Workspace.Deliveries.Home != nil && len(spec.Egress.Storage()) == 0:
		// A HOME ITS GUEST COULD NOT REACH would be a receiver's mount that never answers:
		// the node gives a workspace with a home its storage network (#513).
		return fmt.Errorf("firecracker: workspace %s carries a home and its egress reaches no storage network",
			spec.Workspace.WorkspaceID)
	}

	return nil
}

// isWorkspaceID reports whether id has the shape the control plane gives one: 32
// lower-case hex characters, the same as a lease's.
func isWorkspaceID(id string) bool {
	if len(id) != 32 {
		return false
	}

	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// LaunchWorkspace restores the golden want names as spec's VMM, in a network namespace
// of its own, and attaches the workspace's checkout once the fork runs.
//
// ASKED AGAIN, IT FINISHES: a launch whose answer was lost, or whose attach failed after
// the restore, finds its fork by name and attaches what it has not, since the control
// plane asks again whenever an answer is lost.
//
// A FORK WITHOUT ITS CHECKOUT IS NOT A WORKSPACE, so one whose attach fails is ended,
// and the error says so only once the end is proved; a fork that could not be ended
// is left for the caller's could-not-tell. ONLY ON PROOF NOTHING OF THE GUEST'S CAN BE ON
// IT: its record, read under the same hold of the lease's lock as the teardown
// (destroyNeverAttached), saying its checkout was never attached. A fork whose checkout
// is attached, or whose record cannot be read, answers its error and is left running,
// since its guest may have written to it; whether this call restored it decides
// nothing, since a launch asked twice at once can restore in one and attach in the
// other.
func (p *Provider) LaunchWorkspace(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	if err := checkWorkspaceLaunch(spec); err != nil {
		return nil, err
	}

	if _, err := p.workspaceVolumes(); err != nil {
		return nil, err
	}

	// RESTORED AFRESH, ONCE, IN THIS CALL, when the fork found was ended on proof no guest
	// was ever given its checkout (#1070): answered as an error, the node would say
	// nothing started and the plane would destroy a workspace still being created.
	inst, err := p.launchWorkspaceOnce(ctx, spec, snapshot, want)
	if errors.Is(err, errEndedAfresh) && ctx.Err() == nil {
		p.log.Info("a workspace's fork was ended before any guest was given its checkout; restoring it afresh",
			"runner", spec.Name, "reason", err)

		inst, err = p.launchWorkspaceOnce(ctx, spec, snapshot, want)
		if errors.Is(err, errEndedAfresh) {
			return nil, fmt.Errorf("firecracker: %s was restored afresh and ended again: %w", spec.Name, err)
		}
	}

	return inst, err
}

// errEndedAfresh is a fork ended on proof no guest was ever given its checkout, which a
// launch restores afresh rather than answer.
var errEndedAfresh = errors.New("its fork was ended before any guest was given its checkout")

// launchWorkspaceOnce is one attempt of LaunchWorkspace, answering errEndedAfresh for a
// fork it ended on proof no guest was given its checkout.
func (p *Provider) launchWorkspaceOnce(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	inst, found, err := p.Find(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	// A VMM THE HOST RECORDED AS ANOTHER GUEST'S IS NOT THIS LAUNCH'S, to finish or to end
	// (#1001): read before anything is torn down, opened or attached, and refused, the
	// VMM left as it is.
	if found {
		if err := p.ownedByWorkspace(spec.Name, spec.Workspace.WorkspaceID); err != nil {
			return nil, err
		}
	}

	if !found {
		// THE RESTORE ATTACHES NOTHING: its VMM's slots are the golden's empty
		// placeholders, and the checkout replaces one below.
		// NOR IS IT HANDED A CREDENTIAL: it runs before the fork is proved unique, and its
		// metadata names what is delivered by kind alone (#1001); the token is pushed to its
		// receiver once the fork is recorded proved and released, below (#1191).
		restore := spec
		ws := *spec.Workspace
		ws.Volume = ""
		ws.Deliveries = ws.Deliveries.Withheld()
		restore.Workspace = &ws

		if inst, err = p.Restore(ctx, restore, snapshot, want); err != nil {
			return nil, err
		}
	} else if !inst.Running {
		// WHETHER A GUEST WAS EVER GIVEN ITS CHECKOUT, read before anything is torn down:
		// a read that fails tears nothing down, and the start is asked again, so a fork
		// a guest may have written to is never answered as one that started nothing.
		held, herr := p.CheckoutMayHoldData(ctx, spec.Workspace.Volume)
		if herr != nil {
			return nil, fmt.Errorf("firecracker: %s is not running, and whether a guest was given its checkout "+
				"cannot be told: %w", spec.Name, herr)
		}

		// A FORK THAT IS NOT EXECUTING IS TORN DOWN, ITS CHECKOUT KEPT, rather than asked
		// to launch for ever, but only on what its VMM answers under the teardown's own
		// hold of the lease's lock (destroyNotExecuting): Find's "not running" was read
		// without it, while a launch in another node process may have been between its
		// load and its resume. One running by then is finished like any other.
		err := p.destroyNotExecuting(context.WithoutCancel(ctx), spec.Name)

		switch {
		case errors.Is(err, errExecutingNow):
			inst = &Instance{ID: spec.Name, Name: spec.Name, Running: true}
		case err != nil:
			return nil, fmt.Errorf("firecracker: %s exists and is not running, and could not be torn down: %w",
				spec.Name, err)
		default:
			// A CHECKOUT NO GUEST WAS EVER GIVEN is restored afresh; one a guest may have
			// written to is answered, and the workspace goes to recovery.
			if !held {
				return nil, fmt.Errorf("firecracker: %s was not executing, and was torn down: %w", spec.Name,
					errEndedAfresh)
			}

			return nil, fmt.Errorf("firecracker: %s was not executing, and was torn down, its checkout kept",
				spec.Name)
		}
	}

	var (
		secrets            provider.SecretsOutcome
		tokenUnsupported   bool
		persistUnsupported bool
	)

	// A CLONE ONLY BESIDE A TOKEN (#1150): without one nothing proves the repository the
	// guest would fetch is the one the workspace was created for.
	clone := spec.Workspace.Clone
	if spec.Workspace.Deliveries.RepositoryToken == nil {
		clone = nil
	}

	if err := p.attachCheckout(ctx, spec.Name, spec.Workspace.Volume, spec.Workspace.WorkspaceID,
		spec.Workspace.Deliveries, clone, spec.Workspace.Fork, spec.Workspace.OwnerID,
		len(spec.Workspace.HomePersist) > 0, &secrets, &tokenUnsupported, &persistUnsupported); err != nil {
		// ANOTHER WORKSPACE'S VMM IS NOT THIS LAUNCH'S TO END: it is refused and left as it is.
		// NOR IS A FORK WHOSE SECRETS OR HOME WERE NOT ANSWERED (#1008, #513): released,
		// proved and held at its checkout, it is asked again, never ended and answered as one
		// that started nothing, which would end the workspace's create over a receiver's
		// hiccup. NOR ONE WHOSE CLONE COULD NOT BE ASKED FOR (#1150): its checkout is not yet
		// marked, and it is asked again, as one whose secrets were not answered is. NOR ONE
		// WHOSE TOKEN WAS NOT ANSWERED (#1191): its checkout is marked by then, and it is asked
		// again.
		if errors.Is(err, errNotThisWorkspace) || errors.Is(err, errSecretsUnanswered) ||
			errors.Is(err, errHomeUnanswered) || errors.Is(err, errCloneUnasked) || errors.Is(err, errViewUnattached) ||
			errors.Is(err, errTokenUnanswered) {
			return nil, err
		}

		unproved := errors.Is(err, errNeverReleased) || errors.Is(err, errNeverProved)

		if derr := p.destroyNeverAttached(context.WithoutCancel(ctx), spec.Name, unproved); derr != nil {
			return nil, errors.Join(err, fmt.Errorf("firecracker: %s may have its checkout attached, and "+
				"finishing its launch failed, so it is left running: %w", spec.Name, derr))
		}

		// A FORK NEVER RELEASED OR NEVER PROVED, ended on proof its checkout was never
		// attached, is restored afresh (#938, #1070).
		if unproved {
			return nil, fmt.Errorf("firecracker: %s was ended: %w: %w", spec.Name, err, errEndedAfresh)
		}

		return nil, fmt.Errorf("firecracker: %s was ended, because its checkout could not be attached: %w",
			spec.Name, err)
	}

	inst.Secrets, inst.TokenUnsupported, inst.HomePersistUnsupported = secrets, tokenUnsupported, persistUnsupported

	return inst, nil
}

// errNotThisWorkspace refuses to finish, or end, a VMM the host recorded as another
// workspace's.
var errNotThisWorkspace = errors.New("the microVM is recorded as another workspace's")

// ownedByWorkspace refuses a jail its own record names as another workspace's. Only a
// record that names one is judged: a jail with no record, or one whose restore has not
// yet recorded its workspace (claimResources writes the uid and tap first), is this
// launch's own half-made restore as far as anything here can tell, and is torn down and
// restored afresh as before. A job's jail is named by its lease, never a compute, so a
// workspace's launch cannot name one.
func (p *Provider) ownedByWorkspace(name, workspaceID string) error {
	j, err := p.jailOf(name)
	if err != nil {
		return err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return err
	}

	if res.Workspace != nil && res.Workspace.WorkspaceID != "" && res.Workspace.WorkspaceID != workspaceID {
		return fmt.Errorf("firecracker: %s is recorded as workspace %s's microVM, not %s: %w", name,
			bounded(res.Workspace.WorkspaceID), bounded(workspaceID), errNotThisWorkspace)
	}

	return nil
}

// errNeverReleased refuses to finish a fork whose release from its hold was never
// recorded.
var errNeverReleased = errors.New("its guest was never recorded released from its hold")

// errNeverProved refuses to give a checkout to a fork never recorded proved unique and
// released.
var errNeverProved = errors.New("its guest was never recorded proved unique and released")

// errAttachedSince refuses the end of a fork whose guest may have been told its checkout,
// by this launch or a concurrent one.
var errAttachedSince = errors.New("its guest may have been told its checkout, so it is left running")

// destroyNeverAttached ends a fork only while its record, read under the same hold of
// the lease's lock as the teardown, still says its checkout was never attached: a
// launch asked twice at once may attach in one while the other fails.
func (p *Provider) destroyNeverAttached(ctx context.Context, name string, unproved bool) error {
	return p.destroyGuarded(ctx, name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if res.CheckoutMarked {
			return errAttachedSince
		}

		// A BROWSER SESSION'S FORK IS NOT A WORKSPACE'S TO END (#1022).
		if res.Browser != "" {
			return errNotThisSession
		}

		// ENDED FOR ITS MISSING PROOF ONLY WHILE IT STILL LACKS ONE, read under the same
		// hold of the lease's lock: a launch beside this one may have ended that fork and
		// restored a proved, released one under the same name since (#1070).
		if unproved && res.Released && res.Unique.proved() {
			return errProvedSince
		}

		return nil
	})
}

// errProvedSince refuses to end, for a missing proof, a fork recorded proved and released
// since that was read.
var errProvedSince = errors.New("it was proved unique and released since, so it is not ended")

// errExecutingNow refuses the teardown of a fork whose VMM answers that it runs its guest.
var errExecutingNow = errors.New("its VMM runs its guest now, so it is not torn down")

// destroyNotExecuting ends a fork only while its VMM, asked under the same hold of the
// lease's lock as the teardown, proves its guest is not executing: a process proved
// exited, or a VMM of this jail that answers it is paused or not started. A VMM that
// answers it runs is errExecutingNow; one that does not answer and whose process is not
// proved exited is could-not-tell (a gone socket is not an exited process).
func (p *Provider) destroyNotExecuting(ctx context.Context, name string) error {
	return p.destroyGuarded(ctx, name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		// A BROWSER SESSION'S FORK IS NOT A WORKSPACE'S TO END (#1022): its own launch ends
		// it, judged by its session.
		if res.Browser != "" {
			return errNotThisSession
		}

		return p.notExecuting(ctx, j, res)
	})
}

// notExecuting is destroyNotExecuting's judgement of j's VMM, read under the teardown's own
// hold of the lease's lock: nil only for one proved not executing its guest.
func (p *Provider) notExecuting(ctx context.Context, j jail, res resources) error {
	// AN EMPTIED CGROUP IS AN ENDED VMM (#1392), asked first, so a socket the VMM left as a
	// loop or a link does not refuse every retry of a teardown after a proved stop; and asked
	// once, so a cgroup seen holding a process is not forgotten by a second read that finds
	// it gone.
	cgroup := p.cgroupKnown(j)
	if cgroup == cgroupEmpty {
		return nil
	}

	// AS runState ASKS: whose VMM answers is checked, and a socket nothing answers
	// on permits only with the VMM proved gone: its process exited, or, as stopVMM
	// accepts, no VMM ever started (no pid file and a socket provably absent, a start
	// that ended before its jailer ran).
	info, err := p.apiAs(j.socket(), res.UID).info(ctx)

	switch {
	case err != nil && !errors.Is(err, errVMMPeer) && gone(err) && p.vmmEnded(j, cgroup):
		return nil
	case err != nil:
		return fmt.Errorf("firecracker: %s did not answer and is not proved exited: %w", j.id, err)
	case info.ID != j.id:
		return fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(info.ID))
	case info.State == stateRunning:
		return errExecutingNow
	case info.State == statePaused, info.State == stateNotStarted:
		return nil
	}

	// ONLY THE TWO STATES THAT ARE NOT EXECUTING PERMIT: an answer the API does not
	// document (none, or one a later version adds) proves nothing stopped.
	return fmt.Errorf("firecracker: %s answers the state %s, which is not one billet knows to be stopped",
		j.id, bounded(info.State))
}

// vmmEnded is whether j's VMM is proved gone, given what its cgroup said (cgroupKnown):
// never started (vmmPID's zero, with no error), or a process proved exited.
func (p *Provider) vmmEnded(j jail, cgroup cgroupState) bool {
	// THE CGROUP DECIDES WHERE THERE IS ONE (#1392), whatever the chroot's pid file says: an
	// emptied one is the VMM's end, and one that holds a process, cannot be read or went
	// since billet found it is a VMM that may run. Only a VMM there never was one for is
	// read by its pid file.
	switch cgroup {
	case cgroupEmpty:
		return true
	case cgroupPopulated:
		return false
	}

	if pid, err := p.vmmPID(j); err == nil && pid == 0 {
		return true
	}

	return p.vmmExited(j)
}

// attachCheckout gives a running workspace fork its checkout, under the lease's lock:
//   - the volume claimed for this deployment, which maps nothing;
//   - only then named in the jail's resources, so a teardown after a crash knows to
//     let go of its mapping, and never of a volume a refused claim named;
//   - mapped, and refused while another VMM on this host names it;
//   - swapped into the checkout slot, and the PATCH's answer recorded as the
//     attachment (CheckoutDevice), unless that record and the slot both already say
//     so: the device node is renamed into the slot before the PATCH, so a slot that
//     holds the device proves nothing about what the VMM has open;
//   - a create's clone asked for, or a fork's view given it (#1150), before the checkout
//     is marked;
//   - its deliveries handed over (#1001), the fork proved unique and released;
//   - and only then the guest told.
//
// AN ATTACHED CHECKOUT IS FINISHED WITHOUT THE STORE: a re-asked launch of a fork whose
// recorded attachment the slot still holds only delivers and tells the guest again.
func (p *Provider) attachCheckout(ctx context.Context, name, volume, workspaceID string,
	deliveries provider.WorkspaceDeliveries, clone *provider.CheckoutClone, fork *provider.CheckoutFork, ownerID int64,
	persist bool, secrets *provider.SecretsOutcome, tokenUnsupported, persistUnsupported *bool,
) error {
	volumes, err := p.workspaceVolumes()
	if err != nil {
		return err
	}

	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	j, res, err := p.volumeJail(name, checkoutSlot)
	if err != nil {
		return err
	}

	switch {
	case res.Workspace == nil:
		return fmt.Errorf("firecracker: %s is not a workspace's microVM", name)
	case res.Browser != "":
		// A BROWSER SESSION'S FORK IS NEVER GIVEN A CHECKOUT (#1022): it is no workspace's.
		return fmt.Errorf("firecracker: %s is a browser session's microVM, which takes no checkout", name)
	case res.Workspace.WorkspaceID != "" && res.Workspace.WorkspaceID != workspaceID:
		// ANOTHER WORKSPACE'S VMM, BY THE HOST'S OWN RECORD (#1001): asked before its
		// network is opened or any volume is touched, so a command that pairs one
		// workspace's compute with another's checkout maps nothing into it.
		return fmt.Errorf("firecracker: %s is recorded as workspace %s's microVM, not %s: %w", name,
			bounded(res.Workspace.WorkspaceID), bounded(workspaceID), errNotThisWorkspace)
	case res.Checkout != "" && res.Checkout != volume:
		return fmt.Errorf("firecracker: %s holds the checkout %s, not %s", name, bounded(res.Checkout), volume)
	case res.CheckoutDevice == "" && !res.Released:
		// A GUEST NEVER RECORDED RELEASED MAY WAIT AT ITS HOLD FOR EVER, and would never
		// read what it is told; never attached, it is ended and restored afresh.
		return errNeverReleased
	case !res.Unique.proved() || !res.Released:
		// ONE NEVER RECORDED PROVED UNIQUE may hold its golden's identity (#938), and is
		// given no checkout: never attached, it is ended and restored afresh; attached
		// already, by an earlier billet, it is left running for recovery
		// (destroyNeverAttached), since its guest may have written to it.
		return errNeverProved
	}

	// A GUEST WHOSE RECEIVER HOLDS NO TOKEN IS REFUSED ONE BEFORE ANYTHING IS HANDED TO IT
	// (#1191): its helper reads the token from its metadata, which no token reaches any
	// more, so it could never clone or push. Refused while its checkout is unmarked, it is
	// ended, and its golden must be built again. One marked already (by an earlier billet)
	// may hold its guest's writes, and is never ended over a token it cannot hold: it goes
	// on handed none, and its launch says so (tokenUnsupported).
	if deliveries.RepositoryToken != nil && !res.Unique.receivesToken() && !res.CheckoutMarked {
		return fmt.Errorf("firecracker: %s: %w", name, errTokenUnsupported)
	}

	// A HOME'S PERSISTED DIRECTORIES ARE LINKED ONLY BY A GUEST WHOSE PROOF SAYS IT READS THEIR
	// LIST (#1339): one older reads no such key and keeps each on its own disk. Never refused
	// for it: the home is handed over all the same, and the launch says so.
	*persistUnsupported = persist && deliveries.Home != nil && !res.Unique.persistsHomeDirs()

	// ITS NAMESPACE AS ITS RECORD SAYS, OPEN, BEFORE IT IS GIVEN ITS CHECKOUT: a launch
	// whose open failed after the release, and whose unwind could not end the fork, left
	// it running held, and the launch asked again finds it so (#1070).
	if err := p.openWorkspaceNetwork(ctx, name); err != nil {
		return err
	}

	// THE SECRETS, BEFORE THE GUEST IS TOLD ITS CHECKOUT, ON EVERY PATH (#1008): the fork
	// was checked proved unique and released above, under this hold of the lease's lock,
	// and its agent places its files' links and starts the terminal only once the checkout
	// is mounted, so every value is in place before anything of the owner's could read it.
	// A push not answered leaves the fork running, held at its checkout, and the launch is
	// asked again and pushes again (errSecretsUnanswered).
	if deliveries.Secrets != nil {
		out, err := p.pushSecretsLocked(ctx, j, res, workspaceID, *deliveries.Secrets)
		if err != nil {
			return err
		}

		*secrets = out
	}

	// THE OWNER'S HOME, LIKEWISE BEFORE THE GUEST IS TOLD ITS CHECKOUT, ON EVERY PATH
	// (#513): its agent starts the coding agent only after the checkout, so the home is
	// mounted before anything of the owner's could read the agent's configuration. A home
	// not mounted leaves the fork running, held at its checkout, and the launch is asked
	// again (errHomeUnanswered); a guest that mounts none is ended (errHomeUnsupported).
	// ONLY BEFORE THE CHECKOUT IS MARKED: a mark comes after a home's push on every path,
	// and past it the guest may have been told and the owner's code may run as root in
	// it, so a launch asked again then pushes no key to it.
	// A MARKED CHECKOUT ASKED AGAIN WITH A HOME is started only if its guest is recorded to
	// have mounted one: one first launched without (homes turned on since, or a golden that
	// mounts none) never will, and is not answered started with a home it lacks.
	if deliveries.Home != nil {
		if err := deliveries.Home.Validate(); err != nil {
			return fmt.Errorf("firecracker: %s's home is not one a guest mounts: %w", name, err)
		}
	}

	// AN NFS HOME'S TUNNEL IS SERVED ON EVERY PATH, its mount pushed or not, ONCE THE JAIL
	// RECORDS THAT ITS GUEST MOUNTS THIS HOME and never before: a launch asked again after
	// this node's process restarted finds the guest's mount with nothing carrying it, and a
	// tunnel to another home would be carried to the mount the guest holds. The home the
	// guest is pushed names the gateway it listens on.
	serveNFS := func() error {
		if deliveries.Home.Kind != agentauth.HomeKindNFS {
			return nil
		}

		home, err := p.serveHomeLocked(ctx, j, res, workspaceID, *deliveries.Home, deliveries.HomeTunnel)
		if err != nil {
			return err
		}

		deliveries.Home = &home

		return nil
	}

	switch {
	case deliveries.Home != nil && !res.CheckoutMarked:
		// RECORDED BEFORE IT IS PUSHED, as the home its guest may hold: a mount whose answer
		// was lost is still this one, so a launch asked again without it, or with another, is
		// refused below rather than started past a home the guest may have mounted.
		switch mounted := mountedHomeOf(*deliveries.Home); res.MountedHome {
		case mounted:
		case "":
			res.MountedHome = mounted

			// A RECORD NOT WRITTEN IS A HOME NOT ANSWERED: nothing was pushed, the checkout is
			// not marked, so the fork is held and the launch asked again records it again.
			if err := p.writeResources(j, res); err != nil {
				return fmt.Errorf("firecracker: record that %s is given its home: %w: %w", name, errHomeUnanswered, err)
			}
		default:
			return fmt.Errorf("firecracker: %s's guest may hold another home than this launch carries, so it is "+
				"not given this one", name)
		}

		if err := serveNFS(); err != nil {
			return err
		}

		if err := p.pushHomeLocked(ctx, j, res, workspaceID, *deliveries.Home); err != nil {
			return err
		}
	case deliveries.Home != nil && res.MountedHome != mountedHomeOf(*deliveries.Home):
		// NONE RECORDED, OR ANOTHER: a guest first launched without a home, or with another
		// one (a store that moved since), is not answered started with this one.
		return fmt.Errorf("firecracker: %s's checkout was attached before its guest was recorded to mount this home, "+
			"so it is not started with it", name)
	case deliveries.Home == nil && res.MountedHome != "":
		// AND NOT WITHOUT ONE: its guest holds a home mounted that the launch does not name.
		return fmt.Errorf("firecracker: %s's guest mounted a home that this launch does not carry, so it is not "+
			"started without it", name)
	case deliveries.Home != nil:
		// A MARKED CHECKOUT WHOSE GUEST WAS RECORDED MOUNTING THIS HOME: no key is pushed
		// past the mark, and an nfs home's tunnel is served again.
		if err := serveNFS(); err != nil {
			return err
		}
	}

	device := res.CheckoutDevice

	if device == "" || !p.slotHolds(j.volumePath(checkoutSlot), device) {
		unlockCheckout, err := p.lockCheckout(ctx, volume)
		if err != nil {
			return err
		}

		device, err = p.mapCheckout(ctx, volumes, j, &res, volume)
		unlockCheckout()

		if err != nil {
			return err
		}
	}

	// THE SIZE THE GUEST WILL SEE, read from the device itself: a volume from an earlier
	// VMM keeps the size it was made at, and the store rounds a new one up.
	size, err := p.deviceBytes(device)
	if err != nil {
		return fmt.Errorf("firecracker: read the size of the checkout of %s at %s: %w", name, device, err)
	}

	// A CREATE'S CLONE IS ASKED FOR BEFORE THE CHECKOUT IS MARKED (#1150), so it is in the
	// metadata before the guest is told its checkout, after which the agent reads it; a
	// launch whose checkout an earlier one already marked without asking leaves it unasked.
	if err := p.askCloneLocked(ctx, j, &res, clone); err != nil {
		return err
	}

	// A FORK'S VIEW LIKEWISE, AND ONLY BEFORE THE MARK: past it the guest may have been told
	// its checkout and copied its view, which may since have been let go of, so a launch
	// asked again never gives it one again.
	if fork != nil && !res.CheckoutMarked {
		if err := p.attachForkViewLocked(ctx, j, &res, workspaceID, ownerID, *fork); err != nil {
			return err
		}
	}

	// MARKED ON THE VOLUME BEFORE THE GUEST IS TOLD, which is the first moment it may
	// write to it (its agent touches /dev/vdb only once checkout-bytes is there): a guest
	// that may have written is then known by the volume itself, past a crash, a teardown
	// and a lost answer, so a failed start of it is never answered as one that started
	// nothing (CheckoutMayHoldData). Not sooner, since a failure before the guest is told
	// proves it wrote nothing, and a workspace whose first attach failed is asked again
	// rather than sent to recovery. Recorded once made, so a re-ask of an attached
	// checkout is finished without the store.
	if !res.CheckoutMarked {
		if err := p.markCheckout(ctx, volumes, volume); err != nil {
			return fmt.Errorf("firecracker: mark the checkout of %s attached: %w", name, err)
		}

		res.CheckoutMarked = true

		if err := p.writeResources(j, res); err != nil {
			return err
		}
	}

	// THE DELIVERY STAGE'S CREDENTIALS, BEFORE THE GUEST IS TOLD ITS CHECKOUT (#1001): the
	// fork was checked proved unique and released above, under this hold of the lease's
	// lock, and its agent touches nothing of the workspace until checkout-bytes, so a token
	// is in its receiver before anything could ask for it (#1191). A push that is not
	// answered is could-not-tell: the checkout is marked, so the fork is left running, and
	// the launch asked again delivers it again.
	switch tok := deliveries.RepositoryToken; {
	case tok != nil && !res.Unique.receivesToken():
		// MARKED BEFORE THIS BILLET, ITS GUEST HOLDING NO TOKEN: refused above if unmarked.
		*tokenUnsupported = true
	case tok != nil:
		err := p.repositoryTokenLocked(ctx, j, res, workspaceID, *tok)

		switch {
		case errors.Is(err, errTokenUnsupported):
			// ITS RECEIVER SAID IT HOLDS NO TOKEN, ITS CHECKOUT MARKED: it goes on handed none
			// and says so, as a deliver does, never asked again for ever.
			*tokenUnsupported = true
		case err != nil:
			return err
		default:
			if err := p.cloneTokenedLocked(j, &res); err != nil {
				return err
			}
		}
	}

	return p.mergeMetadataLocked(ctx, j, checkoutBytesKey, strconv.FormatInt(size, 10), "checkout's size")
}

// markCheckout marks volume attached under the checkout's lock, so CheckoutMayHoldData
// never reads between a mark and its read back.
func (p *Provider) markCheckout(ctx context.Context, volumes WorkspaceVolumes, volume string) error {
	unlock, err := p.lockCheckout(ctx, volume)
	if err != nil {
		return err
	}
	defer unlock()

	return volumes.MarkWorkspaceVolumeAttached(ctx, volume, p.owner)
}

// mapCheckout claims, records, maps and swaps in a fork's checkout, recording the
// attachment once the VMM answered the PATCH, and answers the device. It is reached only
// when the recorded attachment and the slot do not both say attached, so it always
// swaps.
func (p *Provider) mapCheckout(ctx context.Context, volumes WorkspaceVolumes, j jail, res *resources,
	volume string,
) (string, error) {
	if err := volumes.ClaimWorkspaceVolume(ctx, volume, p.owner, int64(p.cfg.WorkspaceVolume)); err != nil {
		return "", fmt.Errorf("firecracker: claim the checkout of %s: %w", j.id, err)
	}

	if res.Checkout == "" {
		res.Checkout = volume

		if err := p.writeResources(j, *res); err != nil {
			return "", err
		}
	}

	device, err := volumes.MapWorkspaceVolume(ctx, volume, p.owner)
	if err != nil {
		return "", fmt.Errorf("firecracker: map the checkout of %s: %w", j.id, err)
	}

	// ONE VMM OF A WORKSPACE AT A TIME ON THIS HOST TOO: a mapping here is one device
	// whichever VMM opens it, so another jail naming the volume would be a second
	// writer the store's watchers cannot show.
	if err := p.checkoutHeldOnlyBy(volume, j.id); err != nil {
		return "", err
	}

	// THE DEVICE IS HELD OPEN UNTIL THE VMM HAS IT, and the kernel's table asked again
	// while it is: an unmap in between (another jail's teardown of the same volume) would
	// let the kernel give the number to another image, whose node the slot would then
	// get. A held device cannot be unmapped, so the answer stays true through the swap.
	hold, err := p.openDisk(device)
	if err != nil {
		return "", fmt.Errorf("firecracker: hold the checkout of %s open: %w", j.id, err)
	}
	defer hold.Close()

	if again, err := volumes.MapWorkspaceVolume(ctx, volume, p.owner); err != nil || again != device {
		return "", fmt.Errorf("firecracker: the checkout of %s was mapped at %s and is now at %q (%v), so which "+
			"device is its is not known", j.id, device, again, err)
	}

	if err := p.replaceVolumePath(j, *res, checkoutSlot, device); err != nil {
		return "", err
	}

	id := provider.VolumeSlotID(checkoutSlot)
	if err := p.apiAs(j.socket(), res.UID).patch(ctx, "/drives/"+id, map[string]string{
		"drive_id": id, "path_on_host": "/" + id,
	}); err != nil {
		return "", fmt.Errorf("firecracker: attach the checkout of %s: %w", j.id, err)
	}

	res.CheckoutDevice = device

	if err := p.writeResources(j, *res); err != nil {
		return "", err
	}

	return device, nil
}

// checkoutHeldOnlyBy refuses a checkout another jail on this host names, and could-not-
// tell when a jail's record cannot be read.
func (p *Provider) checkoutHeldOnlyBy(volume, self string) error {
	dirs, err := p.execDirs()
	if err != nil {
		return err
	}

	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(p.cfg.ChrootBase, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("firecracker: list the microVMs under %s: %w", filepath.Join(p.cfg.ChrootBase, dir),
				err)
		}

		for _, entry := range entries {
			if _, ours := provider.LeaseOf(entry.Name()); !ours || !entry.IsDir() || entry.Name() == self {
				continue
			}

			res, err := resourcesOf(jail{base: p.cfg.ChrootBase, execName: dir, id: entry.Name()})

			switch {
			case errors.Is(err, os.ErrNotExist):
				continue
			case err != nil:
				return fmt.Errorf("firecracker: tell whether %s holds the checkout %s: %w", entry.Name(), volume, err)
			case res.Checkout == volume:
				return fmt.Errorf("firecracker: the checkout %s is still held by %s on this host", volume,
					entry.Name())
			}
		}
	}

	return nil
}

// blockDeviceBytes reads a block device's size from sysfs, in 512-byte sectors
// whatever its logical block size.
func blockDeviceBytes(device string) (int64, error) {
	base := filepath.Base(device)
	if !strings.HasPrefix(device, "/dev/") || base == "" || strings.ContainsAny(base, "/.") {
		return 0, fmt.Errorf("%s is not a device under /dev", bounded(device))
	}

	raw, err := os.ReadFile("/sys/class/block/" + base + "/size")
	if err != nil {
		return 0, err
	}

	sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || sectors <= 0 || sectors > (1<<62)/512 {
		return 0, fmt.Errorf("the kernel names no usable size for %s", device)
	}

	return sectors * 512, nil
}

// releaseCheckout lets go of a workspace's checkout on this host once its VMM is proved
// gone, keeping the volume for DiscardWorkspace. Nothing to let go of is nil.
func (p *Provider) releaseCheckout(ctx context.Context, res resources) error {
	if res.Checkout == "" {
		return nil
	}

	volumes, err := p.workspaceVolumes()
	if err != nil {
		return fmt.Errorf("firecracker: the checkout %s cannot be unmapped: %w", res.Checkout, err)
	}

	unlock, err := p.lockCheckout(ctx, res.Checkout)
	if err != nil {
		return err
	}
	defer unlock()

	if err := volumes.UnmapWorkspaceVolume(ctx, res.Checkout, p.owner); err != nil {
		return fmt.Errorf("firecracker: unmap the checkout %s: %w", res.Checkout, err)
	}

	return nil
}

// lockCheckout holds one checkout's lock across every process on this host, taken
// after the lease's lock where both are held. TWO LEASES CAN NAME ONE CHECKOUT (a
// launch of a workspace's next compute while its last one's teardown runs), and rbd
// resolves an unmap's image name to a device number in userspace before it writes it
// (measured 2026-11-30): two unmaps of one image at once could both read one number,
// and the second take whatever image the kernel gave that number to in between. Held
// around every map, unmap and discard of the checkout, each reads the kernel's table
// only after the last let go. Striped like the lease locks, so nothing accumulates.
func (p *Provider) lockCheckout(ctx context.Context, volume string) (func(), error) {
	return CheckoutLock(p.cfg.ChrootBase)(ctx, volume)
}

// CheckoutLock is the host-wide lock of one checkout under chrootBase, as the provider
// takes it: what the store's purge takes before it lets go of a trashed checkout's
// mapping (ceph.WithWorkspaceVolumeLock), so a discard asked again and a purge never
// resolve one device number at once.
func CheckoutLock(chrootBase string) func(ctx context.Context, volume string) (func(), error) {
	return func(ctx context.Context, volume string) (func(), error) {
		stripes := filepath.Join(chrootBase, ".billet-checkout-locks")
		if err := os.MkdirAll(stripes, 0o700); err != nil {
			return nil, fmt.Errorf("firecracker: create the checkout lock directory: %w", err)
		}

		lock, err := flockUnder(ctx, chrootBase, stripePath(stripes, volume), unix.LOCK_EX)
		if err != nil {
			return nil, err
		}

		return func() { _ = lock.Close() }, nil
	}
}

// CheckoutMayHoldData answers from the volume's mark, under the checkout's lock so no
// attach of it on this host is between its two reads: false only for a volume never
// marked or proved absent from the pool.
func (p *Provider) CheckoutMayHoldData(ctx context.Context, volume string) (bool, error) {
	if id, ok := strings.CutPrefix(volume, workspaceVolumePrefix); !ok || !isWorkspaceID(id) {
		return false, fmt.Errorf("firecracker: %s is not a workspace's volume", bounded(volume))
	}

	volumes, err := p.workspaceVolumes()
	if err != nil {
		return false, err
	}

	unlock, err := p.lockCheckout(ctx, volume)
	if err != nil {
		return false, err
	}
	defer unlock()

	attached, err := volumes.WorkspaceVolumeAttached(ctx, volume, p.owner)
	if err != nil {
		return false, fmt.Errorf("firecracker: whether the checkout %s was ever attached could not be read: %w",
			volume, err)
	}

	return attached, nil
}

// DiscardWorkspace removes a destroyed workspace's checkout volume. Generations are
// #514's, and a discard naming any is refused rather than half-done.
func (p *Provider) DiscardWorkspace(ctx context.Context, workspace, volume string, generations []string) error {
	if !isWorkspaceID(workspace) || volume != workspaceVolumePrefix+workspace {
		return fmt.Errorf("firecracker: workspace %s's volume is not %s", bounded(workspace), bounded(volume))
	}

	if len(generations) > 0 {
		return fmt.Errorf("firecracker: workspace %s names %d generations, and this node keeps none until "+
			"suspend lands (#514)", workspace, len(generations))
	}

	volumes, err := p.workspaceVolumes()
	if err != nil {
		return err
	}

	unlock, err := p.lockCheckout(ctx, volume)
	if err != nil {
		return err
	}
	defer unlock()

	// THIS HOST'S MAPPINGS GO FIRST, never forced: a discard is asked only once every VMM
	// of the workspace is proved gone, and a map whose command timed out can be finished
	// by the kernel after the teardown's unmap read none, leaving a mapping that nothing
	// else lets go of (the kernel-mapping sweep never takes a workspace's) and that the
	// store's discard refuses as a watcher for ever. One a process still has open fails
	// the unmap, and the discard is asked again.
	if err := volumes.UnmapWorkspaceVolume(ctx, volume, p.owner); err != nil {
		return fmt.Errorf("firecracker: let go of workspace %s's volume before its discard: %w", workspace, err)
	}

	if err := volumes.DiscardWorkspaceVolume(ctx, volume, p.owner); err != nil {
		return fmt.Errorf("firecracker: discard workspace %s's volume: %w", workspace, err)
	}

	return nil
}

// NO SUSPEND, RESUME, VIEW OR FORK YET (#514, #515): this backend is no
// provider.WorkspaceSuspender, so its node never says it suspends and none is ever
// placed here. Suspending will mean answering RestoredReleased from the jail's record,
// as a launch's restore is proved and released (#938).
