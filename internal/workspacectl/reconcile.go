package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// goldens carries every golden the ledger still has something to do for one step.
func (c *Controller) goldens(ctx context.Context) error {
	goldens, err := c.alloc.UnsettledGoldens(ctx)
	if err != nil {
		return err
	}

	var errs []error

	building := map[string]bool{}

	for idx := range goldens {
		g := &goldens[idx]
		var err error

		if g.State == workspace.GoldenBuilding {
			building[g.BuilderCompute] = true
		}

		switch g.State {
		case workspace.GoldenBuilding:
			err = c.build(ctx, *g)
		case workspace.GoldenPublishing:
			err = c.publish(ctx, *g)
		case workspace.GoldenRetired:
			if err = c.alloc.BeginGoldenRemoval(ctx, g.ID); errors.Is(err, alloc.ErrWorkspaceRefused) {
				err = nil
			}
		case workspace.GoldenRemoving:
			err = c.remove(ctx, *g)
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("golden %s: %w", g.ID, err))
		}
	}

	// A BUILD THAT ENDED, failed or captured, has its tokens revoked and is forgotten.
	c.settleBuildTokens(building)

	return errors.Join(errs...)
}

// build starts a golden's builder, captures it once it runs, and records the
// evidence only from the node process that took the builder's launch.
func (c *Controller) build(ctx context.Context, g workspace.Golden) error {
	b, err := c.alloc.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		return err
	}

	switch b.Phase {
	case workspace.PhaseLaunching:
		// A BUILD HANDED TO A PROCESS SINCE REPLACED IS NEVER HANDED TO ANOTHER: its
		// evidence is accepted only from the process that took its launch, and a
		// replacement that found that VMM running would vouch for compute it never
		// started. The golden fails, and its builder is stopped on proof.
		if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok && b.HolderIncarnation != "" &&
			target.Incarnation != b.HolderIncarnation {
			return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"the node process its launch was handed to was replaced before the launch was answered")
		}

		return c.launchBuild(ctx, g, b)

	case workspace.PhasePlaced:
		return c.launchBuild(ctx, g, b)

	case workspace.PhaseRunning:
	default:
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(b.Node)
	if !ok {
		return nil
	}

	// A BUILD WHOSE PROCESS WAS REPLACED CAN NEVER BE CAPTURED: its evidence is
	// accepted only from the process that took the launch, and the capture is fenced
	// to it. The golden fails, and its builder is stopped like any compute nothing
	// waits for.
	if target.Incarnation != b.HolderIncarnation {
		c.log.Warn("a golden's build was started by a node process that has since been replaced; the "+
			"build fails and its builder is stopped", "golden", g.ID, "builder", b.ID, "node", b.Node)

		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"the node process that started its builder was replaced before it was captured")
	}

	capture := nodeapi.WorkspaceCommand{Compute: b.ID, Provider: b.Provider, Snapshot: g.Snapshot, Scope: g.Scope}
	dispatch := nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider}

	// AN APPLICATION'S BUILD IS CAPTURED ONLY AT ITS HOLD, claiming the application it was
	// admitted for, and only clearing every token its node recorded pushed to the guest, each
	// proved revoked or past its expiry (#518); its node takes no capture that does not.
	if g.Application != "" {
		ready, cleared, err := c.heldAndCleared(ctx, g, b)
		if err != nil || !ready {
			return err
		}

		capture.Application, capture.ClearedTokens = applicationOf(g), cleared
		dispatch.MinWire = nodeapi.VersionApplicationStarts
	}

	res, incarnation, err := c.Ask(ctx, b.Node, nodeapi.CommandGoldenCapture, capture, dispatch)
	if err != nil {
		return err
	}

	// EVIDENCE TRAVELS WITH A CAPTURE THAT PUBLISHED, durable or not yet: a restore
	// can already find it, so the record is written either way.
	if res.Workspace.Evidence == nil {
		return fmt.Errorf("capture of %s on %s: %s", b.ID, b.Node, res.Error)
	}

	ev := *res.Workspace.Evidence

	// ITS COMPONENTS ONLY FROM A PROCESS WHOSE PAIRING CARRIES THEM (#1230): one below
	// VersionGoldenComponents never says them, so whatever its answer holds is not its word.
	var components *[]string
	if target.Wire >= nodeapi.VersionGoldenComponents {
		components = res.Workspace.GoldenComponents
	}

	err = c.alloc.RecordGoldenEvidenceWith(ctx, b.ID, b.Epoch, incarnation, c.deployment, workspace.GoldenEvidence{
		Deployment: ev.Deployment, Builder: ev.Builder, Scope: ev.Scope, Disk: ev.Disk,
		Fingerprint: ev.Fingerprint, Record: ev.Record, State: ev.State, Memory: ev.Memory,
	}, knownComponents(components))
	if errors.Is(err, alloc.ErrEvidenceRefused) {
		c.log.Error("refused a golden's evidence; the build fails and its builder is stopped",
			"golden", g.ID, "builder", b.ID, "node", b.Node, "error", err)

		return errors.Join(err, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, err.Error()))
	}

	return err
}

// launchBuild asks a golden build's host to start it: an application's through its own
// launch, which brings its stack up in the guest.
func (c *Controller) launchBuild(ctx context.Context, g workspace.Golden, b workspace.Compute) error {
	if g.Application != "" {
		return c.launchApplicationBuild(ctx, g, b)
	}

	_, err := c.Launch(ctx, b, nodeapi.CommandGoldenBuild,
		nodeapi.WorkspaceCommand{Image: g.Image, VCPU: g.VCPU, Memory: g.Memory})

	return err
}

// publish shares a golden through its store, stops its builder, and publishes it
// once the builder is proved gone: the VMM a golden came from never runs again.
func (c *Controller) publish(ctx context.Context, g workspace.Golden) error {
	b, err := c.alloc.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		return err
	}

	if b.Phase.Charged() {
		if _, ok := c.wire.WorkspaceTargetOf(g.Node); ok {
			res, _, err := c.Ask(ctx, g.Node, nodeapi.CommandGoldenShare, nodeapi.WorkspaceCommand{
				Snapshot: g.Snapshot, Golden: goldenEvidence(g),
			}, nodeplane.WorkspaceDispatch{})
			if err != nil || !res.OK {
				// SHARING ONLY LETS ANOTHER HOST FETCH IT: the golden is restorable where
				// it was captured either way, and only there until a later share succeeds.
				c.log.Warn("could not share a golden through its store; only its own host restores it until a "+
					"later pass shares it", "golden", g.ID, "error", resultErr(res, err))
			} else if err := c.alloc.MarkGoldenShared(ctx, g.ID); err != nil {
				return err
			}
		}

		return c.Stop(ctx, b)
	}

	return c.alloc.PublishGolden(ctx, g.ID)
}

// remove takes a retired golden off every host that holds it, and then reclaims its
// family from its store, recording it removed only on each proof.
func (c *Controller) remove(ctx context.Context, g workspace.Golden) error {
	copies, err := c.alloc.GoldenCopies(ctx, g.ID)
	if err != nil {
		return err
	}

	left := 0

	for node, st := range copies {
		if st == workspace.CopyRemoved {
			continue
		}

		left++

		if _, ok := c.wire.WorkspaceTargetOf(node); !ok {
			// A HOST AN OPERATOR DECOMMISSIONED TOOK ITS COPY WITH IT, on the operator's
			// word, which is what a decommission is; a host merely out of contact is
			// waited for.
			gone, err := c.alloc.NodeDecommissioned(ctx, node)
			if err != nil {
				return err
			}

			if gone {
				if err := c.alloc.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyRemoved); err != nil {
					return err
				}

				left--
			}

			continue
		}

		res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenRemove, nodeapi.WorkspaceCommand{
			Snapshot: g.Snapshot, Golden: goldenEvidence(g),
		}, nodeplane.WorkspaceDispatch{})
		if err != nil {
			return err
		}

		if !res.OK && !res.Workspace.Absent {
			return fmt.Errorf("remove the copy on %s: %s", node, res.Error)
		}

		if err := c.alloc.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyRemoved); err != nil {
			return err
		}

		left--
	}

	if left > 0 {
		return nil
	}

	node, ok := c.storeNode(ctx, g.StoreID, false, nodeapi.VersionWorkspaces)
	if !ok {
		return nil
	}

	res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenReclaim,
		nodeapi.WorkspaceCommand{Builders: []string{g.BuilderCompute}}, nodeplane.WorkspaceDispatch{})
	if err != nil {
		return err
	}

	if !res.OK || !slices.Contains(res.Workspace.Reclaimed, g.BuilderCompute) {
		return fmt.Errorf("reclaim its family on %s: %s", node, res.Error)
	}

	return c.alloc.FinishGoldenRemoval(ctx, g.ID)
}

// storeNode is a host registered now whose golden store is store, and that runs
// workspaces when runs is set (a workspace's storage is discarded only by one).
func (c *Controller) storeNode(ctx context.Context, store string, runs bool, minWire int) (string, bool) {
	if store == "" {
		return "", false
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return "", false
	}

	for _, n := range nodes {
		if n.Store != store || n.Wire < minWire || (runs && !n.Runs) {
			continue
		}

		if _, ok := c.wire.WorkspaceTargetOf(n.Name); ok {
			return n.Name, true
		}
	}

	return "", false
}

// settleWithoutDiscard finishes a destroy on a proof that needs no discard, when the
// ledger holds one, and answers whether it did; a refusal leaves it to the discard.
func (c *Controller) settleWithoutDiscard(ctx context.Context, ws workspace.Workspace, store string) (bool, error) {
	var proof workspace.DestroyProof

	dispatched, err := c.alloc.WorkspaceDispatched(ctx, ws.ID)
	if err != nil {
		return false, err
	}

	switch {
	case !dispatched && ws.ForkedFrom == "":
		proof = workspace.DestroyNeverDispatched
	case store != "":
		lost, err := c.alloc.StoreAcknowledgedLost(ctx, store)
		if err != nil || !lost {
			return false, err
		}

		proof = workspace.DestroyStoreLost
	default:
		return false, nil
	}

	err = c.alloc.FinishDestroy(ctx, ws.ID, ws.Epoch, proof)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		// A HOST OF ITS STORE REMAINS, or a start of it was not store-checked: the
		// discard settles it.
		return false, nil
	}

	return false, err
}

// discardHost is a host in contact on store that can take a checkout's discard: at the
// discard's wire, drained or not, since a drain refuses new work and not the end of old.
func (c *Controller) discardHost(ctx context.Context, store string) (string, bool) {
	if store == "" {
		return "", false
	}

	hosts, err := c.alloc.StoreHosts(ctx, store)
	if err != nil {
		return "", false
	}

	for _, h := range hosts {
		if h.Wire < nodeapi.VersionWorkspaceStore {
			continue
		}

		if target, ok := c.wire.WorkspaceTargetOf(h.Name); ok && target.Wire >= nodeapi.VersionWorkspaceStore {
			return h.Name, true
		}
	}

	return "", false
}

// discardsElsewhere says whether a checkout's discard is asked of another host of its
// store than node, the last that ran it: node now registers another store, or is not in
// contact, or speaks a wire below the discard's. Once every VMM of the workspace is
// proved gone, any host of the store discards, and the discard names the store, so the
// host asked checks it.
func (c *Controller) discardsElsewhere(ctx context.Context, node, store string) bool {
	if moved, ok := c.nodeOnOtherStore(ctx, node, store); ok {
		if moved {
			return true
		}
	}

	target, ok := c.wire.WorkspaceTargetOf(node)

	return !ok || target.Wire < nodeapi.VersionWorkspaceStore
}

// nodeOnOtherStore says whether node, placeable now, registers a store other than
// store; false with ok false when it is not placeable, which the discard's own check
// answers for.
func (c *Controller) nodeOnOtherStore(ctx context.Context, node, store string) (bool, bool) {
	if node == "" || store == "" {
		return false, false
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return false, false
	}

	for _, n := range nodes {
		if n.Name == node {
			return n.Store != store, true
		}
	}

	return false, false
}

// workspaces carries every open workspace's explicit request one step further.
func (c *Controller) workspaces(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range open {
		ws := &open[idx]
		var err error

		switch {
		case ws.GuardedRemoval() && ws.State != workspace.StateDestroying:
			// ITS OWNER'S REMOVAL WITHOUT DISCARD, begun only on a saved checkout (#1039).
			err = c.removeSaved(ctx, *ws)
		case ws.Request == workspace.RequestDestroy && ws.State != workspace.StateDestroying:
			err = c.alloc.BeginDestroy(ctx, ws.ID, ws.Epoch)
		case ws.State == workspace.StateDestroying:
			err = c.destroy(ctx, *ws)
		case ws.State == workspace.StateRunning && ws.Request == workspace.RequestSuspend,
			ws.State == workspace.StateSuspending:
			err = c.suspend(ctx, *ws)
		case ws.State == workspace.StateSuspended && ws.Request == workspace.RequestResume:
			// BEFORE THE GENERATION IS CLAIMED, which spends it: a resume the configuration
			// would refuse waits, its suspension still eligible, until the configuration
			// covers it again or the request is withdrawn. Its golden's coding agents' hosts
			// are judged with it, as its start will judge them.
			_, refused, rerr := c.startNetwork(ctx, *ws)
			if rerr != nil {
				err = rerr

				break
			}

			if refused != nil {
				c.log.Warn("a workspace's resume waits: its start would be refused now", "workspace", ws.ID,
					"error", refused)

				break
			}

			_, _, err = c.alloc.BeginResume(ctx, ws.ID, ws.Epoch)
			if errors.Is(err, alloc.ErrNoCapacity) {
				c.log.Warn("a workspace's resume waits for room on the host that holds its generation",
					"workspace", ws.ID, "error", err)

				err = nil
			}
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("workspace %s: %w", ws.ID, err))
		}
	}

	return errors.Join(errs...)
}

// suspend asks a running workspace's host to capture a generation and then stop its
// VMM, asking again with the same generation until an answer proves where it got.
func (c *Controller) suspend(ctx context.Context, ws workspace.Workspace) error {
	var gen workspace.Generation

	// begun is a generation this pass began, which no node was ever asked to write.
	begun := false

	if ws.State == workspace.StateRunning {
		g, err := c.alloc.BeginSuspend(ctx, ws.ID, ws.Epoch)
		if err != nil {
			return err
		}

		gen, begun = g, true
	} else {
		gens, err := c.alloc.Generations(ctx, ws.ID)
		if err != nil {
			return err
		}

		found := false

		for i := len(gens) - 1; i >= 0; i-- {
			if gens[i].State == workspace.GenerationWriting || gens[i].State == workspace.GenerationComplete {
				gen, found = gens[i], true

				break
			}
		}

		if !found {
			return nil
		}
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, gen.SourceCompute)
	if err != nil {
		return err
	}

	if !cmp.Phase.Charged() {
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// ONLY TO A PROCESS THAT SEALS WHAT IT CAPTURES (#514): placement asked for one at the
	// wire, and a node registered lower since waits, since an earlier ask may have reached
	// it and only "never asked" would let the suspend be undone here.
	if target.Wire < nodeapi.VersionSealedSuspends {
		// ONE THIS PASS BEGAN WAS NEVER ASKED, and is undone, the workspace running on.
		if begun {
			current, err := c.alloc.Workspace(ctx, ws.ID)
			if err != nil {
				return err
			}

			return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true,
				fmt.Sprintf("its node speaks wire %d, below the %d a sealed suspend is sent at", target.Wire,
					nodeapi.VersionSealedSuspends))
		}

		c.log.Warn("a suspend waits: its node no longer speaks the wire a sealed suspend is sent at",
			"workspace", ws.ID, "compute", cmp.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// ITS KEY ON THE COMMAND ALONE (#514), made outside any transaction, before anything is
	// recorded of the suspend's home: a key that cannot be had now is a suspend asked again
	// next pass, with the same generation.
	var keyed nodeapi.WorkspaceCommand

	err = c.withGenerationKey(ctx, ws.ID, true, &keyed)

	switch {
	case errors.Is(err, ErrNoSealingKey) && begun:
		// NEVER ASKED, SO NOTHING STOPPED: a generation this pass began was never sent to a
		// node, so the suspend is undone and the workspace runs on. ONE BEGUN BEFORE may have
		// been sent by an earlier billet, which sent none with a key, and waits below for a
		// sealing key and its node's answer.
		current, cerr := c.alloc.Workspace(ctx, ws.ID)
		if cerr != nil {
			return cerr
		}

		return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true, err.Error())
	case err != nil:
		return fmt.Errorf("suspend of workspace %s waits for its generation key: %w", ws.ID, err)
	}

	// ITS OWNER'S HOME NAMED, so its node writes it back before the capture, keeping its
	// agent (#1316): sent only to a process that settles one, since an older one refuses a
	// suspend naming a home, and recorded as a destroy's is either way. A hint: one that
	// cannot be read now goes without, and what becomes of it is could-not-tell.
	home, err := c.namedHome(ctx, cmp, target.Wire)
	if err != nil {
		c.log.Warn("a suspend goes without naming its home, which could not be read", "compute", cmp.ID,
			"error", err)

		home = nil

		c.setHome(ctx, ws.ID, cmp, nodeapi.HomeUnanswered)
	}

	sent := home
	if target.Wire < nodeapi.VersionHomeSettle {
		sent = nil
	}

	c.homeUnanswered(ctx, ws.ID, cmp, sent)

	body := nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Generation: gen.ID, Home: sent,
	}

	body.GenerationKeyID, body.GenerationKey = keyed.GenerationKeyID, keyed.GenerationKey

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceSuspend, body,
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider})
	if err != nil {
		return err
	}

	// WHAT THE NODE SAID IS RECORDED AND LOGGED BELOW, and never with the key it was sent.
	res.Error = scrubbedCommand(res.Error, body)

	if res.Workspace.Aborted {
		// AN ABORTED SUSPEND STOPPED NOTHING: what its home held before is what it holds.
		c.keepHome(ctx, ws)

		current, err := c.alloc.Workspace(ctx, ws.ID)
		if err != nil {
			return err
		}

		return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true, res.Error)
	}

	if !res.OK || res.Workspace.Generation == nil {
		// COULD-NOT-TELL: the next pass asks again with the same generation, which the
		// node answers idempotently.
		return fmt.Errorf("suspend on %s did not answer: %s", cmp.Node, res.Error)
	}

	ev := *res.Workspace.Generation

	if gen.State == workspace.GenerationWriting {
		evidence := workspace.GenerationEvidence{
			Workspace: ev.Workspace, Generation: ev.Generation, Source: ev.Source, Fingerprint: ev.Fingerprint,
			Record: ev.Record, State: ev.State, Memory: ev.Memory, SystemSnap: ev.SystemSnap, VolumeSnap: ev.VolumeSnap,
		}

		// EVIDENCE CARRYING THE KEY IT WAS SENT IS NEVER RECORDED (#514): refused as any
		// evidence the ledger refuses, and quoted nowhere.
		var err error
		if echoesKey(evidence, body.GenerationKey) {
			err = fmt.Errorf("%w: the node's evidence carries the generation key it was sent", alloc.ErrEvidenceRefused)
		} else {
			err = c.alloc.CompleteGeneration(ctx, gen.ID, evidence)
		}

		if err != nil {
			// EVIDENCE THE LEDGER REFUSES IS NO GENERATION, and a VMM the node proved
			// stopped is still gone: it is released on that proof, which leaves the
			// generation unwritten and the workspace needing recovery, rather than held
			// charged for a VMM that is not there. Any other failure is asked again.
			if !errors.Is(err, alloc.ErrEvidenceRefused) || !res.Workspace.Stopped {
				return err
			}

			c.log.Warn("a suspend's evidence was refused and its VMM stopped; the workspace needs recovery",
				"workspace", ws.ID, "generation", gen.ID, "error", err)
		}
	}

	if !res.Workspace.Stopped {
		return nil
	}

	if err := c.recordHome(ctx, ws.ID, cmp, home, target.Wire, res.Workspace); err != nil {
		return err
	}

	return c.alloc.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofTeardownStopped, "")
}

// destroy stops every compute a workspace being destroyed holds, each released on
// its own proof, and then discards its storage on the hosts that hold it.
func (c *Controller) destroy(ctx context.Context, ws workspace.Workspace) error {
	computes, err := c.alloc.WorkspaceComputesOf(ctx, ws.ID)
	if err != nil {
		return err
	}

	charged := false

	var errs []error

	for idx := range computes {
		cmp := &computes[idx]
		if !cmp.Phase.Charged() {
			continue
		}

		charged = true

		if err := c.Stop(ctx, *cmp); err != nil {
			errs = append(errs, err)
		}
	}

	if charged {
		return errors.Join(errs...)
	}

	gens, err := c.alloc.Generations(ctx, ws.ID)
	if err != nil {
		return err
	}

	byNode := map[string][]string{}
	for idx := range gens {
		g := &gens[idx]
		byNode[g.Node] = append(byNode[g.Node], g.ID)
	}

	volumeNode, store := "", ""
	if len(computes) > 0 {
		volumeNode, store = computes[len(computes)-1].Node, computes[len(computes)-1].StoreID
	}

	// SETTLED WITHOUT A DISCARD ONLY ON A PROOF THE LEDGER HOLDS (#1085), which
	// FinishDestroy reads in its own transaction and refuses while a host of the store
	// remains, which is then asked to discard: no start of it was ever handed to a host,
	// so it has no checkout; or its store is acknowledged lost, and the discard is never
	// performed. A generation is settled by a discard alone.
	if len(gens) == 0 {
		if settled, err := c.settleWithoutDiscard(ctx, ws, store); settled || err != nil {
			return err
		}
	}

	// THE CHECKOUT IS DISCARDED BY A HOST OF ITS STORE (#1085): one whose last host now
	// registers another store is asked of a host of its own, and the discard names the
	// store either way, so a host that moved since is refused rather than believed.
	if c.discardsElsewhere(ctx, volumeNode, store) && len(byNode[volumeNode]) == 0 {
		if other, ok := c.discardHost(ctx, store); ok {
			delete(byNode, volumeNode)
			volumeNode = other
		}
	}

	if volumeNode != "" {
		if _, ok := byNode[volumeNode]; !ok {
			byNode[volumeNode] = nil
		}
	}

	for node, ids := range byNode {
		if _, ok := c.wire.WorkspaceTargetOf(node); !ok {
			// A HOST AN OPERATOR DECOMMISSIONED TOOK ITS GENERATIONS WITH IT: they were
			// files on it, and it is gone on the operator's word. The volume lives in the
			// store, so another host of that store discards it.
			gone, err := c.alloc.NodeDecommissioned(ctx, node)
			if err != nil || !gone {
				return err
			}

			other, ok := c.discardHost(ctx, computes[len(computes)-1].StoreID)
			if !ok {
				return nil
			}

			node, ids = other, nil
		}

		res, _, err := c.Ask(ctx, node, nodeapi.CommandWorkspaceDiscard, nodeapi.WorkspaceCommand{
			Workspace: ws.ID, Volume: ws.Volume, Generations: ids, Store: store,
		}, nodeplane.WorkspaceDispatch{MinWire: nodeapi.VersionWorkspaceStore})
		if err != nil {
			return err
		}

		if !res.OK {
			return fmt.Errorf("discard its storage on %s: %s", node, res.Error)
		}
	}

	return c.alloc.FinishDestroy(ctx, ws.ID, ws.Epoch, workspace.DestroyDiscarded)
}

// computes starts every compute lease placed for a workspace, asks again of one
// whose start was not proved either way, finishes a start that ran, and stops a
// builder or a compute nothing is waiting for.
func (c *Controller) computes(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaceComputes(ctx)
	if err != nil {
		return err
	}

	var errs []error

	ids := make(map[string]bool, len(open))

	for idx := range open {
		cmp := &open[idx]
		ids[cmp.ID] = true

		if err := c.compute(ctx, *cmp); err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	c.Forget(ids)

	return errors.Join(errs...)
}

func (c *Controller) compute(ctx context.Context, cmp workspace.Compute) error {
	// A BROWSER SESSION'S VMM IS ITS OWN CONTROLLER'S (internal/browserctl, #1022), which
	// starts, stops and proves it gone on a loop of its own: nothing a workspace's pass
	// decides is about it.
	if cmp.Kind == workspace.KindBrowserSession {
		return nil
	}

	if cmp.Kind == workspace.KindGoldenBuild {
		if cmp.Phase == workspace.PhaseRunning {
			if gone, err := c.Presence(ctx, cmp); err != nil || gone {
				return err
			}
		}

		g, err := c.alloc.Golden(ctx, cmp.GoldenID)
		if err != nil {
			return err
		}

		if g.State != workspace.GoldenBuilding && g.State != workspace.GoldenPublishing {
			return c.Stop(ctx, cmp)
		}

		return nil
	}

	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	// A SUSPENDING WORKSPACE'S VMM IS THE SUSPEND'S TO PROVE GONE: its generation is
	// made eligible by the proof the suspend's own answer carries, and an absence
	// proved here would invalidate a generation written but not yet acknowledged.
	// AND A GUARDED REMOVAL'S VMM IS ITS REMOVAL'S TO PROVE GONE (#1039): its node answers
	// whether it stopped it on a saved checkout, which an absence proved here would record
	// as a VMM ended for no reason, the workspace then needing recovery. (Presence asks only
	// a node registered here, as the removal does; a host that never comes back is ended by
	// an operator's assertion, as any workspace's is.)
	if cmp.Phase == workspace.PhaseRunning && ws.State != workspace.StateSuspending && !ws.GuardedRemoval() {
		if gone, err := c.Presence(ctx, cmp); err != nil || gone {
			return err
		}
	} else {
		c.ForgetAbsence(cmp.ID)
	}

	switch {
	case ws.State == workspace.StateDestroying:
		return nil
	case cmp.Phase == workspace.PhaseStopping:
		return c.Stop(ctx, cmp)
	case ws.State.Terminal() || ws.CurrentCompute != cmp.ID:
		return c.Stop(ctx, cmp)
	case ws.State == workspace.StateSuspending:
		return nil
	}

	if cmp.Phase == workspace.PhaseRunning {
		if ws.State == workspace.StateCreating || ws.State == workspace.StateResuming {
			return c.alloc.FinishStart(ctx, ws.ID, ws.Epoch, cmp.ID)
		}

		return nil
	}

	if cmp.Phase != workspace.PhasePlaced && cmp.Phase != workspace.PhaseLaunching {
		return nil
	}

	// A RESUME IS NEVER SENT TWICE. One sent before may have begun loading its
	// generation even though its answer was lost, and a generation runs at most once,
	// so the host is asked only whether the VMM runs: if it does, the resume
	// succeeded; if it positively does not, the VMM is stopped and released on proof
	// and the workspace needs recovery, its generation used.
	if ws.State == workspace.StateResuming && cmp.Phase == workspace.PhaseLaunching {
		return c.resumeAnswerLost(ctx, ws, cmp)
	}

	// A RESUMED START IS JUDGED FIRST, before anything else can end it: one a host took is
	// held while its process cannot be told, never stopped through that process.
	if ended, err := c.resumeOnlyWhereTold(ctx, ws, cmp); ended || err != nil {
		return err
	}

	network, refused, err := c.startNetwork(ctx, ws)
	if err != nil {
		return err
	}

	if refused != nil {
		return c.endStart(ctx, cmp, fmt.Errorf("workspace %s cannot be started: %w", ws.ID, refused))
	}

	// A FULL WORKSPACE'S LIST IS EVERY PUBLIC DESTINATION, AND THE HOST'S NETWORKS AND THE
	// OPERATOR'S DENY LIST ARE REFUSED TO EVERY WORKSPACE (#1320), which only a process at
	// VersionWorkspacePublic does, so none is placed below it (alloc.WorkspaceWireVersion). A
	// start whose host's process went older since waits for one that is not when it carries
	// what an older one would misread: a full level, started as a list of nothing, or a deny
	// list, dropped leniently.
	full := network.Level.Effective() == config.EgressFull
	deny := c.denied()
	needsPublicWire := full || len(deny) > 0

	body := nodeapi.WorkspaceCommand{
		Workspace: ws.ID, Volume: ws.Volume, Owner: ws.Owner, Organisation: ws.Organisation,
		Repository: ws.Repository, Store: cmp.StoreID,
		Network: &nodeapi.WorkspaceNetwork{Allow: network.Allow, PreviewPorts: network.PreviewPorts,
			Previews: c.previewURLs(ws.ID, network.PreviewPorts), Public: full, Deny: slices.Clone(deny)},
	}

	var kind nodeapi.CommandKind

	switch ws.State {
	case workspace.StateResuming:
		gen, err := c.alloc.Generation(ctx, cmp.GenerationID)
		if err != nil {
			return err
		}

		g, err := c.alloc.Golden(ctx, ws.GoldenID)
		if err != nil {
			return err
		}

		kind = nodeapi.CommandWorkspaceResume
		body.Image, body.VCPU, body.Memory = g.Image, g.VCPU, g.Memory
		body.GenerationEvidence = generationEvidence(gen.Evidence)

	case workspace.StateCreating:
		g, err := c.alloc.Golden(ctx, ws.GoldenID)
		if err != nil {
			return err
		}

		// A FETCH IS ASKED ONLY FOR A START NOT YET HANDED TO ITS HOST, OF A GOLDEN ITS
		// STORE SHARES. One already handed over is answered by the host itself (already
		// started, or the golden absent, which refuses it), and an unshared golden has
		// no copy in the store to fetch: neither may wait on a fetch that cannot happen.
		if cmp.Phase == workspace.PhasePlaced && g.Shared {
			if ready, err := c.EnsureGolden(ctx, cmp.Node, g); err != nil || !ready {
				return err
			}
		}

		kind = nodeapi.CommandWorkspaceLaunch
		body.Image, body.VCPU, body.Memory = g.Image, g.VCPU, g.Memory
		body.Snapshot, body.Golden = g.Snapshot, goldenEvidence(g)

		if ws.ForkedFrom != "" {
			view, ready, err := c.forkView(ctx, ws)
			if err != nil || !ready {
				return err
			}

			kind = nodeapi.CommandWorkspaceFork
			body.View, body.ViewWorkspace, body.ViewSnap, body.Branch = view.ID, view.WorkspaceID, view.Snap, ws.Branch
		}

	default:
		return nil
	}

	// ITS REPOSITORY TOKEN, MINTED ONLY NOW (#1001): once the golden and the fork's view
	// are ready, so no token is minted for a start that then waits on either, and only
	// for a host that can take it. A start GitHub has not answered about waits for it; one
	// whose owner GitHub refused goes ahead without one, and says so.
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// THE PROCESS READ NOW DECIDES THE START, as it decides what the start carries: one that
	// went older since the check above holds the start for the next pass to judge, before
	// anything is minted for it.
	if ws.ConversationResumed && ws.State == workspace.StateCreating && target.Wire < ResumeWire {
		return nil
	}

	if needsPublicWire && target.Wire < nodeapi.VersionWorkspacePublic {
		c.log.Warn("a workspace's start waits for its host's node to apply a full egress or the deny list",
			"workspace", ws.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// A RESUME ONLY TO A PROCESS THAT OPENS A SEALED GENERATION (#514): one registered lower
	// since placement waits, its generation held, and nothing is unwrapped or minted for it.
	if kind == nodeapi.CommandWorkspaceResume {
		if target.Wire < nodeapi.VersionSealedSuspends {
			return nil
		}

		// A RESUME WAITS FOR ITS KEY, holding its generation, as it waits for its home: it
		// runs at most once, and a key that cannot be had now may be had next pass. ONE
		// THAT HAS NONE NEVER OPENS, and its start is ended.
		switch err := c.withGenerationKey(ctx, ws.ID, false, &body); {
		case errors.Is(err, ErrNoGenerationKey):
			return c.endStart(ctx, cmp, fmt.Errorf("workspace %s cannot be resumed: %w", ws.ID, err))
		case err != nil:
			c.log.Warn("a resume waits: its workspace's generation key cannot be had", "workspace", ws.ID,
				"compute", cmp.ID, "error", err)

			return nil
		}
	}

	// A CREATE ASKED A TASK STARTS ONLY WHERE ITS AGENT IS TOLD IT (#1321): read on every
	// send of its launch, so a send again carries what the first did, and a ledger that
	// cannot say holds the start rather than starting an agent asked nothing.
	task, err := c.taskOf(ctx, ws, kind)
	if err != nil {
		return err
	}

	if task.Prompt != "" && target.Wire < nodeapi.VersionAgentPrompt {
		return nil
	}

	// A DISPATCHED START NO LONGER REFUSED LEAVES ITS HOLD, which is said again if it is held
	// again (#1380). Below the receiver's wire a refused one is never asked what it became: a
	// different machine registered under its node's name could answer it absent, so it is
	// held, its secrets' removal carried by the renewal, until its node is upgraded or it is
	// removed.
	if !c.tokensOf(cmp.ID).refused {
		delete(c.heldDispatched, cmp.ID)
	}

	deliveries, ready := c.startToken(ctx, ws, cmp, target)
	if !ready {
		return nil
	}

	// ITS SECRETS RIDE ITS TOKEN (#1008): the set when GitHub proved the owner and a token
	// goes with it, the empty set when the start goes ahead without one, and the start
	// waits when the set cannot be made now.
	proved := deliveries.Has(nodeapi.DeliveryRepositoryToken)

	// A RESUMED CONVERSATION IS NEVER CONTINUED BESIDE NOTHING OF ITS REPOSITORY: a create
	// that resumes one is cloned only beside a token, so one GitHub refused its owner is
	// ended, saying why.
	if ws.ConversationResumed && ws.State == workspace.StateCreating && !proved {
		return c.resumeWithoutClone(ctx, ws, cmp)
	}

	// NOR IS A SCHEDULED RUN'S AGENT ASKED ITS PROMPT BESIDE NOTHING OF ITS REPOSITORY
	// (#1321): one whose owner GitHub refused a token now would work, unattended, on a
	// checkout that holds nothing. A launch never sent is ended, saying why; one sent before,
	// whose answer is not known, may run with what it was sent, so it is never stopped here:
	// it is sent again asking nothing, and a guest that never had it starts asked nothing,
	// which its run fails.
	task, end := taskBesideToken(task, proved, cmp.Phase)
	if end {
		return c.endStart(ctx, cmp, fmt.Errorf("workspace %s is a scheduled run's, and GitHub gave its owner "+
			"no token for its repository, so its agent would be asked its prompt beside no checkout", ws.ID))
	}

	secrets, ready := c.secretsDelivery(ctx, ws, target, c.tokensOf(cmp.ID), proved)
	if !ready {
		return nil
	}

	if secrets != nil {
		deliveries = append(deliveries, *secrets)
	}

	// ITS OWNER'S HOME, MADE ONLY NOW (#513): a workspace never starts without it, so a
	// home that cannot be made now holds the start, and one that can never be made ends it.
	home, homeMade, ready, err := c.startHome(ctx, ws, cmp, target)

	switch {
	case err != nil && kind == nodeapi.CommandWorkspaceResume:
		// A RESUME HOLDS ITS GENERATION, which ending it would leave claimed by a start
		// that never ran: it waits, and goes on once its home can be made.
		c.log.Warn("a resume waits: its owner's home cannot be given", "workspace", ws.ID, "compute", cmp.ID,
			"reason", err)

		return nil
	case err != nil:
		return c.endStart(ctx, cmp, err)
	}

	if !ready {
		return nil
	}

	// WITH THE DIRECTORIES ITS HOME PERSISTS (#1339), on a launch or a fork to a process that
	// names them to its guest; below that wire the start goes as it did.
	var persisted bool
	if home, persisted = c.withHomePersist(home, kind, target.Wire); home != nil {
		deliveries = append(deliveries, *home)
	}

	body.Deliveries = deliveries

	// ITS NAME, FOR ITS AGENT'S REMOTE CONTROL TITLE, only to a process that reads it: one
	// a version behind takes the start as it did.
	if target.Wire >= nodeapi.VersionHomes {
		body.Name = ws.Name
	}

	// ITS OWNER'S GITHUB ID, which its host records and stamps on every view of its
	// checkout, so a fork is given only a view of its own owner's (#1150): only to a
	// process that reads it.
	if target.Wire >= nodeapi.VersionForkRefusals {
		body.OwnerID = ws.OwnerID
	}

	// ITS CONVERSATION (#1037), beside its name, which the node requires with it: begun
	// under billet's id, or resumed, by a launch or a fork, whose guest starts its agent. A
	// suspended workspace's resume restores the agent it ran, and is told nothing of it.
	if target.Wire >= nodeapi.VersionHomes && ws.Conversation != "" && ws.Name != "" &&
		kind != nodeapi.CommandWorkspaceResume {
		body.AgentConversation, body.AgentResume = ws.Conversation, ws.ConversationResumed
	}

	// A CREATE'S CLONE (#1150), asked only of a process that carries one and only beside a
	// token, which proves the repository is the one the workspace was created for; the
	// fork's copy is its view's. Why none is asked is recorded once the start is proved,
	// and only for a compute no host was asked to start before this, since an earlier
	// attempt may have carried a clone its guest is running.
	var noClone workspace.CloneRefusal

	firstSend := cmp.Phase == workspace.PhasePlaced

	if ws.State == workspace.StateCreating {
		body.Clone, noClone = cloneFor(ws, target, proved)
	}

	// A RESUMED CREATE GOES ONLY TO A PROCESS AT ResumeWire, and a full or denied start only to
	// one at VersionWorkspacePublic, read again at its dispatch: one that registered older since
	// the checks above takes nothing.
	minWire := 0
	if ws.ConversationResumed && ws.State == workspace.StateCreating {
		minWire = ResumeWire
	}

	// ITS TASK BESIDE THE CONVERSATION ITS LAUNCH BEGINS (#1321), and only to a process at the
	// wire that carries it, read again at its dispatch.
	switch {
	case task.Prompt != "" && body.AgentConversation != "" && !body.AgentResume:
		body.AgentPrompt, body.AgentPermissionMode = task.Prompt, task.Mode
		minWire = max(minWire, nodeapi.VersionAgentPrompt)
	case task.Prompt != "" && cmp.Phase == workspace.PhasePlaced:
		// A TASK NO CONVERSATION BEGINS BESIDE is never dropped silently: a launch never sent
		// is ended, and one sent before goes again as it is, asking nothing.
		return c.endStart(ctx, cmp, fmt.Errorf("workspace %s's task has no conversation its launch begins to "+
			"ask it in", ws.ID))
	}

	// A LIST TO PERSIST ONLY TO A PROCESS THAT NAMES IT TO ITS GUEST, read again at its dispatch:
	// one that registered older since is sent nothing, and the next pass sends it without one.
	if persisted {
		minWire = max(minWire, nodeapi.VersionHomePersist)
	}

	if needsPublicWire {
		minWire = max(minWire, nodeapi.VersionWorkspacePublic)
	}

	res, started, err := c.StartAt(ctx, cmp, kind, body, minWire)

	// A FORK WHOSE COPY ITS HOST REFUSED FOR GOOD is destroyed on a request recorded in its
	// name, saying why, never asked again (#1150): its compute is stopped on the destroy's
	// own proof, as any workspace's is.
	if refused, ok := errors.AsType[*ForkRefused](err); ok && kind == nodeapi.CommandWorkspaceFork {
		c.log.Warn("a fork's copy was refused for good; the fork is destroyed", "workspace", ws.ID, "compute", cmp.ID,
			"reason", string(refused.Reason))

		return errors.Join(err, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its checkout could not be copied from its source's: "+string(refused.Reason)))
	}

	if err != nil || !started {
		return err
	}

	c.startedWithToken(ctx, ws, cmp, deliveries, res)
	c.startedWithHome(cmp, deliveries, homeMade, target.Incarnation)
	c.homePersistStarted(ctx, ws, kind, home != nil, persisted, target.Wire, firstSend, res)

	// ITS CONVERSATION IS IN ITS OWNER'S HOME (#1037): a launch or fork the node accepted
	// carried the home beside the conversation, and the node attaches the home before it
	// starts anything or refuses the start. A suspended workspace's resume proves nothing
	// of where its agent began. Recorded though the pass ends; one not recorded leaves the
	// conversation unresumable, the safe side, and said as never proved.
	//
	// ONLY FROM A START NO HOST WAS HANDED BEFORE: one asked again after a lost answer may
	// find a VMM its first send started, whose guest read that send's metadata, which may
	// have named no home.
	if backend := c.homeBackend(deliveries); backend != "" && ws.ConversationHome == "" && firstSend &&
		body.AgentConversation != "" && kind != nodeapi.CommandWorkspaceResume {
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		err := c.alloc.SetConversationHome(recordCtx, ws.ID, backend)

		cancel()

		if err != nil {
			c.log.Warn("could not record that a workspace's conversation is in its owner's home; it cannot be "+
				"resumed elsewhere", "workspace", ws.ID, "error", err)
		}
	}

	if noClone != "" && firstSend {
		// RECORDED THOUGH THE PASS ENDS, as a start nothing acted on is: the start is proved.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		err := c.alloc.SetWorkspaceClone(recordCtx, ws.ID, workspace.CloneRefused, noClone)

		cancel()

		if err != nil {
			c.log.Warn("could not record why a workspace's start asked no clone; its host is asked once it can say",
				"workspace", ws.ID, "reason", string(noClone), "error", err)
		}
	}

	current, err := c.alloc.Workspace(ctx, ws.ID)
	if err != nil {
		return err
	}

	return c.alloc.FinishStart(ctx, ws.ID, current.Epoch, cmp.ID)
}

// homeBackend is the home deliveries carry, as a conversation's proof names it, empty for
// none. A CephFS home's key names its volume and not its group, so it is named by the
// homes this controller made it from, on the volume the key names, and by its backend
// alone, which never resumes, on any other.
func (c *Controller) homeBackend(deliveries nodeapi.WorkspaceDeliveries) string {
	for _, d := range deliveries {
		if d.Kind != nodeapi.DeliveryHome || d.Home == nil {
			continue
		}

		switch h := homesOf(c.cfg); {
		case d.Home.EFS != nil:
			return HomeIdentity(d.Home.Backend, d.Home.EFS.Region, d.Home.EFS.FileSystem)
		case d.Home.Ceph != nil && h != nil && h.Backend == config.HomesCephFS && h.CephFS != nil &&
			d.Home.Ceph.FS == h.CephFS.FS:
			return configuredHome(h)
		default:
			return HomeIdentity(d.Home.Backend, "", "")
		}
	}

	return ""
}

// resumeOnlyWhereTold holds back a create that resumes a conversation from a start that
// cannot resume it (#1037): one in a home other than the one the conversation is kept in,
// since the deployment's homes changed since the create, or through a process older than
// ResumeWire, which starts its agent on a conversation of its own or clones it no
// checkout. A start no host was handed is ended, saying why, before anything is fetched
// or minted for it. One a host already took is held, never stopped: its process may be
// one that replaced the one it went to and cannot revoke a home key the start was given,
// or its home may be one this controller no longer knows how to let go of. It is held
// until a process that can be told registers and the deployment gives that home again. A
// suspended workspace's resume restores an agent already running, and is asked nothing
// here.
func (c *Controller) resumeOnlyWhereTold(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (
	bool, error,
) {
	if !ws.ConversationResumed || ws.State != workspace.StateCreating {
		return false, nil
	}

	// THE HOME ITS CONVERSATION IS KEPT IN, which the deployment may give no more since the
	// create: a start that would mount another, or none, never resumes it.
	var why error

	// NONE NEEDED MATCHES NONE GIVEN NEVER: a resume names its home.
	if have := configuredHome(homesOf(c.cfg)); ws.ResumeHome == "" || have != ws.ResumeHome {
		why = fmt.Errorf("workspace %s resumes a conversation kept in a %s home, and this deployment now gives its "+
			"workspaces %s", ws.ID, homeKind(ws.ResumeHome), homesGiven(homesOf(c.cfg)))

		c.log.Warn("a resumed start's home is not the deployment's", "workspace", ws.ID, "needs", ws.ResumeHome,
			"gives", configuredHome(homesOf(c.cfg)))
	}

	if why == nil {
		target, ok := c.wire.WorkspaceTargetOf(cmp.Node)

		// A HOST WITH NO PROCESS REGISTERED holds the start, taken or not, since nothing else
		// may end it meanwhile (a narrowed network would end it for good while it cannot be
		// sent), and the next process to register is judged when it does.
		if !ok {
			return true, nil
		}

		if target.Wire >= ResumeWire {
			return false, nil
		}

		// THE OWNER IS TOLD WHY, never which host: the host is the log's.
		why = fmt.Errorf("workspace %s resumes a conversation, and its host speaks wire %d, older than %d, so its "+
			"agent could not be told to resume it beside a clone of its branch", ws.ID, target.Wire, ResumeWire)
	}

	if cmp.Phase == workspace.PhasePlaced {
		return true, c.endStart(ctx, cmp, why)
	}

	// SAID ONCE A COMPUTE, not at every pass it stays held.
	if !c.heldResumes[cmp.ID] {
		c.heldResumes[cmp.ID] = true

		c.log.Warn("a start that resumes a conversation, already handed to its host, is held, never stopped "+
			"through a process or a home that cannot settle it", "compute", cmp.ID, "node", cmp.Node, "reason", why)
	}

	return true, nil
}

// resumeWithoutClone ends a resumed create's start that would carry no clone, since GitHub
// gave its owner no repository token (#1037): refused while no host was handed it; once one
// was, settled by what its host says (dispatchedStartAnswerLost, #1380), never stopped on
// the refusal alone.
func (c *Controller) resumeWithoutClone(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) error {
	why := fmt.Errorf("workspace %s resumes a conversation, and GitHub gave its owner no token for its "+
		"repository, so its checkout could not be cloned for the conversation to go on in", ws.ID)

	// A START ALREADY SENT IS NEVER ENDED ON A REFUSAL (#1380): its guest may have cloned its
	// checkout and started its agent before the answer was lost, and the refusal says
	// nothing of that. Its owner's access is taken by the removal of its secrets and the
	// revocation of its token (renewTokens); what the start became is its host's to say.
	if cmp.Phase == workspace.PhaseLaunching {
		return c.dispatchedStartAnswerLost(ctx, ws, cmp, why)
	}

	return c.endStart(ctx, cmp, why)
}

// dispatchedStartAnswerLost settles a create whose start was sent, its answer lost, that
// must not be sent again now (a resumed conversation its owner GitHub refused), by what its
// host says: a VMM executing is held, launching, and one found stopped, or none, is ended as
// endStart ends it. A VMM executing is NOT a start that finished: a create's fork runs, and
// is found running, once it is released, before its secrets, its home, its checkout and its
// clone are given it, so it is never recorded running here; its secrets are removed and its
// tokens revoked by the renewal (renewTokens), and its start is sent again, finishing it,
// once GitHub proves its owner, or a destroy ends it.
func (c *Controller) dispatchedStartAnswerLost(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	why error,
) error {
	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		return nil
	}

	// AN OWNER NOTHING CAN EVER PROVE (one never recorded by GitHub's ids) is never sent its
	// start again, so its start is ended as before #1380, whatever its host says.
	if st := c.tokensOf(cmp.ID); !hasIDs(ws) || (st.refused && st.refusal == workspace.TokenIDsUnrecorded) {
		return c.endStart(ctx, cmp, why)
	}

	// ASKED AT MOST ONCE EACH findEvery while it is held: a VMM that dies while held is
	// noticed at that pace, and a held one costs its node no question at every pass.
	now := c.now()

	held := c.heldDispatched[cmp.ID]
	if !held.asked.IsZero() && now.Sub(held.asked) < c.findEvery {
		return nil
	}

	held.asked = now
	c.heldDispatched[cmp.ID] = held

	// ONLY A PROCESS AT THE RECEIVER'S WIRE IS ASKED, read again when it takes the question:
	// one older is never asked what a refused start became, since another machine under its
	// node's name could answer it absent; it is held (compute), and so is one that went older
	// between the pass's read and this question.
	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider},
		nodeplane.WorkspaceDispatch{MinWire: max(ResumeWire, nodeapi.VersionTokenReceiver)})
	if err != nil || !res.OK {
		return resultErr(res, err)
	}

	// AN ANSWER THAT SAYS A VMM NOT FOUND IS RUNNING SAYS NOTHING: could-not-tell, held.
	if !res.Workspace.Found && res.Workspace.Running {
		return fmt.Errorf("the host of %s answered a VMM not found as running; it is asked again", cmp.ID)
	}

	if !res.Workspace.Found || !res.Workspace.Running {
		return c.endStart(ctx, cmp, why)
	}

	// HELD, SAID ONCE: nothing ends it on a timer; GitHub proving its owner sends its start
	// again, and a removal its owner or an operator asks ends it.
	if !held.said {
		held.said = true
		c.heldDispatched[cmp.ID] = held

		c.log.Warn("a resumed conversation's start is running though its owner was refused since; it is held, its "+
			"secrets' removal owed and no token given, and sent again once GitHub proves its owner; remove the "+
			"workspace to end it", "workspace", ws.ID, "compute", cmp.ID)
	}

	return nil
}

// endStart ends a start that must not go ahead (a workspace whose recorded network the
// configuration no longer covers, or one recorded with none), and answers why. A
// compute no host was ever asked to start is refused at once; one a launch was sent
// for may already run, with the network it was sent, so it is stopped and released
// only on the host's proof, never left waiting.
func (c *Controller) endStart(ctx context.Context, cmp workspace.Compute, why error) error {
	c.log.Warn("a start was ended rather than sent", "compute", cmp.ID, "node", cmp.Node, "reason", why)

	if cmp.Phase == workspace.PhasePlaced {
		return errors.Join(why, c.alloc.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, why.Error(), false))
	}

	return errors.Join(why, c.Stop(ctx, cmp))
}

// resumeAnswerLost settles a resume whose answer never came back, without sending it
// again.
func (c *Controller) resumeAnswerLost(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) error {
	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		return nil
	}

	// THE PROCESS REGISTERED NOW IS ASKED, AND ITS ANSWER IS PROOF, even when the
	// resume was handed to one it replaced: a node holds its host's deployment lock
	// until its loop has returned, and its loop runs a workspace command to the end
	// before it returns, so a process registered under a new incarnation proves the
	// one before it ended, its command finished or killed with it.

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}, nodeplane.WorkspaceDispatch{})
	if err != nil || !res.OK {
		return resultErr(res, err)
	}

	// ONLY A VMM THAT IS EXECUTING IS A RESUME THAT RAN: one found stopped, or none,
	// is stopped and released on proof, and the workspace needs recovery.
	if !res.Workspace.Found || !res.Workspace.Running {
		c.log.Warn("a resume's answer was lost and its VMM is not running; it is not sent again, and the "+
			"workspace needs recovery", "workspace", ws.ID, "compute", cmp.ID, "found", res.Workspace.Found)

		return c.Stop(ctx, cmp)
	}

	if _, err := c.alloc.MarkComputeRunning(ctx, cmp.ID, cmp.Epoch); err != nil {
		return err
	}

	return c.alloc.FinishStart(ctx, ws.ID, ws.Epoch, cmp.ID)
}

// forkView takes a fork's view of its source's checkout on the source's host, once.
func (c *Controller) forkView(ctx context.Context, ws workspace.Workspace) (workspace.View, bool, error) {
	view, err := c.alloc.View(ctx, ws.ForkView)
	if err != nil {
		return workspace.View{}, false, err
	}

	switch view.State {
	case workspace.ViewReady:
		return view, true, nil
	case workspace.ViewTaking:
	default:
		// THE VIEW IS GONE, so the fork can never be finished: it is destroyed like any
		// workspace, on a request recorded in its name.
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "billet: its fork view is "+
			string(view.State))
	}

	source, err := c.alloc.WorkspaceCompute(ctx, view.ComputeID)
	if err != nil {
		return view, false, err
	}

	// A SOURCE THAT STOPPED BEFORE ITS VIEW WAS TAKEN LEAVES A FORK THAT CANNOT BE
	// FINISHED, which is destroyed on a request recorded in its name. The view stays
	// pending until its host releases it by id, since an earlier ask may have taken
	// it with its answer lost.
	if source.Phase != workspace.PhaseRunning {
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its fork's source stopped before its view was taken")
	}

	if _, ok := c.wire.WorkspaceTargetOf(source.Node); !ok {
		return view, false, nil
	}

	res, _, err := c.Ask(ctx, source.Node, nodeapi.CommandWorkspaceView, nodeapi.WorkspaceCommand{
		Compute: source.ID, Provider: source.Provider, Workspace: view.WorkspaceID, View: view.ID,
		Store: view.StoreID,
	}, nodeplane.WorkspaceDispatch{Provider: source.Provider})
	if err != nil {
		return view, false, err
	}

	// A VIEW ITS SOURCE'S HOST REFUSED FOR GOOD leaves a fork that can never be finished,
	// which is destroyed on a request recorded in its name, saying why (#1150).
	if refused, ok := errors.AsType[*ForkRefused](forkRefusal(nodeapi.CommandWorkspaceView, res.Workspace)); ok &&
		!res.OK {
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its source's checkout could not be viewed: "+string(refused.Reason))
	}

	if !res.OK || res.Workspace.ViewSnap == "" {
		return view, false, fmt.Errorf("take view %s on %s: %s", view.ID, source.Node, res.Error)
	}

	if err := c.alloc.MarkViewReady(ctx, view.ID, res.Workspace.ViewSnap); err != nil {
		return view, false, err
	}

	view.State, view.Snap = workspace.ViewReady, res.Workspace.ViewSnap

	return view, true, nil
}

// views releases every view whose fork no longer needs it.
func (c *Controller) views(ctx context.Context) error {
	open, err := c.alloc.OpenViews(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range open {
		v := &open[idx]
		fork, err := c.alloc.Workspace(ctx, v.ForWorkspace)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if fork.State == workspace.StateCreating {
			continue
		}

		if _, ok := c.wire.WorkspaceTargetOf(v.Node); !ok {
			continue
		}

		// A VIEW STILL BEING TAKEN MAY EXIST ON ITS HOST although its answer was lost,
		// so it is released by its id, with no snapshot named, and recorded released
		// only on the host's answer.

		res, _, err := c.Ask(ctx, v.Node, nodeapi.CommandWorkspaceReleaseView, nodeapi.WorkspaceCommand{
			Workspace: v.WorkspaceID, View: v.ID, ViewWorkspace: v.WorkspaceID, ViewSnap: v.Snap, Store: v.StoreID,
		}, nodeplane.WorkspaceDispatch{})
		if err != nil || !res.OK {
			errs = append(errs, fmt.Errorf("release view %s on %s: %w", v.ID, v.Node, resultErr(res, err)))

			continue
		}

		errs = append(errs, c.alloc.ReleaseView(ctx, v.ID, v.State))
	}

	return errors.Join(errs...)
}

// idle warns each workspace's owner once per idle spell. It stops nothing.
func (c *Controller) idle(ctx context.Context) error {
	if c.cfg == nil {
		return nil
	}

	now := c.now()

	due, err := c.alloc.DueIdleWarnings(ctx, now.Add(-c.cfg.IdleWarningDuration()))
	if err != nil {
		return err
	}

	for _, w := range due {
		marked, err := c.alloc.MarkIdleWarned(ctx, w.ID)
		if err != nil {
			return err
		}

		if !marked {
			continue
		}

		c.log.Info("a workspace has been idle; its owner is warned and a suspension recommended, and "+
			"nothing is stopped", "workspace", w.ID, "owner", w.Owner, "since", w.Since)

		if c.notify != nil {
			if err := c.notify.NotifyIdle(ctx, w, w.Since, now); err != nil {
				c.log.Warn("could not deliver a workspace's idle warning; it stays recorded",
					"workspace", w.ID, "error", err)
			}
		}
	}

	return nil
}

// reclaimSweep removes golden families from each store that this deployment's
// ledger names no builder of, and reports, never touches, a family another
// deployment owns or whose owner cannot be read.
//
// THE FAMILIES ARE LISTED BEFORE THE LEDGER IS READ, so a family a build publishes
// meanwhile cannot be judged against a ledger that predates its builder: every
// builder is charged in the ledger from before its capture can run, and passes are
// serial, so a listed family's builder is in the read that follows it.
func (c *Controller) reclaimSweep(ctx context.Context) error {
	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	asked := map[string]bool{}

	var errs []error

	for _, n := range nodes {
		if n.Store == "" || asked[n.Store] || n.Wire < nodeapi.VersionWorkspaces || (!n.Builds && !n.Runs) {
			continue
		}

		if _, ok := c.wire.WorkspaceTargetOf(n.Name); !ok {
			continue
		}

		res, _, err := c.Ask(ctx, n.Name, nodeapi.CommandGoldenDisks, nodeapi.WorkspaceCommand{},
			nodeplane.WorkspaceDispatch{})
		if err != nil || !res.OK {
			errs = append(errs, fmt.Errorf("list golden families on %s: %w", n.Name, resultErr(res, err)))

			continue
		}

		// A STORE IS ASKED OF ONE HOST THAT ANSWERS: another host of it is tried after
		// one that failed.
		asked[n.Store] = true

		named, err := c.alloc.GoldenBuilders(ctx)
		if err != nil {
			return err
		}

		var reclaim []string

		for _, d := range res.Workspace.Disks {
			switch {
			case d.Deployment != c.deployment:
				c.log.Warn("left a golden family alone: this deployment does not own it, or its owner cannot "+
					"be read", "store", n.Store, "builder", d.Builder, "deployment", d.Deployment)
			case named[d.Builder]:
			default:
				reclaim = append(reclaim, d.Builder)
			}
		}

		if len(reclaim) == 0 {
			continue
		}

		res, _, err = c.Ask(ctx, n.Name, nodeapi.CommandGoldenReclaim,
			nodeapi.WorkspaceCommand{Builders: reclaim}, nodeplane.WorkspaceDispatch{})
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if len(res.Workspace.Reclaimed) > 0 {
			c.log.Info("reclaimed golden families no golden in this deployment names",
				"store", n.Store, "families", res.Workspace.Reclaimed)
		}

		if !res.OK {
			errs = append(errs, fmt.Errorf("reclaim on %s: %s", n.Name, res.Error))
		}
	}

	return errors.Join(errs...)
}

// previewURLs is each of ports' preview URL for workspace id, as a browser opens it; none
// when the edge serves no previews.
func (c *Controller) previewURLs(id string, ports []uint16) []nodeapi.PreviewURL {
	if c.previewOrigin == nil {
		return nil
	}

	var out []nodeapi.PreviewURL

	for _, port := range ports {
		if u := c.previewOrigin(port, id); u != "" {
			out = append(out, nodeapi.PreviewURL{Port: port, URL: u})
		}
	}

	return out
}

// agentTask is what a create's launch asks its agent (#1321): its prompt, and its permission
// mode as the wire names it, empty for the agent's default.
type agentTask struct {
	Prompt, Mode string
}

// taskBesideToken is the task a start sends, and whether the start is ended instead: a task
// goes only beside a repository token GitHub proved; without one, a launch never sent is
// ended, and one sent before goes again asking nothing, never stopped, since it may already
// run with what it was sent.
func taskBesideToken(task agentTask, proved bool, phase workspace.Phase) (agentTask, bool) {
	switch {
	case task.Prompt == "" || proved:
		return task, false
	case phase == workspace.PhasePlaced:
		return agentTask{}, true
	}

	return agentTask{}, false
}

// taskOf is the task a launch of ws carries: a creating workspace's launch alone, never a
// fork's or a resume's, and never one that resumes a conversation, which was asked before.
func (c *Controller) taskOf(ctx context.Context, ws workspace.Workspace, kind nodeapi.CommandKind) (agentTask,
	error,
) {
	if kind != nodeapi.CommandWorkspaceLaunch || ws.State != workspace.StateCreating || ws.ConversationResumed {
		return agentTask{}, nil
	}

	prompt, mode, found, err := c.alloc.WorkspaceTask(ctx, ws.ID)
	if err != nil {
		return agentTask{}, fmt.Errorf("workspacectl: read workspace %s's task: %w", ws.ID, err)
	}

	if !found {
		return agentTask{}, nil
	}

	task := agentTask{Prompt: prompt}
	if mode != schedule.PermissionDefault {
		task.Mode = string(mode)
	}

	return task, nil
}
