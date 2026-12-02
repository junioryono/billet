package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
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

// homeProbeRetry is how soon a probe that got no usable answer is asked again of the same
// process.
const homeProbeRetry = time.Minute

// homeProbeBudget bounds one pass's probes, all nodes together, so a node that stalls never
// holds the controller's loop longer.
const homeProbeBudget = time.Minute

// homeProbed is what this process asked of a node's process, and when it asks again.
type homeProbed struct {
	incarnation string
	next        time.Time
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

	ctx, cancel := context.WithTimeout(ctx, homeProbeBudget)
	defer cancel()

	probe, err := c.homes.Probe(ctx)

	switch {
	case err != nil:
		for _, t := range due {
			c.homeProbes[t.Node] = homeProbed{incarnation: t.Incarnation, next: now.Add(homeProbeRetry)}
		}

		return fmt.Errorf("make the EFS homes' probe: %w", err)
	case probe == nil || probe.EFS == nil:
		return nil
	}

	var errs []error

	for _, t := range due {
		if ctx.Err() != nil {
			break
		}

		if err := c.probeNode(ctx, t, *probe); err != nil {
			c.homeProbes[t.Node] = homeProbed{incarnation: t.Incarnation, next: now.Add(homeProbeRetry)}
			errs = append(errs, fmt.Errorf("probe node %s's EFS homes: %w", t.Node, err))

			continue
		}

		c.homeProbes[t.Node] = homeProbed{incarnation: t.Incarnation, next: now.Add(homeProbeEvery)}
	}

	return errors.Join(errs...)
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

	rec := alloc.EFSHomeProbe{Node: t.Node, FileSystem: probe.EFS.FileSystem}

	for _, p := range res.Workspace.Probes {
		addr, err := netip.ParseAddr(p.Target)
		if err != nil {
			return errors.New("the node answered a mount target that is not an address")
		}

		rec.Targets = append(rec.Targets, alloc.EFSHomeProbeTarget{Target: addr, Outcome: p.Outcome})
	}

	return c.alloc.RecordEFSHomeProbe(ctx, rec)
}
