package nodeplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

// Runner drives compute on a remote node.
//
// It implements dispatch.Runner, so the listener cannot tell a remote node from an
// in-process one — which is the point of the split, and also why the ambiguity
// below has to be mapped onto the SAME errors the in-process runner returns
// rather than onto new ones the listener has never heard of.
type Runner struct {
	plane *Plane
}

// A COMPILE-TIME PROMISE, because the listener finds these by type assertion:
// a signature that drifted would compile and quietly stop delivering GitHub's
// result and the cache authority with a completion's destroy.
var (
	_ dispatch.CompletionAwareRunner      = (*Runner)(nil)
	_ dispatch.BoundCompletionAwareRunner = (*Runner)(nil)
)

// NewRunner returns the plane's dispatch.Runner.
func (p *Plane) NewRunner() *Runner { return &Runner{plane: p} }

// Launch asks a node to start compute for a lease.
//
// THE THREE OUTCOMES ARE NOT TWO. A local launch either worked or failed; a
// remote one can also be UNKNOWN, and conflating unknown with failed is how
// capacity gets released while a container is still running.
//
//   - Nothing was sent: ErrNoNode. Nothing started, and the caller may release
//     the lease with a clear conscience.
//   - The node answered: its answer, translated. A clean failure releases; a
//     failure the node marked custody keeps the lease, because the node has
//     taken it into its own janitor.
//   - The node took the command and said nothing: dispatch.ErrCustody. This is the
//     one that matters. The command may be executing right now, so the lease is
//     kept and the node's own recovery is what finds whatever started. Treating
//     silence as failure would re-advertise capacity that is in use.
func (r *Runner) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	n, selectedProvider, err := r.plane.pick(lease)
	if err != nil {
		return err
	}

	// THE SHAPE TRAVELS WITH THE COMMAND. A node keeps no catalogue, so a tier
	// this plane does not know is refused here rather than on the far side of a
	// wire, where the node's answer would be about a file the operator would then
	// have to go and compare by hand.
	tier, ok := r.plane.tierFor(lease.Tier)
	if !ok {
		return fmt.Errorf("%w: lease %s names tier %q, which is not in this deployment's catalogue",
			ErrNoNode, lease.ID, lease.Tier)
	}

	// A CACHE BLOCK AN OLDER NODE CANNOT HONOUR IS NOT SENT TO ONE. It would
	// ignore the block and keep its own rule, publishing a trusted pool's writes
	// under `publish: off` and nothing at all under `default-branch`; refused
	// before anything is sent, the lease is released and the job waits for a
	// node that understands it.
	r.plane.mu.Lock()
	wire, archs := n.wireVersion, n.architectures
	r.plane.mu.Unlock()
	// NOR IS A TIER NAMING AN ARCHITECTURE, which an older node would launch on
	// whatever its shapes or host are (ADR-022); and a current node is held to
	// what it reported, since placement read the ledger at escrow and the host may
	// have re-registered as another machine since.
	if tier.Arch != "" && wire < nodeapi.VersionArchitectures {
		return fmt.Errorf("%w: tier %s runs on %s, which node %s cannot be held to: it speaks "+
			"wire %d and an architecture needs %d, so upgrade the node",
			ErrNoNode, tier.Label, tier.Arch, n.name, wire, nodeapi.VersionArchitectures)
	}

	if tier.Arch != "" && !slices.Contains(archs, tier.Arch) {
		return fmt.Errorf("%w: tier %s runs on %s, and node %s now reports launching %v",
			ErrNoNode, tier.Label, tier.Arch, n.name, archs)
	}

	// NOR A WINDOWS LEASE, whose boot script an older node would write for Linux, on an
	// AMI that does not run it (ADR-026).
	if lease.GuestOS == config.GuestWindows && wire < nodeapi.VersionWindowsGuests {
		return fmt.Errorf("%w: lease %s boots Windows, which node %s would not start: it speaks "+
			"wire %d and a Windows guest needs %d, so upgrade the node",
			ErrNoNode, lease.ID, n.name, wire, nodeapi.VersionWindowsGuests)
	}

	// NOR A TART IMAGE NAMING `@verified`, which an older node hands to `tart fqn` as a
	// name and fails every launch of (ADR-021).
	tartVerified := tartTierNamesVerified(tier, selectedProvider)
	if tartVerified && wire < nodeapi.VersionTartVerified {
		return fmt.Errorf("%w: tier %s boots a verified Tart image, which node %s cannot read: it "+
			"speaks wire %d and that needs %d, so upgrade the node",
			ErrNoNode, tier.Label, n.name, wire, nodeapi.VersionTartVerified)
	}

	// NOR A DOCKER IMAGE NAMING `@verified`, which an older node hands to `docker run`
	// as a reference, which docker refuses (ADR-037).
	dockerVerified := dockerTierNamesVerified(tier, selectedProvider)
	if dockerVerified && wire < nodeapi.VersionDockerVerified {
		return fmt.Errorf("%w: tier %s runs a verified Docker image, which node %s cannot read: it "+
			"speaks wire %d and that needs %d, so upgrade the node",
			ErrNoNode, tier.Label, n.name, wire, nodeapi.VersionDockerVerified)
	}

	if tier.NeedsCacheAwareNode() && wire < nodeapi.VersionCacheAuthority {
		return fmt.Errorf("%w: tier %s configures its caches, which node %s cannot honour: it "+
			"speaks wire %d and a cache block needs %d, so upgrade the node",
			ErrNoNode, tier.Label, n.name, wire, nodeapi.VersionCacheAuthority)
	}

	// NOR IS AN ALLOWLIST: an older node would ignore it and run the job open.
	if tier.NeedsEgressAwareNode() && wire < nodeapi.VersionEgress {
		return fmt.Errorf("%w: tier %s has an egress allowlist, which node %s cannot honour: it "+
			"speaks wire %d and an allowlist needs %d, so upgrade the node",
			ErrNoNode, tier.Label, n.name, wire, nodeapi.VersionEgress)
	}

	id, err := commandID()
	if err != nil {
		return err
	}

	spec := nodeapi.TierSpecOf(tier, selectedProvider)
	// WHERE A TRIGGERING USER REACHES THE VM, for the job's log: only on a tier that lets
	// them and only to a node that speaks it. An older one prints the operator's way in.
	if r.plane.sshAttach != nil && tier.SSHAttachable() && wire >= nodeapi.VersionSSHAttach {
		spec.SSH = new(*r.plane.sshAttach)
	}
	guestCaches := selectedProvider == config.ProviderEC2 && spec.Cache != nil &&
		(spec.Intercept || spec.Cache.NeedsGuestCacheServices())
	if guestCaches && wire < nodeapi.VersionEC2GuestCaches {
		r.plane.log.Warn("this EC2 node is too old to serve a guest's caches, so this tier's job "+
			"runs without them; upgrade the node",
			"tier", tier.Label, "node", n.name, "wire", wire, "needs", nodeapi.VersionEC2GuestCaches)
		spec.Cache = new(spec.Cache.WithoutGuestCaches())
		spec.Intercept = false
		guestCaches = false
	}

	pend := &pending{
		cmd: nodeapi.Command{
			ID:    id,
			Kind:  nodeapi.CommandLaunch,
			Lease: lease,
			Tier:  spec,
			Job: &nodeapi.Job{
				RequestID:   job.RequestID,
				RunID:       job.RunID,
				Event:       job.Event,
				Owner:       job.Owner,
				Repository:  job.Repository,
				WorkflowRef: job.WorkflowRef,
				JobID:       job.JobID,
			},
		},
		done:             make(chan nodeapi.CommandResult, 1),
		expectedProvider: selectedProvider,
	}
	if tier.NeedsCacheAwareNode() {
		pend.minWire = nodeapi.VersionCacheAuthority
	}

	if guestCaches {
		pend.minWire = max(pend.minWire, nodeapi.VersionEC2GuestCaches)
	}

	if tier.Arch != "" {
		pend.minWire = max(pend.minWire, nodeapi.VersionArchitectures)
		pend.arch = tier.Arch
	}

	if tier.NeedsEgressAwareNode() {
		pend.minWire = max(pend.minWire, nodeapi.VersionEgress)
	}

	if lease.GuestOS == config.GuestWindows {
		pend.minWire = max(pend.minWire, nodeapi.VersionWindowsGuests)
	}

	if tartVerified {
		pend.minWire = max(pend.minWire, nodeapi.VersionTartVerified)
	}

	if dockerVerified {
		pend.minWire = max(pend.minWire, nodeapi.VersionDockerVerified)
	}

	res, err := r.plane.dispatch(ctx, n, pend)
	if err != nil {
		return err
	}

	if res.OK {
		// The node binds this lease before it reports a successful launch. Carry
		// that authoritative destination back into the listener's lease so a
		// completion persisted before any later ledger read still names its holder.
		lease.Node = n.name

		return nil
	}

	if res.Custody {
		return fmt.Errorf("%w: node %s: %s", dispatch.ErrCustody, n.name, res.Error)
	}

	if r.plane.wasWithdrawn(pend) {
		return fmt.Errorf("%w: lease %s, queued for node %s", dispatch.ErrWithdrawn, lease.ID, n.name)
	}

	if res.Draining {
		r.plane.markDraining(ctx, n.name, pend)
	}

	return fmt.Errorf("node %s could not launch lease %s: %s", n.name, lease.ID, res.Error)
}

// WithdrawLaunch takes back the launch of leaseID if no node has taken it yet; that
// launch then returns dispatch.ErrWithdrawn.
func (r *Runner) WithdrawLaunch(leaseID string) bool {
	return r.plane.withdrawQueuedLaunch(leaseID)
}

// ForgetWithdrawal drops a withdrawal remembered for a launch that has returned.
func (r *Runner) ForgetWithdrawal(leaseID string) {
	r.plane.forgetWithdrawal(leaseID)
}

// wasWithdrawn reports whether a launch was taken back before any node took it.
func (p *Plane) wasWithdrawn(pend *pending) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return pend.withdrawn
}

// Destroy asks whichever node holds a request's compute to remove it.
//
// BROADCAST, because the server does not track which node holds which request
// and inventing that map here would be a second authority for a fact the ledger
// already owns. Destroy is idempotent by contract and a node with nothing for
// the request answers immediately, so asking all of them is correct rather than
// merely convenient.
//
// The result is the FIRST failure, if any: a destroy that only partly succeeded
// has left compute running somewhere and must not report success.
func (r *Runner) Destroy(ctx context.Context, requestID int64) error {
	return r.destroy(ctx, requestID, "", nil)
}

// DestroyCompleted sends GitHub's authoritative result, and what the job's
// caches may publish, with a completion-triggered destroy.
func (r *Runner) DestroyCompleted(ctx context.Context, requestID int64, result string,
	authority dispatch.CacheAuthority,
) error {
	return r.destroy(ctx, requestID, result, WireCacheAuthority(authority))
}

// DestroyCompletedBound reconciles a restored completion with its durable host
// and lease rather than treating an unrelated live fleet as proof of absence.
func (r *Runner) DestroyCompletedBound(
	ctx context.Context,
	requestID int64,
	result, leaseID, nodeName string,
	leaseEpoch int64,
	outcome alloc.Phase,
	authority dispatch.CacheAuthority,
) error {
	id, err := commandID()
	if err != nil {
		return err
	}
	pend := &pending{
		cmd: nodeapi.Command{
			ID: id, Kind: nodeapi.CommandDestroy, RequestID: requestID, JobResult: result,
			CacheAuthority: WireCacheAuthority(authority),
		},
		done: make(chan nodeapi.CommandResult, 1),
	}
	res, incarnation, absent, err := r.plane.dispatchBound(
		ctx, nodeName, leaseID, leaseEpoch, outcome, pend)
	if err != nil {
		return fmt.Errorf("node %s: %w", nodeName, err)
	}
	if absent {
		return nil
	}
	if incarnation == "" {
		return completionHolderUnavailable(nodeName, requestID)
	}
	if took, _ := r.plane.tookCommand(pend); took != incarnation {
		return completionHolderUnavailable(nodeName, requestID)
	}
	if !res.OK {
		if res.Custody {
			return fmt.Errorf("%w: node %s: %s", dispatch.ErrCustody, nodeName, res.Error)
		}

		return fmt.Errorf("node %s could not destroy request %d: %s",
			nodeName, requestID, res.Error)
	}
	// A CLAIM LANDED WHILE THIS WAS OUT, so what the process answered says nothing about
	// the compute the claimant holds, and forgetting the record would take it from them.
	if !r.plane.forgetOwnedBy(nodeName, leaseID, incarnation) {
		return completionHolderUnavailable(nodeName, requestID)
	}

	return nil
}

func (r *Runner) destroy(ctx context.Context, requestID int64, result string,
	authority *nodeapi.CacheAuthority,
) error {
	// WHO HOLDS THIS? The node name is not enough: a superseded process and its
	// replacement share it, and only one of them has the container.
	owner, known := r.plane.OwnerOfRequest(requestID)

	// ADDRESSED WHEN THE PLANE KNOWS WHO HAS IT, which is every request this
	// process handed out. Asking one machine is one command; asking all of them
	// is one command per machine, each able to wait the full command timeout — and
	// that is why the listener had to serialise teardown, so a fleet of twenty
	// could not turn a shutdown into twenty timeouts. Teardown scaled with the
	// size of the fleet rather than with the work being torn down.
	//
	// THE BROADCAST REMAINS FOR THE CASE IT WAS REALLY FOR: a request this process
	// never dispatched. After a restart the plane's ownership map is empty, so the
	// only way to find a container adopted from a previous incarnation is to ask
	// everyone. Guessing wrong there leaves compute running on capacity that has
	// been handed back.
	targets := r.liveNodes()

	if known {
		if only := r.plane.liveNode(owner.Node); only != nil {
			targets = []*node{only}
		}
	}

	if len(targets) == 0 {
		// A DRAINING PROCESS IS NEVER IN THIS LIST — it does not poll — so an empty
		// fleet says nothing about a container it is still running.
		if known {
			if result != "" {
				return completionHolderUnavailable(owner.Node, requestID)
			}

			return heldByADrainingProcess(owner.Node, requestID)
		}

		// NOT AN ERROR otherwise. There is nowhere for the compute to be, so there
		// is nothing to remove. Reporting failure here would make every shutdown
		// path on a fleet-less control plane look broken.
		return nil
	}

	// CONCURRENTLY, because sequentially is a trap. Every dispatch waits up to
	// the command timeout, so one wedged node in a fleet of twenty would hold a
	// destroy for that timeout before the next node was even asked — and destroy
	// runs on shutdown and on completion paths, where blocking for minutes turns
	// one bad host into a stalled control plane.
	type leg struct {
		node         string
		incarnation  string
		ownersBefore uint64
		err          error
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		legs []leg
	)

	for _, n := range targets {
		wg.Add(1)

		go func() {
			defer wg.Done()

			incarnation, ownersBefore, err := r.destroyOn(ctx, n, requestID, result, authority)

			mu.Lock()
			defer mu.Unlock()

			legs = append(legs, leg{node: n.name, incarnation: incarnation, ownersBefore: ownersBefore, err: err})
		}()
	}

	wg.Wait()

	// CONFIRMED BY THE PROCESS THAT HOLDS IT, or not confirmed at all. Deciding on
	// the currency read before dispatch was a check-then-act race: a replacement
	// can register, take the destroy, and truthfully report nothing to remove
	// while the earlier reading still says the owner is current.
	confirmed := !known

	// WHAT THE CONFIRMATION ANSWERS FOR (forgetForRequest): the owner's leg, or, where
	// no owner was known, each answering leg for its own node, since each node's
	// destroy was taken at its own moment.
	var (
		upTo   uint64
		byNode = map[string]uint64{}
	)

	var errs []error

	for _, l := range legs {
		if l.err != nil {
			errs = append(errs, l.err)

			continue
		}

		byNode[l.node] = l.ownersBefore

		if known && l.node == owner.Node && l.incarnation == owner.Incarnation {
			confirmed = true
			upTo = l.ownersBefore
		}
	}

	// THE OWNER'S CONFIRMATION STANDS ON ITS OWN, even if another node's leg
	// failed. Holding the record back until every leg succeeded stranded it: the
	// owner had already destroyed its container and would later drain to nothing,
	// after which every future destroy saw a superseded owner and reported custody
	// forever for compute that no longer existed.
	switch {
	case confirmed && known:
		r.plane.forgetForRequest(requestID, upTo)
	case confirmed:
		r.plane.forgetForRequestOn(requestID, byNode)
	}

	if len(errs) > 0 {
		// A REAL FAILURE DOMINATES A CUSTODY ANSWER, and the join is what makes
		// that need saying: errors.Is walks every branch, so joining one node's
		// "I am holding this" with another node's "my daemon refused" produces an
		// error that satisfies ErrCustody — and the listener stands down on that,
		// dropping the retry the real failure needed.
		//
		// Custody is the weaker claim, so it is the one that yields. Nothing is
		// lost by dropping it: the node holding the lease heartbeats it and
		// releases it on its own, and a listener that keeps holding as well only
		// double-covers the same capacity. A dropped real failure, by contrast,
		// leaves compute running that nothing will ask about again.
		failures := make([]error, 0, len(errs))

		for _, err := range errs {
			if !errors.Is(err, dispatch.ErrCustody) {
				failures = append(failures, err)
			}
		}

		// EVERY FAILURE, not the first. A destroy that worked on four nodes and
		// failed on one has left compute running somewhere, and the operator needs
		// to know which — reporting only the first would hide the rest behind
		// whichever goroutine happened to finish soonest.
		if len(failures) > 0 {
			return errors.Join(failures...)
		}

		return errors.Join(errs...)
	}

	if !confirmed {
		if result != "" {
			return completionHolderUnavailable(owner.Node, requestID)
		}

		return heldByADrainingProcess(owner.Node, requestID)
	}

	return nil
}

// Sweep asks every node to destroy compute whose lease is no longer open.
//
// THIS IS WHAT KEEPS ORPHAN DETECTION ALIVE ACROSS THE SPLIT. The control plane
// sweeps after each reap, because the lease it has just terminalised is exactly
// what leaves a container unaccounted for — and it cannot enumerate a remote
// host. Without implementing this the server logs that its runner "cannot
// enumerate its compute" and quietly loses the ability to notice a leak at the
// only moment it reliably could.
//
// The node also sweeps on a timer of its own. That is a backstop, not a
// substitute: a timer notices minutes later, and only the server knows when an
// orphan was actually created.
func (r *Runner) Sweep(ctx context.Context) error {
	return r.broadcast(ctx, nodeapi.CommandSweep, "sweep")
}

// Tend asks every node to advance the compute it is holding capacity for.
func (r *Runner) Tend(ctx context.Context) error {
	return r.broadcast(ctx, nodeapi.CommandTend, "tend")
}

// KeepAlive does nothing here, and the nothing is the design.
//
// A NO-OP THAT SAYS WHY, because a silent one is indistinguishable from
// forgetting to implement it — and this interface exists precisely so the server
// can tell whether renewal is happening at all.
//
// Renewal is for leases a RUNNER is holding: compute it could not confirm gone,
// tracked in its custody map. When the runner is remote that map lives on the
// node, and the control plane cannot enumerate it. The node runs the same
// janitor for its own custody on its own clock, which is where it has to be —
// this interface's own comment says renewal must not share a schedule with
// anything that talks to a compute backend, and the only party talking to that
// backend is the node.
//
// So there is genuinely nothing here to renew, and pretending otherwise would
// mean guessing at leases this side cannot see. Blocking until the context ends
// matches the contract the caller relies on: it runs this in a goroutine and
// expects it to live as long as the process.
func (r *Runner) KeepAlive(ctx context.Context) { <-ctx.Done() }

// broadcast sends one whole-host command to every live node.
func (r *Runner) broadcast(ctx context.Context, kind nodeapi.CommandKind, what string) error {
	targets := r.liveNodes()

	if len(targets) == 0 {
		return nil
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)

	for _, n := range targets {
		wg.Add(1)

		go func() {
			defer wg.Done()

			id, err := commandID()
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()

				return
			}

			pend := &pending{
				cmd:  nodeapi.Command{ID: id, Kind: kind},
				done: make(chan nodeapi.CommandResult, 1),
			}

			res, err := r.plane.dispatch(ctx, n, pend)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("node %s: %w", n.name, err))
				mu.Unlock()

				return
			}

			if !res.OK {
				mu.Lock()
				errs = append(errs, fmt.Errorf("node %s could not %s: %s", n.name, what, res.Error))
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	return errors.Join(errs...)
}

// liveNodes snapshots the fleet, forgetting anything that has gone silent.
func (r *Runner) liveNodes() []*node {
	r.plane.mu.Lock()
	defer r.plane.mu.Unlock()

	r.plane.expireStaleLocked()

	out := make([]*node, 0, len(r.plane.nodes))
	for _, n := range r.plane.nodes {
		out = append(out, n)
	}

	return out
}

// heldByADrainingProcess says that the only process able to confirm this destroy
// was never asked.
//
// Custody is exactly that statement: somebody is holding this, so its capacity
// must not be released. The draining process renews the lease and destroys the
// compute once its own tend confirms the job finished.
func heldByADrainingProcess(node string, requestID int64) error {
	return fmt.Errorf(
		"%w: request %d was launched by a process on %s that has since been superseded and "+
			"is draining; it holds that lease until its compute is confirmed gone",
		dispatch.ErrCustody, requestID, node)
}

// completionHolderUnavailable preserves the authoritative result until the
// process holding the compute can receive it or prove that compute absent.
func completionHolderUnavailable(node string, requestID int64) error {
	return fmt.Errorf(
		"%w: request %d is bound to %s, but its authoritative result has not reached that holder",
		dispatch.ErrHolderUnavailable, requestID, node)
}

// destroyOn asks one node to remove a request's compute.
func (r *Runner) destroyOn(
	ctx context.Context,
	n *node,
	requestID int64,
	result string,
	authority *nodeapi.CacheAuthority,
) (string, uint64, error) {
	id, err := commandID()
	if err != nil {
		return "", 0, err
	}

	pend := &pending{
		cmd: nodeapi.Command{
			ID: id, Kind: nodeapi.CommandDestroy, RequestID: requestID, JobResult: result,
			CacheAuthority: authority,
		},
		done: make(chan nodeapi.CommandResult, 1),
	}

	res, err := r.plane.dispatch(ctx, n, pend)
	if err != nil {
		return "", 0, fmt.Errorf("node %s: %w", n.name, err)
	}

	if !res.OK {
		// CUSTODY IS NOT A FAILED TEARDOWN, and the difference is who holds the
		// lease.
		//
		// The node asked its backend to stop the guest without receiving proof it
		// stopped, so the node has taken the lease into its own janitor and will
		// release it when the compute is provably gone.
		// The listener must stand down rather than keep heartbeating and retrying;
		// this is the same handoff a launch that could not be confirmed makes, and
		// it goes through the same error so the listener needs no second branch.
		//
		// The OWNERSHIP RECORD IS DELIBERATELY LEFT ALONE by returning an error:
		// the compute still exists, so this request still belongs to this process,
		// and forgetting it here would let a later destroy be answered by a
		// replacement that truthfully knows nothing about it.
		if res.Custody {
			return "", 0, fmt.Errorf("%w: node %s: %s", dispatch.ErrCustody, n.name, res.Error)
		}

		return "", 0, fmt.Errorf("node %s could not destroy request %d: %s",
			n.name, requestID, res.Error)
	}

	// WHICH PROCESS ANSWERED, recorded when the command was taken. This is the
	// only thing that can confirm a destroy: the node NAME is shared by a
	// superseded process and its replacement, and the replacement answers
	// truthfully that it has nothing to remove.
	incarnation, ownersBefore := r.plane.tookCommand(pend)

	return incarnation, ownersBefore, nil
}

// dispatch queues a command and waits for its result.
func (p *Plane) dispatch(ctx context.Context, n *node, pend *pending) (nodeapi.CommandResult, error) {
	p.mu.Lock()

	if pend.expectedProvider != "" {
		current, registered := p.nodes[n.name]
		switch {
		case !registered || current != n:
			p.mu.Unlock()

			return nodeapi.CommandResult{}, fmt.Errorf(
				"%w: node %s was replaced after placement and before dispatch", ErrNoNode, n.name)
		case n.provider != pend.expectedProvider:
			actual := n.provider
			p.mu.Unlock()

			return nodeapi.CommandResult{}, fmt.Errorf(
				"%w: node %s changed provider from %s to %s after placement and before dispatch",
				ErrNoNode, n.name, pend.expectedProvider, actual)
		}
	}

	// THE CAPTURE AND THE ENQUEUE ARE ONE ACT WITH RESPECT TO REGISTRATION.
	//
	// A compute barrier reads its fence from the LEDGER and then queues here, and
	// registration commits the ledger epoch before installing the incarnation
	// under this mutex. Checking both — no registration in flight, and the
	// installed epoch still the one captured — closes the window in which the old
	// process would answer under the new registration's epoch.
	if pend.expectedLedgerEpoch > 0 {
		current, registered := p.nodes[n.name]
		_, registering := p.registering[n.name]

		switch {
		case registering:
			p.mu.Unlock()

			return nodeapi.CommandResult{}, fmt.Errorf(
				"%w: node %s has a registration in progress, so nothing it says now belongs to "+
					"a settled incarnation", ErrNoNode, n.name)
		case !registered || current != n || n.ledgerEpoch != pend.expectedLedgerEpoch:
			p.mu.Unlock()

			return nodeapi.CommandResult{}, fmt.Errorf(
				"%w: node %s re-registered between this question's fence being captured and "+
					"the question being asked", ErrNoNode, n.name)
		}
	}

	if err := p.queueLocked(ctx, n, pend); err != nil {
		p.mu.Unlock()

		return nodeapi.CommandResult{}, err
	}

	p.mu.Unlock()

	return p.waitDispatched(ctx, n, pend)
}

// dispatchBound atomically chooses between the exact lease holder and absence
// already settled in the ledger, then fences a destroy to the holder's incarnation.
func (p *Plane) dispatchBound(
	ctx context.Context,
	nodeName, leaseID string,
	leaseEpoch int64,
	outcome alloc.Phase,
	pend *pending,
) (nodeapi.CommandResult, string, bool, error) {
	p.mu.Lock()
	p.expireStaleLocked()
	if _, pending := p.registering[nodeName]; pending {
		p.mu.Unlock()

		return nodeapi.CommandResult{}, "", false, nil
	}
	owner, owned := p.owners[leaseID]

	// A COMPLETION THAT CANNOT REACH ITS HOLDER CAN ONLY CORRECT, NEVER SETTLE,
	// and there are three ways not to reach one. The record names the process
	// that was handed the launch and a REPLACEMENT is refused the destroy
	// because it truthfully knows nothing — right, and it left this completion
	// with nowhere to go: the record is never dropped by a re-registration, so
	// the bound destroy answered "holder unavailable" for as long as the control
	// plane ran, while the listener renewed the lease and it never expired. A
	// holder nobody REPLACED — the host is simply gone — is the same shape
	// without the replacement. And a lease this plane holds NO RECORD for,
	// because a control-plane restart forgot it and the host's inventory has not
	// re-adopted it, used to be settled from this plane's CACHED inventory
	// snapshot, which has no ordering relationship to the lease's quarantine: a
	// snapshot taken before a build became visible and never refreshed — every
	// later listing failed — would settle the lease under a running build. That
	// was the one-observation-plus-a-clock shape the compute barrier removed,
	// one seam over.
	//
	// So none of the three settles anything itself: the host's ordinary
	// inventory reconciliation, a fresh observation taken after the grace, or an
	// operator's forced release settles the lease, and this only corrects a
	// provisional verdict to GitHub's. An open lease — renewed by a superseded
	// process still draining, or by a replacement that adopted the build —
	// answers "holder unavailable" exactly as before.
	//
	// THE RECORD ENDS WITH THE LEASE. MayMutateLease reads it to keep a
	// superseded process entitled to renew and release what it holds, so it
	// stays while the lease is open; once the ledger says the lease is terminal
	// nothing can be entitled to anything about it, and the record would
	// otherwise live for the plane's lifetime, one per job whose holder died.
	// The wire answers a superseded process asking about a terminal lease with
	// the ledger's truth, so dropping the record cannot strand its drain.
	n := p.nodes[nodeName]
	unreachable := !owned || n == nil || p.holderReplacedLocked(nodeName, owner)
	if unreachable {
		if p.registrar == nil {
			p.mu.Unlock()

			return nodeapi.CommandResult{}, "", false, nil
		}

		settled, err := p.registrar.SettleCompletionOnTerminalLease(
			ctx, leaseID, leaseEpoch, outcome)
		if err == nil && settled && owned {
			delete(p.owners, leaseID)
		}
		p.mu.Unlock()

		if err != nil {
			return nodeapi.CommandResult{}, "", false, err
		}

		return nodeapi.CommandResult{}, "", settled, nil
	}

	if owner.node != nodeName || n.incarnation != owner.incarnation {
		p.mu.Unlock()

		return nodeapi.CommandResult{}, "", false, nil
	}

	// AN ADOPTION OF WHAT THE PROCESS DOES NOT REPORT IS THE LEDGER'S GUESS, and its
	// answer would be no evidence while a claim may still be on its way. A report it
	// could not make is not a report of the lease.
	if owner.requestID == 0 && (!n.inventoryKnown || !n.inventory[leaseID]) &&
		p.now().Before(p.firstRegistered.Add(custodyClaimWindow)) {
		p.mu.Unlock()

		return nodeapi.CommandResult{}, "", false, nil
	}
	pend.expectedIncarnation = owner.incarnation

	if err := p.queueLocked(ctx, n, pend); err != nil {
		p.mu.Unlock()

		return nodeapi.CommandResult{}, "", false, err
	}

	p.mu.Unlock()

	res, err := p.waitDispatched(ctx, n, pend)

	return res, owner.incarnation, false, err
}

// holderReplacedLocked reports whether a lease's recorded holder is a process
// other than the one this node's commands currently reach.
//
// WHAT IT SAYS IS NARROW: dead, or superseded and still draining what it holds.
// It cannot tell those apart and nothing here needs it to — the caller only
// asks the ledger whether something ELSE has already settled the lease, and a
// draining process keeps its lease renewed and open. An empty current
// incarnation is a host that presented none, and answers false; so does a
// record naming another host, which the caller refuses on its own.
func (p *Plane) holderReplacedLocked(nodeName string, owner leaseOwner) bool {
	n := p.nodes[nodeName]
	if n == nil || owner.node != nodeName {
		return false
	}

	return n.incarnation != "" && n.incarnation != owner.incarnation
}

// queueLocked makes a command reachable by a node, charging the launch fence.
//
// THE FENCE AND THE APPEND MUST BE ONE ACT, and that is why this writes to the
// ledger while holding p.mu — which nothing else on the hot path does lightly.
// What matters is that no other queueing can interleave between them; the order
// of the two statements BELOW does not, and saying otherwise would be a rule
// whose stated reason is untrue. Mutation testing established that: swapping
// them changes no behaviour, because a poller needs p.mu to take anything and
// cannot run until this critical section ends either way.
//
// WHAT WOULD BREAK IT IS MOVING THE BUMP OUT OF THIS FUNCTION. A compute barrier
// captures a host's dispatch generation WITHOUT the mutex and then queues its
// inventory command with it; the acknowledgement is accepted only if that number
// has not moved. Bump outside the lock and a launch can advance the generation,
// block before appending, let a barrier read the new value and queue itself
// AHEAD — and the barrier's answer, taken before the launch runs, still looks
// current. The host is reported clear with a launch about to start on it. Inside
// the lock there is no such window: a generation the barrier can observe belongs
// to a launch that is already in the queue ahead of it.
//
// So the protection is structural — the `Locked` suffix, and the fact that both
// call sites hold p.mu across it. A crash between the two statements
// over-invalidates, costing one barrier round, which is the direction to fail in.
//
// ONLY A LAUNCH TAKES IT. A destroy, sweep, tend or inventory cannot create
// compute, and charging them would void proofs for nothing.
func (p *Plane) queueLocked(ctx context.Context, n *node, pend *pending) error {
	// A LAUNCH WITHDRAWN BEFORE IT ARRIVED is refused here, queued nowhere and fenced
	// nowhere: nothing started (withdrawQueuedLaunch).
	if pend.cmd.Kind == nodeapi.CommandLaunch && pend.cmd.Lease != nil {
		if _, withdrawn := p.withdrawnLaunches[pend.cmd.Lease.ID]; withdrawn {
			delete(p.withdrawnLaunches, pend.cmd.Lease.ID)

			return fmt.Errorf("%w: lease %s, before it was queued for node %s",
				dispatch.ErrWithdrawn, pend.cmd.Lease.ID, n.name)
		}
	}

	if pend.cmd.Kind == nodeapi.CommandLaunch && p.registrar != nil {
		if _, err := p.registrar.BumpDispatch(ctx, n.name); err != nil {
			// THE LAUNCH FAILS RATHER THAN GOING OUT UNFENCED, the same answer a
			// failed Bind gives. Nothing has been queued, so nothing started, and
			// the caller may release the lease with a clear conscience.
			return fmt.Errorf(
				"%w: could not advance the launch fence of node %s, so this launch was not sent: %w",
				ErrNoNode, n.name, err)
		}
	}

	n.queue = append(n.queue, pend)

	// Non-blocking, because the channel is a signal rather than a queue: a node
	// already awake will drain everything, and one that is not will find the work
	// on its next poll.
	select {
	case n.waiting <- struct{}{}:
	default:
	}

	return nil
}

func (p *Plane) waitDispatched(
	ctx context.Context,
	n *node,
	pend *pending,
) (nodeapi.CommandResult, error) {
	timer := time.NewTimer(p.commandTimeout)
	defer timer.Stop()

	select {
	case res := <-pend.done:
		return res, nil
	case <-ctx.Done():
		return p.settle(n, pend, ctx.Err())
	case <-timer.C:
		return p.settle(n, pend,
			fmt.Errorf("node %s did not answer within %s", n.name, p.commandTimeout))
	}
}

// settle decides what a timed-out wait actually means.
//
// THE ANSWER MAY HAVE ARRIVED WHILE WE WERE WAKING UP, and treating that as a
// timeout was a way to lose a launch. Both branches are live at once: the timer
// fires, and Result takes the mutex first — deletes the inflight entry, sends
// the answer, and replies 204 to a node that is now certain its report landed.
// The timeout branch then declared custody to the listener, which stopped
// heartbeating. Nobody was holding the lease, the container was running, and
// both sides believed the other had it.
//
// Draining happens UNDER THE MUTEX, which is what makes it exact rather than
// hopeful: Result sends on this channel while holding the same lock, so once
// this goroutine holds it either the send has completed or it has not started.
// There is no third state to lose a result in.
func (p *Plane) settle(n *node, pend *pending, cause error) (nodeapi.CommandResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	select {
	case res := <-pend.done:
		return res, nil
	default:
	}

	return nodeapi.CommandResult{}, p.abandonLocked(n, pend, cause)
}

// abandon stops waiting for a command and says what that means.
//
// WHETHER IT WAS DELIVERED IS THE WHOLE QUESTION. A command still sitting in the
// queue never reached a node, so nothing started and the caller is told plainly.
// One already handed over may be running, and the only safe answer is custody —
// the same answer the in-process runner gives when it cannot confirm a launch
// failed cleanly.
func (p *Plane) abandonLocked(n *node, pend *pending, cause error) error {
	if pend.delivered {
		delete(n.inflight, pend.cmd.ID)

		// REMEMBERED, whatever it was. For a LAUNCH this is the moment the lease
		// changes hands: the listener is about to be told the node has custody and
		// will stop heartbeating, so a launch that later succeeds must learn it now
		// owns what it started. For a DESTROY it is the opposite and just as
		// necessary — a late success is the only proof the compute is gone, and
		// discarding it left the plane reporting custody forever for a container
		// that had already been removed.
		n.rememberAbandoned(pend.cmd, pend.incarnation, p.now(), pend.ownersBefore)

		if pend.cmd.Kind == nodeapi.CommandLaunch {
			return fmt.Errorf("%w: %w, so whether compute started is unknown",
				dispatch.ErrCustody, cause)
		}

		return cause
	}

	for i, queued := range n.queue {
		if queued == pend {
			n.queue = append(n.queue[:i], n.queue[i+1:]...)

			break
		}
	}

	if pend.cmd.Kind == nodeapi.CommandLaunch {
		return fmt.Errorf("%w: %w before any node took the command, so nothing started",
			ErrNoNode, cause)
	}

	return cause
}

// commandID mints an identifier for one command.
//
// Random rather than sequential: a node reconnecting to a RESTARTED control
// plane must not be able to answer a fresh command with a stale result because
// the counter began again at one.
func commandID() (string, error) {
	var raw [16]byte

	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("nodeplane: mint a command id: %w", err)
	}

	return hex.EncodeToString(raw[:]), nil
}

// Compile-time proof that a remote node is substitutable for a local one. If
// dispatch.Runner grows a method, this fails here rather than at the wiring.
var _ dispatch.Runner = (*Runner)(nil)

// And that it can take back a launch no node has taken.
var _ dispatch.LaunchWithdrawer = (*Runner)(nil)

var _ = errors.Is

// WireCacheAuthority is the wire's shape of an authority, or nil for the zero
// value, which authorises nothing and need not travel.
func WireCacheAuthority(a dispatch.CacheAuthority) *nodeapi.CacheAuthority {
	if a == (dispatch.CacheAuthority{}) {
		return nil
	}

	return &nodeapi.CacheAuthority{
		LeaseID: a.LeaseID, JobID: a.JobID, RunID: a.RunID, Owner: a.Owner,
		Repository: a.Repository, Event: a.Event, Ref: a.Ref, BaseRef: a.BaseRef,
		DefaultRef: a.DefaultRef, Proven: a.Proven, WriteOwnRef: a.WriteOwnRef,
		PublishDefault: a.PublishDefault, Provisional: a.Provisional,
	}
}

// dockerTierNamesVerified reports whether a launch on this backend runs a Docker image
// named `@verified`. On any other backend the same spelling means something else.
func dockerTierNamesVerified(tier config.Tier, selected config.ProviderKind) bool {
	return selected == config.ProviderDocker && tier.NamesDockerVerified()
}

// tartTierNamesVerified reports whether a launch on this backend boots a Tart image
// named `@verified`. On any other backend the same spelling means something else.
func tartTierNamesVerified(tier config.Tier, selected config.ProviderKind) bool {
	return selected == config.ProviderTart && tier.NamesTartVerified()
}
