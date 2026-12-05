package fleetops

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/ec2"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// cmdDecommission tears down the cloud resources billet created OUTSIDE Terraform
// state — leftover EC2 instances and the EBS+S3 cache — so `terraform destroy` does
// not leave them billing. Terraform owns the VPC, IAM role, bucket and queue; it
// does not own the per-job instances or the cache blocks billet mints at runtime,
// which is why this exists as a distinct step BEFORE `terraform destroy`.
//
// It is destructive, so nothing is deleted without --yes; without it, the command
// only reports what it found. Live compute blocks the cache purge: a running
// instance may still be serving a job, so the cache it depends on must not be
// pulled out from under it.
func Decommission(ctx context.Context, env cli.Env, args []string) error {
	return decommission(ctx, env, args, liveCompute)
}

// computeReader lists a deployment's compute EC2 has not terminated, in a region at an
// endpoint (the region's own when empty): its job instances, and the hosts its
// Firecracker nodes run on, its pool's (each with its order) and its configured nodes'
// own (tagged with its node-owner tag, with none).
type computeReader func(
	ctx context.Context, owner, region, endpoint string, creds awscreds.Source,
) ([]*provider.Instance, []ec2.HostRecord, error)

// liveCompute is EC2's own lists.
func liveCompute(
	ctx context.Context, owner, region, endpoint string, creds awscreds.Source,
) ([]*provider.Instance, []ec2.HostRecord, error) {
	reader, err := ec2.NewReader(owner, region, endpoint, ec2.WithCredentials(creds))
	if err != nil {
		return nil, nil, err
	}

	jobs, err := reader.Jobs(ctx)
	if err != nil {
		return nil, nil, err
	}

	hosts, err := reader.PoolHosts(ctx)
	if err != nil {
		return nil, nil, err
	}
	// A CONFIGURED NODE'S OWN INSTANCE USES THE SITE'S CACHE as a pool host does, and it
	// is the operator's: it is listed here so the purge refuses while it is left.
	nodes, err := reader.NodeHosts(ctx)
	if err != nil {
		return nil, nil, err
	}

	return jobs, append(hosts, nodes...), nil
}

// decommission is Decommission, with the deployment's compute read by compute.
func decommission(ctx context.Context, env cli.Env, args []string, compute computeReader) error {
	fs := cli.NewFlagSet("billet decommission", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	yes := fs.Bool("yes", false, "actually delete (without this, only report what would be removed)")
	terminateInstances := fs.Bool("terminate-instances", false,
		"terminate leftover instances too — this FAILS any job still running on them, "+
			"so prefer stopping the node to drain them first")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// A FIRECRACKER NODE ON AWS METAL HAS THE SITE'S CACHE AND NO INSTANCES OF ITS OWN:
	// its host is the pool's, which releases it by drain (ADR-030). So its decommission
	// is the cache's purge alone, which refuses while a clone lease is live.
	metal := cfg.Node != nil && cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.EBSS3 != nil
	if !metal && (cfg.Node == nil || cfg.Node.Provider != config.ProviderEC2 || cfg.Node.EC2 == nil) {
		return errors.New("decommission tears down the ec2 backend's out-of-Terraform " +
			"resources, or a metal site's ebs-s3 cache; this config has neither, so there is " +
			"nothing for it to remove")
	}
	if metal && *terminateInstances {
		return errors.New("--terminate-instances is for an ec2 node's instances; a Firecracker node's " +
			"host is its pool's, which releases it by drain")
	}

	owner, err := decommissionOwner(cfg)
	if err != nil {
		return err
	}

	creds := awscreds.Default()

	// A SITE'S CACHE IS EVERY NODE'S AT IT, an ec2 node's jobs and a pool's hosts alike,
	// so none of the deployment's compute may be left before it is purged: a job may read
	// Actions, Go or Bazel objects that no volume lease names.
	if metal {
		if err := refuseLiveCompute(ctx, env, owner, cfg.Node.EBSS3.Region, "", creds, compute, true); err != nil {
			return err
		}
	} else {
		if err := decommissionInstances(ctx, env, cfg, owner, creds, *yes, *terminateInstances); err != nil {
			return err
		}
		if cfg.Node.EBSS3 != nil {
			if err := refuseLiveCompute(ctx, env, owner, cfg.Node.EC2.Region, cfg.Node.EC2.Endpoint, creds,
				compute, false); err != nil {
				return err
			}
		}
	}

	if err := decommissionCache(ctx, env, cfg, owner, creds, *yes); err != nil {
		return err
	}

	switch {
	case *yes && metal:
		fmt.Fprintf(env.Stdout, "decommission complete — the site's bucket and key can now be removed "+
			"without leaving billet resources behind\n")
	case *yes:
		fmt.Fprintf(env.Stdout, "decommission complete — `terraform destroy` can now remove the module's "+
			"VPC, IAM role, bucket and queue without leaving billet resources behind\n")
	default:
		fmt.Fprintf(env.Stdout, "(nothing was deleted — re-run with --yes to remove the above)\n")
	}

	return nil
}

// decommissionOwner is the REAL deployment id, resolved certificate-first then the
// state directory (peeked, never minted). It scopes every List and delete to what THIS
// deployment owns — decommission must never reach into another deployment's
// resources, and an unresolved identity would do exactly that if defaulted.
func decommissionOwner(cfg *config.Config) (string, error) {
	bundle, err := app.NodeBundle(cfg)
	if err != nil {
		return "", fmt.Errorf("node identity: %w", err)
	}

	owner, err := app.AuthorizeOwner(cfg, bundle)
	if err != nil {
		return "", fmt.Errorf("node.ec2: %w", err)
	}
	if owner == "" {
		return "", errors.New("decommission cannot resolve this deployment's identity (no certificate " +
			"and no id in the state directory), so it cannot tell which resources are yours; enroll " +
			"the node or run it once, then retry")
	}

	return owner, nil
}

// CacheResidue reads what the deployment's ebs-s3 cache still holds, through the
// listings decommission's purge walks, for a teardown's sweep: what the purge left is
// residue, and a config with no ebs-s3 cache holds none. It deletes nothing.
func CacheResidue(ctx context.Context, cfgPath string) (ebss3.Residue, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return ebss3.Residue{}, err
	}
	if cfg.Node == nil || cfg.Node.EBSS3 == nil {
		return ebss3.Residue{}, nil
	}

	owner, err := decommissionOwner(cfg)
	if err != nil {
		return ebss3.Residue{}, err
	}

	store, err := ebss3.New(*cfg.Node.EBSS3, app.CacheNamespace(owner, cfg.Node.Site), awscreds.Default())
	if err != nil {
		return ebss3.Residue{}, fmt.Errorf("node.ebs_s3: %w", err)
	}

	residue, err := store.Residue(ctx)
	if err != nil {
		return ebss3.Residue{}, fmt.Errorf("node.ebs_s3: %w", err)
	}

	return residue, nil
}

// refuseLiveCompute refuses a site's purge while any of the deployment's compute is
// not terminated, as the inventories read now say; a control plane still running can
// order more, so it is stopped first, as an ec2 node is (the operator's order, which the
// docs and the refusal state): its pool's hosts, and with jobs its job instances too (an ec2 node's
// own path has just accounted for those). Anything running, or able to start again, may
// run a job reading the cache, and a node that publishes after the purge undoes it. A
// pool host is the pool's to release, by drain on proof (`billet pool release`), never
// this command's to terminate.
func refuseLiveCompute(
	ctx context.Context, env cli.Env, owner, region, endpoint string, creds awscreds.Source,
	compute computeReader, jobs bool,
) error {
	instances, hosts, err := compute(ctx, owner, region, endpoint, creds)
	if err != nil {
		return fmt.Errorf("list this deployment's compute, which must all be gone before its site's cache "+
			"is purged: %w", err)
	}
	if !jobs {
		instances = nil
	}
	if len(instances) == 0 && len(hosts) == 0 {
		fmt.Fprintf(env.Stdout, "compute  none of this deployment's is left in %s\n", region)

		return nil
	}

	for _, instance := range instances {
		fmt.Fprintf(env.Stdout, "instance %s (%s)\n", instance.ID, instance.Name)
	}
	pool, nodes := 0, 0
	for _, host := range hosts {
		if host.Order == "" {
			nodes++
			fmt.Fprintf(env.Stdout, "host     %s (%s, a configured node's own, tagged %s)\n", host.ID, host.State,
				ec2.NodeOwnerTagKey)

			continue
		}
		pool++
		fmt.Fprintf(env.Stdout, "host     %s (%s, order %s)\n", host.ID, host.State, host.Order)
	}

	return fmt.Errorf("%d job instance(s), %d pool host(s) and %d configured node host(s) of this deployment "+
		"are not terminated, and a job on one may be using the site's cache; stop the ec2 node so its jobs "+
		"drain, release the pool's hosts (`billet pool release`), stop the control plane so the pool orders no "+
		"more, stop billet on each configured node and terminate its instance or take its %s tag off, and "+
		"re-run once they are gone", len(instances), pool, nodes, ec2.NodeOwnerTagKey)
}

// decommissionInstances lists the deployment's instances and, with --yes and
// --terminate-instances, tears them down. Live instances without --terminate-instances
// are FATAL: they may be running jobs, and the cache purge below must not proceed
// while compute that depends on it is alive.
func decommissionInstances(
	ctx context.Context, env cli.Env, cfg *config.Config, owner string, creds awscreds.Source,
	yes, terminateInstances bool,
) error {
	p, err := ec2.New(owner, *cfg.Node.EC2, ec2.WithCredentials(creds))
	if err != nil {
		return fmt.Errorf("node.ec2: %w", err)
	}

	instances, err := p.List(ctx)
	if err != nil {
		return fmt.Errorf("node.ec2: list instances: %w", err)
	}

	if len(instances) == 0 {
		fmt.Fprintf(env.Stdout, "instances none running for this deployment\n")

		return nil
	}

	for _, instance := range instances {
		fmt.Fprintf(env.Stdout, "instance %s (%s)\n", instance.ID, instance.Name)
	}

	if !terminateInstances {
		return fmt.Errorf("%d instance(s) are still live — stop the node so their jobs drain, then "+
			"re-run; or pass --terminate-instances to force-terminate them (which FAILS any job "+
			"still running)", len(instances))
	}
	if !yes {
		return errors.New("--terminate-instances deletes running compute, so it also needs --yes")
	}

	for _, instance := range instances {
		if _, err := p.Destroy(ctx, instance.ID); err != nil {
			return fmt.Errorf("node.ec2: terminate %s: %w", instance.ID, err)
		}
		fmt.Fprintf(env.Stdout, "instance %s terminated\n", instance.ID)
	}

	return nil
}

// decommissionCache purges the deployment's EBS+S3 cache once compute is gone.
func decommissionCache(
	ctx context.Context, env cli.Env, cfg *config.Config, owner string, creds awscreds.Source, yes bool,
) error {
	if cfg.Node.EBSS3 == nil {
		return nil // a compute-only ec2 node has no cache to purge
	}

	if !yes {
		fmt.Fprintf(env.Stdout, "cache    would purge the ebs-s3 cache (owned snapshots, volumes and S3 state)\n")

		return nil
	}

	store, err := ebss3.New(*cfg.Node.EBSS3, app.CacheNamespace(owner, cfg.Node.Site), creds)
	if err != nil {
		return fmt.Errorf("node.ebs_s3: %w", err)
	}

	report, err := store.Purge(ctx)
	if err != nil {
		return fmt.Errorf("node.ebs_s3: %w", err)
	}

	fmt.Fprintf(env.Stdout, "cache    purged %d snapshot(s), %d volume(s), %d state object(s)",
		report.Snapshots, report.Volumes, report.StateObjects)
	if report.CacheObjects > 0 {
		fmt.Fprintf(env.Stdout, ", %d cache object(s)", report.CacheObjects)
	}
	if report.SkippedForeign > 0 {
		fmt.Fprintf(env.Stdout, "; skipped %d resource(s) owned by another deployment", report.SkippedForeign)
	}
	fmt.Fprintln(env.Stdout)

	return nil
}
