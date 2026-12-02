// Command billet runs a self-hosted GitHub Actions runner platform.
//
// One binary, two roles. `billet server` is the control plane: it long-polls
// GitHub for assigned jobs, owns the capacity ledger, and tells nodes what to
// launch. `billet node` is a compute host: it runs a provider and launches
// instances. A single-machine deployment runs both, side by side, talking over
// loopback — there is no combined mode and no flag for one.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"

	"github.com/junioryono/billet/internal/ops/host"

	"github.com/junioryono/billet/internal/ops/setup"
	opsworkspaces "github.com/junioryono/billet/internal/ops/workspaces"
	"github.com/junioryono/billet/internal/ops/ws"

	"github.com/junioryono/billet/internal/ops/sealingops"

	"github.com/junioryono/billet/internal/ops/fleetops"

	opsimages "github.com/junioryono/billet/internal/ops/images"
	"github.com/junioryono/billet/internal/ops/logs"

	"github.com/junioryono/billet/internal/ops/cache"

	"github.com/junioryono/billet/internal/ops/guest"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/notices"
	"github.com/junioryono/billet/internal/version"
)

// commands takes the lifecycle so the two long-running roles can close over it.
//
// Only `server` and `node` can be hurried — the rest either exit on their own or
// have nothing running to wait for — so it is captured by those two rather than
// widening every command's signature or, worse, becoming package state.
func main() {
	// THE REFUSAL MARK IS TAKEN BEFORE ANY COMMAND RUNS, so no billet this one
	// starts can write it and take the lead of this one's refusal.
	mark := os.Getenv(cli.RefusalMarkEnv)
	_ = os.Unsetenv(cli.RefusalMarkEnv)

	env := cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: os.Stdin, Getenv: os.Getenv, RefusalMark: mark}

	os.Exit(cli.Main(os.Args[1:], env, commands, os.Exit))
}

func commands(lc *cli.Lifecycle) []cli.Command {
	return []cli.Command{
		{Name: "server", Summary: "run the control plane (run `billet node` alongside it to run jobs here)",
			Run: func(ctx context.Context, env cli.Env, args []string) error { return cmdServer(ctx, env, lc, args) }},
		{Name: "node", Summary: "run a compute host that dials a control plane",
			Run: func(ctx context.Context, env cli.Env, args []string) error { return cmdNode(ctx, env, lc, args) }},
		{Name: "nodes", Summary: "approve the machines asking to join this deployment",
			Run: fleetops.Nodes},
		{Name: "join", Summary: "join this machine to a deployment, or take a joining node's half on its control plane",
			Run: host.Join},
		{Name: "ca", Summary: "issue the certificates nodes authenticate with",
			Run: fleetops.CA},
		{Name: "leases", Summary: "show capacity held for compute nobody has accounted for",
			Run: fleetops.Leases},
		{Name: "workspaces", Summary: "show the workspaces and goldens this control plane runs, and record an operator's " +
			"request to suspend, resume or destroy one",
			Run: opsworkspaces.Run},
		{Name: "sealing", Summary: "keep the keys that seal what billet holds at rest: status, init, rotate, retire, " +
			"export and import",
			Run: sealingops.Run},
		{Name: "ws", Summary: "your own workspaces, from your own terminal: sign in to a control plane, then list, " +
			"create, fork, suspend, resume, remove and attach to them",
			Run: ws.Run},
		{Name: "pool", Summary: "show the rented bare-metal hosts the pool ordered; close an uncertain order, release a held join or a host",
			Run: fleetops.Pool},
		{Name: "jobs", Summary: "show which GitHub job a lease, or every lease of a run, ran, how it lived and what it did to the host",
			Run: fleetops.Jobs},
		{Name: "tests", Summary: "rank the tests jobs reported: the slowest, the most often failing and the flaky",
			Run: fleetops.Tests},
		{Name: "logs", Summary: "search what jobs wrote to their logs, across every job",
			Run: logs.Run},
		{Name: "usage", Summary: "export what each finished lease was charged, for a billing system",
			Run: fleetops.Usage},
		{Name: "alerts", Summary: "show what the alert rules have done, mute or unmute one, or send a destination a test notice",
			Run: fleetops.Alerts},
		{Name: "sessions", Summary: "show who is signed in at the edge, or revoke a session",
			Run: fleetops.Sessions},
		{Name: "applications", Summary: "register the programs that call the API, make and revoke their keys, " +
			"and set their quotas",
			Run: fleetops.Applications},
		{Name: "cache", Summary: "manage transparent Actions caching and install its conformance gate",
			Run: cache.Run},
		{Name: "check", Summary: "validate the config and state directory, then exit",
			Run: host.Check},
		{Name: "init", Summary: "generate a billet.yaml interactively",
			Run: setup.Init},
		{Name: "ami", Summary: "build and verify the machine image the ec2 backend launches",
			Run: opsimages.AMI},
		{Name: "runner", Summary: "report how close the pinned actions/runner is to being refused",
			Run: opsimages.Runner},
		{Name: "images", Summary: "verify the golden image a microVM guest boots from",
			Run: opsimages.Run},
		{Name: "fleet", Summary: "converge a fleet from this machine with the collection of this billet's release",
			Run: host.Fleet},
		{Name: "github-app", Summary: "create and install the GitHub App billet uses",
			Run: setup.GitHubApp},
		{Name: "migrate", Summary: "point a repository's workflows at this deployment's tiers",
			Run: setup.Migrate},
		{Name: "broker", Summary: "hold App keys for deployments that hold none, and mint their installation tokens",
			Run: setup.Broker},
		{Name: "teardown", Summary: "delete the scale sets billet created on GitHub",
			Run: fleetops.Teardown},
		{Name: "decommission", Summary: "remove the ec2 instances and cache billet made outside Terraform",
			Run: fleetops.Decommission},
		{Name: "local", Summary: "run the billet services on this machine, and back up or restore what makes " +
			"them this deployment",
			Run: host.Local},
		{Name: "drain", Summary: "stop admitting new work and let what is running finish",
			Run: fleetops.Drain},
		{Name: "resume", Summary: "start admitting work again after a drain",
			Run: fleetops.Resume},
		{Name: "force-destroy", Summary: "DESTROY compute that is still running a job, failing those builds",
			Run: fleetops.ForceDestroy},
		{Name: "rollout", Summary: "move this whole deployment to one release, and watch it converge",
			Run: host.Rollout},
		{Name: "host-upgrade", Summary: "replace billet on THIS machine transactionally, with rollback",
			Run: host.Upgrade},
		{Name: "converge-guard", Summary: "hold the upgrade root's one claim for a converge, so no transaction " +
			"moves this host under it",
			Run: host.ConvergeGuard},
		{Name: "release", Summary: "record which signed manifest produced the billet installed here",
			Run: host.Release},
		{Name: "uplink", Summary: "keep this host's traffic from filling its site's shared internet line",
			Run: host.Uplink},
		{Name: "guest", Summary: "run inside a job's VM: report what the job did there to its node, as the " +
			"guest's own unverified view",
			Run: guest.Run},
		{Name: "acceptance", Summary: "stand an ISOLATED deployment up beside this one, run a real job on " +
			"it, and destroy exactly what it made",
			Run: cmdAcceptance},
		{Name: "status", Summary: "show cluster status",
			Run: cmdStatus},
		{Name: "version", Summary: "print version information",
			Run: cmdVersion},
	}
}

func cmdServer(ctx context.Context, env cli.Env, lc *cli.Lifecycle, args []string) error {
	// `billet server retire` is a controller's retirement, an operator command
	// that runs under a converge guard; it never starts the plane.
	if len(args) > 0 && args[0] == "retire" {
		return host.ServerRetire(ctx, env, args[1:])
	}

	fs := cli.NewFlagSet("billet server", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	dryRun := fs.Bool("dry-run", false,
		"connect to GitHub and advertise ZERO capacity: proves the whole path without accepting a job")
	upgradeProbe := fs.Bool("upgrade-probe", false,
		"open candidate state without polling, dispatching, or accepting workload")
	holdProbeFlag := fs.Bool("upgrade-probe-hold", false,
		"with --upgrade-probe, stay up until stopped instead of exiting once ready; the "+
			"Ansible role's Type=notify probe unit passes this")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if *dryRun && *upgradeProbe {
		return errors.New("billet server: --dry-run and --upgrade-probe are mutually exclusive")
	}
	if *holdProbeFlag && !*upgradeProbe {
		return errors.New("billet server: --upgrade-probe-hold needs --upgrade-probe")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Server == nil {
		return fmt.Errorf("%s has no server section", *cfgPath)
	}
	if len(cfg.GitHubTargets()) == 0 {
		return fmt.Errorf("%s has no github section and no targets; run `billet github-app create` first", *cfgPath)
	}

	// THE CONTROL PLANE RUNS NO COMPUTE. A single machine runs `billet server` and
	// `billet node` as two processes over loopback.
	//
	// A control plane with no nodes advertises nothing, so an empty fleet is harmless:
	// GitHub is told zero and assigns nothing.
	//
	// --dry-run remains for proving the GitHub path while advertising zero.

	return runServer(ctx, env, lc, cfg, *dryRun, *upgradeProbe, *holdProbeFlag)
}

func cmdNode(ctx context.Context, env cli.Env, lc *cli.Lifecycle, args []string) error {
	// THE NODE'S OWN SUBCOMMANDS, before the role's flags: the endpoint
	// migration and the receipt are commands about the node this host runs,
	// invoked by the role and never by the service.
	if len(args) > 0 {
		switch args[0] {
		case "migrate-endpoint":
			return host.NodeMigrate(ctx, env, args[1:])
		case "repair-unit":
			return host.NodeRepairUnit(ctx, env, args[1:])
		case "receipt":
			return host.NodeReceipt(ctx, env, args[1:])
		case "ending":
			return host.NodeEnding(ctx, env, args[1:])
		case "config-change":
			return host.NodeConfigChange(ctx, env, args[1:])
		case "thin-pool":
			return host.NodeThinPool(ctx, env, args[1:])
		}
	}

	fs := cli.NewFlagSet("billet node", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	enroll := fs.Bool("enroll", false,
		"ask the control plane to admit this machine, then wait for an operator to approve it")
	caFingerprint := fs.String("ca-fingerprint", "",
		"the control plane's CA fingerprint, from `billet ca show` (required with --enroll)")
	joinToken := fs.String("join-token", "",
		"a short-lived token from `billet ca token` (required with --enroll)")
	bootstrapAddr := fs.String("bootstrap-addr", "",
		"the control plane's enrollment address, when it serves one separately; overrides "+
			"node.bootstrap_addr and defaults to node.server_addr (with --enroll)")
	upgradeProbe := fs.Bool("upgrade-probe", false,
		"initialize the candidate provider without dialing or accepting workload")
	holdProbeFlag := fs.Bool("upgrade-probe-hold", false,
		"with --upgrade-probe, stay up until stopped instead of exiting once ready; the "+
			"Ansible role's Type=notify probe unit passes this")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if *enroll && *upgradeProbe {
		return errors.New("billet node: --enroll and --upgrade-probe are mutually exclusive")
	}
	if *holdProbeFlag && !*upgradeProbe {
		return errors.New("billet node: --upgrade-probe-hold needs --upgrade-probe")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Node == nil {
		return fmt.Errorf("%s has no node section", *cfgPath)
	}

	if len(cfg.Node.ControlPlanes()) == 0 {
		return fmt.Errorf("%s has no node.server_addr or node.server_addrs, so this host does not know which "+
			"control plane to dial", *cfgPath)
	}

	// BEFORE ANYTHING ELSE, because enrolling is what produces the bundle
	// everything below reads.
	if *enroll {
		return fleetops.EnrollNode(ctx, env, cfg, fleetops.BootstrapBase(cfg, *bootstrapAddr), *caFingerprint, *joinToken, "")
	}

	upgrader, err := host.NodeUpgrader(cfg, *cfgPath)
	if err != nil {
		return err
	}

	// THE IDENTITY, ITS LOCK AND THE PROVIDER, IN THAT ORDER: see app.OpenNode.
	n, err := app.OpenNode(ctx, cfg, app.NodeOptions{
		Upgrader: upgrader, Probe: *upgradeProbe,
		// systemd's name for this process, which its ending is recorded under.
		InvocationID: env.Getenv("INVOCATION_ID"),
	})
	if err != nil {
		return err
	}

	defer func() {
		if err := n.Close(); err != nil {
			slog.Default().Warn("could not release the deployment lock", "error", err)
		}
	}()

	if *upgradeProbe {
		if err := host.NotifyReady(env); err != nil {
			return fmt.Errorf("node upgrade-probe readiness: %w", err)
		}
		host.HoldProbe(ctx, env, *holdProbeFlag, fmt.Sprintf(host.NodeProbeReadyFormat, n.Name()))

		return nil
	}

	// AFTER THE PROBE, which runs beside the service that holds the port.
	served, err := app.ServeMetrics(ctx, "node", cfg.Node.Metrics,
		n.UsageMetrics(), n.KernelMappingMetrics(), n.GitMetrics(), n.PowerMetrics(), n.CacheBreakerMetrics(),
		n.RootPoolMetrics())
	if err != nil {
		return err
	}

	defer served.Close(ctx)

	// THE HANDLER BEFORE THE REPORT that says this process has one, and neither
	// for a probe, which is not the node a stop is asking.
	stopDrainRequests := lc.HandleDrainRequests()
	defer stopDrainRequests()
	host.PublishNodeDrainReport(cli.HostOS)

	return n.Run(ctx, nodeHost(env, lc, cli.HostOS))
}

// nodeHost is what the node takes from this process and machine: the service
// manager's notification, the drain request a stop may carry, the second
// signal, stdout, and where the registration record is published on platform.
func nodeHost(env cli.Env, lc *cli.Lifecycle, platform string) app.NodeHost {
	return app.NodeHost{
		Ready:                  func() error { return host.NotifyReady(env) },
		DrainRequested:         host.NodeDrainRequested,
		Hurry:                  lc.Hurry(),
		Out:                    env.Stdout,
		RegistrationRecordPath: host.NodeRegistrationRecordPath(platform),
	}
}

func cmdVersion(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet version", env.Stdout)
	showNotices := fs.Bool("notices", false,
		"print the licenses of the third-party software this binary contains")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *showNotices {
		fmt.Fprint(env.Stdout, notices.Text())

		return nil
	}

	// The release version, not just the revision. This printed a bare commit sha,
	// which is true and unhelpful: an operator comparing what is installed against
	// what was released has to go and look the sha up.
	fmt.Fprintf(env.Stdout, "billet %s\n", version.String())

	if info, ok := debug.ReadBuildInfo(); ok {
		fmt.Fprintf(env.Stdout, "  go %s\n", info.GoVersion)
	}

	return nil
}
