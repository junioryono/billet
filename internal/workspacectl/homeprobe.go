package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
)

// EVERY NODE THAT ATTACHES EFS HOMES PROVES ITS TUNNEL (#1184): asked at its registration
// (each new process) and every homeProbeEvery after, to reach every mount target under
// billet's own check access point's mount-only credential, and its answer is recorded for
// billet check. A node that does not answer, answers what cannot be read, or is older than
// the probe's wire is recorded nothing, and its last answer ages: could-not-tell is never
// read as reached.

// homeProbeEvery is how often a node's tunnel is proved again.
const homeProbeEvery = 10 * time.Minute

// homeProbeRetry is how soon a probe that got no usable answer is first asked again of the
// same process, doubled after each such answer up to homeProbeEvery.
const homeProbeRetry = time.Minute

// homeProbeBudget bounds one pass's asks, every node asked at once and from when they are
// sent: the node's own bound on a probe, 15 s, and room for its command loop to reach it.
// A node busy past it is asked again later, and the pass is never held longer.
const homeProbeBudget = 20 * time.Second

// homeProbeMintBudget bounds making the pass's probe (the file system proved again, the
// check access point read and the credential minted) apart from the asks, so a slow mint
// never takes a node's time to answer, which is longest when it fails. Room for a listing
// of a file system EFS has filled, ten thousand access points a hundred a page: the file
// system's proof makes one at most once in its life, and a probe that makes the check
// access point lists again after it; one that runs out is made again by a later pass,
// which finds it listed. With the asks and the record the probe holds the controller's
// serial pass for 55 s at the worst.
const homeProbeMintBudget = 30 * time.Second

// homeProbeRecordBudget bounds recording an answer, which a pass's ended asks never cut.
const homeProbeRecordBudget = 5 * time.Second

// homeProbed is what this process asked of a node's process, when it asks again, and how
// long it waits after a probe that got no usable answer.
type homeProbed struct {
	incarnation string
	next        time.Time
	backoff     time.Duration
}

// probeHomes asks every node due a probe, within the pass's budget, under one probe made
// for the pass.
func (c *Controller) probeHomes(ctx context.Context) error {
	if c.homes == nil || c.homes.Backend() != config.HomesEFS {
		return nil
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	now := c.now()

	// WHAT THIS PROCESS ASKED OF A NODE NO LONGER LISTED IS FORGOTTEN.
	listed := map[string]bool{}
	for _, n := range nodes {
		listed[n.Name] = true
	}

	for name := range c.homeProbes {
		if !listed[name] {
			delete(c.homeProbes, name)
		}
	}

	var due []nodeplane.WorkspaceTarget

	for _, n := range nodes {
		target, ok := c.wire.WorkspaceTargetOf(n.Name)
		if !ok || target.Wire < nodeapi.VersionHomesProbe || !target.ServesHome(config.HomesEFS) {
			continue
		}

		if p, asked := c.homeProbes[n.Name]; asked && p.incarnation == target.Incarnation && now.Before(p.next) {
			continue
		}

		due = append(due, target)
	}

	if len(due) == 0 {
		return nil
	}

	mintCtx, cancelMint := context.WithTimeout(ctx, homeProbeMintBudget)
	probe, err := c.homes.Probe(mintCtx)

	cancelMint()

	switch {
	case err != nil:
		for _, t := range due {
			c.probeFailed(t)
		}

		return fmt.Errorf("make the EFS homes' probe: %w", err)
	case probe == nil || probe.EFS == nil:
		return nil
	}

	// NOTHING SENT ONCE THE CONTROLLER IS STOPPING: a credential a parked poll would take.
	if err := ctx.Err(); err != nil {
		return err
	}

	// EVERY DUE NODE AT ONCE, so one whose command loop is busy holds nobody else's answer.
	answers := make([]error, len(due))

	askCtx, cancelAsks := context.WithTimeout(ctx, homeProbeBudget)
	defer cancelAsks()

	var wg sync.WaitGroup

	for i, t := range due {
		wg.Go(func() { answers[i] = c.probeNode(askCtx, t, *probe) })
	}

	wg.Wait()

	var errs []error

	for i, t := range due {
		if answers[i] != nil {
			c.probeFailed(t)
			errs = append(errs, fmt.Errorf("probe node %s's EFS homes: %w", t.Node, answers[i]))

			continue
		}

		// FROM WHEN THE ANSWER CAME, never from when the pass began.
		c.homeProbes[t.Node] = homeProbed{incarnation: t.Incarnation, next: c.now().Add(homeProbeEvery)}
	}

	return errors.Join(errs...)
}

// probeFailed asks t's process again after the backoff, doubled since its last usable
// answer, from now.
func (c *Controller) probeFailed(t nodeplane.WorkspaceTarget) {
	backoff := homeProbeRetry

	if p, asked := c.homeProbes[t.Node]; asked && p.incarnation == t.Incarnation && p.backoff > 0 {
		backoff = min(2*p.backoff, homeProbeEvery)
	}

	c.homeProbes[t.Node] = homeProbed{incarnation: t.Incarnation, next: c.now().Add(backoff), backoff: backoff}
}

// probeNode asks one node's process the probe and records its answer, refusing one that is
// not an outcome from the closed set for each target the probe named.
func (c *Controller) probeNode(ctx context.Context, t nodeplane.WorkspaceTarget, probe nodeapi.HomeProbe) error {
	res, _, err := c.Ask(ctx, t.Node, nodeapi.CommandHomesProbe, nodeapi.WorkspaceCommand{HomeProbe: &probe},
		nodeplane.WorkspaceDispatch{Incarnation: t.Incarnation, MinWire: nodeapi.VersionHomesProbe})
	if err != nil {
		return err
	}

	// THE NODE'S WORDS ARE NOT QUOTED: its own log says why.
	if !res.OK || res.Workspace == nil {
		return errors.New("the node did not answer the probe")
	}

	if err := nodeapi.CheckProbes(probe.EFS.MountTargets, res.Workspace.Probes); err != nil {
		return err
	}

	rec := alloc.EFSHomeProbe{Node: t.Node, Incarnation: t.Incarnation, FileSystem: probe.EFS.FileSystem}

	for _, p := range res.Workspace.Probes {
		addr, err := netip.ParseAddr(p.Target)
		if err != nil {
			return errors.New("the node answered a mount target that is not an address")
		}

		rec.Targets = append(rec.Targets, alloc.EFSHomeProbeTarget{Target: addr, Outcome: p.Outcome})
	}

	// AN ANSWER THAT CAME IS RECORDED, though the pass's asks end meanwhile.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeProbeRecordBudget)
	defer cancel()

	return c.alloc.RecordEFSHomeProbe(recordCtx, rec)
}
