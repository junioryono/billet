package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/ops/cache"
	"github.com/junioryono/billet/internal/ops/fleetops"

	opsimages "github.com/junioryono/billet/internal/ops/images"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/hostauthority"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/wirecert"
)

// checkOptions is what a caller asks one check run to do. A struct rather than
// a parameter list because `billet check` is not the only caller any more, and
// a bool pair is exactly the shape a second caller gets silently wrong.
type checkOptions struct {
	configPath string
	// authorize additionally DRY-RUNs a launch against AWS, proving the ec2
	// role may RunInstances.
	authorize bool
	// maintenanceProbe is the host-upgrade transaction's quiescent probe: it
	// crosses the maintenance fence and skips every network call.
	maintenanceProbe bool
	// showAddress prints a node's own public addresses (#1437), which every other line of the
	// check counts and never names: on a node at home they are its owner's.
	showAddress bool
}

// githubVerdict is what the App verification ESTABLISHED, carried as a value
// rather than left for a caller to infer from printed text.
//
// FIVE STATES, BECAUSE FOUR OF THEM ARE NOT A PASS AND THEY ARE NOT THE SAME
// FACT. "Never attempted" (a maintenance run skips the network entirely),
// "attempted and could not reach a verdict" (offline), and "attempted and
// refused" are different things to tell an operator and different things for a
// caller to act on — and the reason this type exists at all is that a caller
// which only made the refusal fatal would accept "never attempted" as proof.
// The fifth is "there was nothing to verify", which only a node-only host
// reaches: config validation requires a github section for the server role.
//
// The zero value is githubNotConfigured, which is the safe direction: a caller
// that forgets to set it cannot read a pass out of it.
type githubVerdict int

const (
	// githubNotConfigured is a config with no github: section — a node-only
	// host, where there is nothing to verify.
	githubNotConfigured githubVerdict = iota
	// githubSkipped means the verification never ran.
	githubSkipped
	// githubUnverifiable means it ran and could not reach a verdict.
	githubUnverifiable
	// githubFailed means GitHub refused the credential.
	githubFailed
	// githubVerified means the App is installed on the configured org with the
	// exact permissions billet requested.
	githubVerified
)

// String names the verdict, so a diagnostic reads as a fact rather than an
// integer.
func (v githubVerdict) String() string {
	switch v {
	case githubNotConfigured:
		return "not configured"
	case githubSkipped:
		return "skipped"
	case githubUnverifiable:
		return "unverifiable"
	case githubFailed:
		return "failed"
	case githubVerified:
		return "verified"
	}

	return "unknown"
}

// checkReport is what a run ESTABLISHED, for a caller that has to act on it.
//
// It carries the GitHub verdict only. Everything else `billet check` reports is
// either fatal (returned as the error) or an advisory band it prints and does
// not prove — an unresolved AMI, an inconclusive SQS or instance-profile or
// cache probe, launch authority left unchecked without --authorize, and the
// provider host probes that say in their own output that they do not prove
// every launch requirement. A caller must not read this report as "everything
// check printed is established"; `billet local up` gates on the field below and
// says plainly what it did not prove.
type checkReport struct {
	github githubVerdict
}

// cmdCheck is the explicit "is this deployment sane" command.
//
// It opens the ledger through OpenAdmin, so it answers WHILE the control plane
// is running — which is exactly when an operator reaches for it, and when
// opening exclusively made it useless. It still migrates when nothing holds the
// directory, so a first run sets the schema up; against a live plane it verifies
// and refuses rather than upgrading a schema that plane is using.
func Check(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet check", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	authorize := fs.Bool("authorize", false,
		"also DRY-RUN a launch against AWS to prove the ec2 role may RunInstances "+
			"(a DryRun has no side effect); teardown cannot be dry-run, so "+
			"ec2:TerminateInstances stays advisory")
	maintenanceProbe := fs.Bool("maintenance-probe", false,
		"this run is the host-upgrade transaction's quiescent probe: open the ledger "+
			"through the maintenance fence, skip the App verification and the network probes "+
			"(what the check opens to run, an App key held in SSM included, is still reached), "+
			"and do not compare the installed manifest's record, which billet host-upgrade writes "+
			"only once it commits (local and cluster checks still run)")
	showAddress := fs.Bool("show-address", false,
		"also print the public addresses this node refuses to every workspace as its own "+
			"(node.egress.own_address), which the check otherwise only counts")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	_, err := runCheck(ctx, env, checkOptions{
		configPath:       *cfgPath,
		authorize:        *authorize,
		maintenanceProbe: *maintenanceProbe,
		showAddress:      *showAddress,
	})

	return err
}

// runCheck performs a check and reports what it established. It prints as it
// goes, because the report IS the product for an operator; the return value
// exists for a caller that has to make a decision on the outcome.
func runCheck(ctx context.Context, env cli.Env, opts checkOptions) (checkReport, error) {
	var report checkReport

	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return report, err
	}
	fmt.Fprintf(env.Stdout, "config   %s\n", opts.configPath)

	// THE HOST'S GUARD, before anything that could take long: a converge holding
	// this host is the answer to why a rollout is refusing it, and a guard older
	// than a day is one somebody has forgotten.
	checkGuard(env)

	if runtime.GOOS == "linux" {
		reportNeedrestart(ctx, env.Stdout, "/")
	}

	// THE FLAG ALONE, not BILLET_MAINTENANCE: an operator who exported that would
	// lose a real mismatch, and every billet that reads this lists the flag, which
	// the Ansible role passes to any that does.
	reportInstalledProvenance(env.Stdout, checkRelease(), opts.maintenanceProbe)

	if runtime.GOOS == "linux" && cfg.Node != nil {
		reportLockDir(env.Stdout, cfg.Node.LockDir, checkUnitProperties(ctx))
	}

	// The probe flag skips the network; so does the BILLET_MAINTENANCE
	// environment variable — for the SKIPS ONLY, never the fence. The env form
	// exists for binary-vintage compatibility: the Ansible upgrade transaction
	// sets it for whatever billet it is driving, and an older billet keys both
	// its fence bypass and its preflight skip on it, while in this billet it
	// can only make the check quieter — skipping probes cannot authorize a
	// write, which is why it is safe where the fence bypass was not.
	skipNetworkProbes := opts.maintenanceProbe || env.Getenv("BILLET_MAINTENANCE") == "1"

	// A fatal GitHub verdict is returned at the END, after every local section
	// has reported: check is the command an operator reaches for when something
	// is wrong, and a stale installation_id must not hide the local diagnostics.
	// The node's cache verdict is deferred the same way and for the same reason.
	var githubFailure, cacheFailure, workspacesFailure error

	// EVERY TARGET, EACH ON ITS OWN LINES. A deployment serving several owners
	// holds one App per owner, and a check that verified one and reported "the
	// App is fine" would be vouching for a credential it never tested.
	targets := cfg.GitHubTargets()

	for _, target := range targets {
		switch {
		case len(targets) > 1:
			fmt.Fprintf(env.Stdout, "target   %s: %s (app %d, installation %d)\n",
				target.Name, app.DescribeGitHubTarget(target), target.AppID, target.InstallationID)
		case target.IsRepository():
			fmt.Fprintf(env.Stdout, "repo     %s (app %d, installation %d)\n",
				target.Repository, target.AppID, target.InstallationID)
		default:
			fmt.Fprintf(env.Stdout, "org      %s (app %d, installation %d)\n",
				target.Org, target.AppID, target.InstallationID)
		}

		// WHERE THE KEY CAME FROM, BECAUSE "THE APP KEY IS FINE" IS A DIFFERENT
		// FACT DEPENDING ON WHICH. An operator debugging a failover has to know
		// whether this host read a file of its own or the deployment's shared
		// store, and the two look identical in every other line of this report.
		fmt.Fprintf(env.Stdout, "app key  %s\n", app.KeyLocation(cfg, target))

		if cfg.Server != nil && cfg.Server.TokenBroker != nil {
			verdict, err := checkBrokerTokens(ctx, env, cfg, target, skipNetworkProbes)
			if err != nil {
				githubFailure = errors.Join(githubFailure, err)
			}

			report.github = worseGitHubVerdict(report.github, verdict)

			continue
		}

		key, err := app.ResolveAppKey(ctx, cfg, target)
		if err != nil {
			return report, err
		}

		// PROVED LIVE, not just parsed: the key signs a JWT GitHub accepts, the
		// App is installed, the installation id matches, and the permissions are
		// exactly what billet requested for the target's scope — every mismatch
		// fatal in both directions. Offline is ADVISORY here (this command still
		// has local facts worth reporting) and it says so by name, because "check
		// passed" while unverified is exactly what a later `local up` must not
		// build on.
		var verdict githubVerdict

		switch {
		case skipNetworkProbes:
			verdict = githubSkipped
			fmt.Fprintf(env.Stdout, "github   (verification skipped during maintenance)\n")
		default:
			inst, err := github.VerifyAppAt(ctx, nil, app.GitHubAPIBase, target.AppID, key,
				app.GitHubTargetOf(target), target.InstallationID, app.InstallationActionsAccessOf(cfg, target.Name))
			switch {
			case errors.Is(err, github.ErrAppUnverifiable):
				verdict = githubUnverifiable
				fmt.Fprintf(env.Stdout, "github   UNVERIFIED: %v\n", err)
				fmt.Fprintf(env.Stdout, "         (the App may still be fine — this says the check could not "+
					"reach a verdict, and nothing may treat it as one)\n")
			case err != nil:
				verdict = githubFailed
				fmt.Fprintf(env.Stdout, "github   FAILED: %v\n", err)
				githubFailure = errors.Join(githubFailure, err)
			default:
				verdict = githubVerified
				fmt.Fprintf(env.Stdout, "github   verified: installation %d on %s, permissions exactly as "+
					"requested for %s\n", inst.ID, target.Path(), cli.WithArticle(string(target.Scope())))
			}
		}

		// THE WORST VERDICT WINS across targets: a deployment is verified only
		// when every credential it holds is.
		report.github = worseGitHubVerdict(report.github, verdict)

		// THE TARGET'S WORKSPACES APP, if it has one: a verdict fails the check as
		// the runner App's does, and could-not-tell and a missing key are said.
		// KEPT APART, so a runner-group check further down that reports only the first
		// GitHub failure still reports its own.
		if err := checkWorkspacesApp(ctx, env, cfg, target, skipNetworkProbes); err != nil {
			workspacesFailure = errors.Join(workspacesFailure, err)
		}
	}

	// The live hosts each tier's shape fits, read with the fleet below, and how
	// many live hosts there are; nil and zero without a server section.
	var (
		shapeHosts map[string][]string
		liveHosts  int
	)

	// THE UPGRADE ROOT'S ROOM, ON EVERY HOST: the preflight asks it of a node and of
	// a controller alike. ADVISORY, like the ledger's line below.
	reportUpgradeRoom(env, cfg)

	if cfg.Server != nil {
		fmt.Fprintf(env.Stdout, "listen   %s\n", cfg.Server.Listen)

		// WHAT A NODE DIALS IS NOT WHAT THIS BINDS, behind a router, and the router's
		// own table is outside anything this can read.
		if router := cfg.Server.TLSRouter; router != nil {
			fmt.Fprintf(env.Stdout, "router   nodes dial %s through a TLS-passthrough router", router.NodeAddr)
			if router.EnrollAddr != "" {
				fmt.Fprintf(env.Stdout, ", and enroll at %s", router.EnrollAddr)
			}
			fmt.Fprintln(env.Stdout)
		}

		// SAID OUT LOUD BECAUSE ITS ABSENCE IS A DECISION. A control plane with no
		// enrollment address does not admit machines over the network at all, and
		// an operator meets that as a handshake failure on the far side of the
		// deployment unless something here says so first.
		if cfg.Server.BootstrapListen != "" {
			fmt.Fprintf(env.Stdout, "enroll   %s\n", cfg.Server.BootstrapListen)
		} else {
			fmt.Fprintf(env.Stdout, "enroll   none; issue bundles with `billet ca issue <node>`\n")
		}
		fmt.Fprintf(env.Stdout, "ceiling  %d vCPU, %s\n", cfg.Server.MaxVCPU, cfg.Server.MaxMemory)

		// `billet check` is the command an operator reaches for WHEN SOMETHING IS
		// WRONG, which is exactly when the server is running. Opening the ledger
		// exclusively made it unusable at that moment.
		open := openStateAdmin
		if opts.maintenanceProbe {
			// The TYPED fence crossing. The environment variable used to bypass
			// the fence for any command that inherited it; now only this
			// explicit request does, and only for the check's quiescent probe.
			open = openStateMaintenance
		}
		// THE EXCLUSION AROUND THE OPEN, which creates the ledger and the identity
		// on a fresh host (`billet check` is the documented first step), released
		// once the handle exists: what follows is a diagnostic over that handle.
		acc, err := hostauthority.Open(ctx, cfg.Server.IdentityDir, hostauthority.Intent{Create: true, Wait: hostauthority.Wait})
		if err != nil {
			return report, err
		}

		db, err := open(ctx, cfg)
		if rerr := acc.Release(); rerr != nil {
			err = errors.Join(err, rerr)
		}

		if err != nil {
			if errors.Is(err, state.ErrMaintenance) {
				return report, fmt.Errorf("server state: %w\n(if this run IS the host-upgrade "+
					"transaction's quiescent probe, pass --maintenance-probe)", err)
			}

			return report, fmt.Errorf("server state: %w", err)
		}
		defer db.Close()

		// ASKED FOR EXPLICITLY, because an ADMIN open does not scan. The probe's
		// open path already ran the identical quick_check (OpenMaintenance is a
		// non-admin open, the same path `server --upgrade-probe` relies on), so
		// scanning again there would read the unbounded ledger twice inside the
		// upgrade's stopped-service window for the same verdict.
		if !opts.maintenanceProbe {
			if err := db.IntegrityCheck(ctx); err != nil {
				return report, fmt.Errorf("server state: %w", err)
			}
		}

		fmt.Fprintf(env.Stdout, "state    %s (ok, integrity verified)\n", cfg.Server.IdentityDir)

		// THE CONNECTIONS THIS DEPLOYMENT HOLDS, SAID BECAUSE THE SERVER'S
		// max_connections IS SHARED and an operator packing deployments on one
		// server adds these up; the pooler sentence because a pooler in front
		// looks like the answer and silently drops the claim's exclusion.
		if n := cfg.Server.LedgerConnections(); n > 0 {
			fmt.Fprintf(env.Stdout, "ledger   PostgreSQL, up to %d connections per process (the writer, the "+
				"controller claim, %d readers); a transaction-mode pooler cannot carry the claim or the "+
				"session settings\n", n, cfg.Server.LedgerReaderConnections())
		}

		// AN UNWATCHED BACKUP IS NOT ONE EITHER, which is the sibling of the rule
		// this whole area is built on. A timer that stopped firing looks exactly
		// like one that is working, and the day an operator finds out is the day
		// the archive was needed. ADVISORY throughout: this reports, and nothing
		// here decides whether the deployment may run.
		reportLocalBackupAge(ctx, env)
		reportLedgerRoom(env, cfg)
		reportEdgePreviews(env, cfg)
		reportPreviewContract(ctx, env, cfg, skipNetworkProbes, scrapeStripped)
		reportBackupAge(ctx, env, cfg, skipNetworkProbes)
		reportBedrockPrincipal(ctx, env, cfg, skipNetworkProbes, bedrockWhoami)

		reportTimer(ctx, env, "updates", deploy.UpgradeTimerName,
			"a recorded rollout waits on this host until somebody runs "+
				"billet host-upgrade --from-rollout")

		a, err := app.NewAllocator(cfg, db)
		if err != nil {
			return report, fmt.Errorf("capacity allocator: %w", err)
		}

		reportSealingKeys(ctx, env, cfg, a, skipNetworkProbes)

		// THE KEYS OWED THEIR REVOCATION BEFORE EITHER STORE IS ASKED: a store this host cannot
		// reach is when the count matters most.
		reportOwedHomeKeys(ctx, env, a)

		// A HOME CONFINED TO ITS OWNER, OR NO WORKSPACE (#1176): the file system's policy,
		// encryption, access points, mount targets and the client role's mint, each proved.
		if err := checkEFSHomes(ctx, env, cfg, a, skipNetworkProbes); err != nil {
			return report, err
		}

		// AND ON CEPHFS (#1157): the identity that provisions every home lives here, so its
		// client, its keyring and the cluster's answers are proved on this host. Not on the
		// upgrade's quiescent probe, which asks no remote service.
		switch {
		case cfg.HomesBackend() != config.HomesCephFS:
		case skipNetworkProbes:
			fmt.Fprintln(env.Stdout, "homes    the cephfs homes' cluster is not asked during maintenance")
		default:
			if err := checkCephHomes(ctx, env, *cfg.Server.Workspaces.Homes.CephFS); err != nil {
				return report, err
			}
		}

		// NOT ON THE UPGRADE'S QUIESCENT PROBE, whose stopped-service window pays for
		// every read, and which decides nothing from this.
		if !opts.maintenanceProbe {
			cache.ReportCacheWarmth(ctx, env, a)
		}
		registered, err := a.RegisteredNodes(ctx)
		if err != nil {
			return report, err
		}
		if len(registered) == 0 {
			fmt.Fprintln(env.Stdout, "fleet    no registered nodes")
		}
		for _, member := range registered {
			site := member.Site
			if site == "" {
				site = "local (implicit)"
			}
			liveness := "offline"
			if member.Live {
				liveness = "live"
				liveHosts++
			}
			fmt.Fprintf(env.Stdout, "fleet    %-24s at %s via %s (%s)\n", member.Name, site,
				member.Provider, liveness)
		}

		// AN ARCHITECTURE IS WRITTEN ONLY ONCE EVERY HOST CAN READ IT (ADR-022).
		// REFUSED, not reported: an older host stops on the file.
		hostWires, err := a.NodeWireVersions(ctx)
		if err != nil {
			return report, err
		}

		if err := archBeforeEveryHost(cfg, hostWires); err != nil {
			return report, err
		}

		// NOR A VERIFIED TART IMAGE (ADR-021): an older Mac's own image commands read
		// this file, and hand the reference to tart as a name.
		if err := tartVerifiedBeforeEveryHost(cfg, hostWires); err != nil {
			return report, err
		}

		reportUnverifiedTartTiers(env, cfg)

		// A VERIFIED DOCKER IMAGE IS SAID, not refused (ADR-037): placement passes over
		// an older Docker host, and nothing on one reads the file's image as a name.
		reportDockerVerifiedOlderHosts(env, cfg, hostWires)

		// AN AMI'S ARCHITECTURE IS READ WHERE THE AWS CREDENTIALS ARE. A control
		// plane whose file names no EC2 node cannot resolve its tiers' AMIs, so it
		// says who does rather than reading as if they were checked.
		reportUncheckedTierAMIs(env, cfg)

		// WHICH LIVE HOSTS EACH SHAPE FITS, for the tier lines below: a tier no
		// live host can place advertises and is assigned work all the same
		// (ADR-012), and its jobs wait however much else is free.
		if shapeHosts, err = a.ShapeHosts(ctx); err != nil {
			return report, err
		}

		// THE CEILING AGAINST EVERY REGISTERED HOST, offline ones included, because
		// this judges the configuration: a host down for a reboot comes back with
		// its whole contribution. ADVISORY, as in `billet status`; a host that has
		// never registered is invisible here, and `billet join accept` is what
		// raises the ceiling for one before it does.
		contributing, err := a.RegisteredContribution(ctx)
		if err != nil {
			return report, err
		}
		var (
			fleetVCPU   int
			fleetMemory config.ByteSize
		)
		for _, c := range contributing {
			fleetVCPU += c.VCPU
			fleetMemory += c.Memory
		}
		if below := CeilingBelow("registered", len(contributing), fleetVCPU, fleetMemory, cfg.Server); below != "" {
			fmt.Fprintf(env.Stdout, "ceiling  %s\n", below)
		}
	}

	if cfg.Node != nil {
		// WHAT THE GUESTS WILL ACTUALLY GET, DECIDED BEFORE ANYTHING THAT CAN
		// ABORT. The verdict is a fact about the configuration and needs nothing
		// else to be true: no certificate, no credentials, no network. Every other
		// step of this section can end the run — and a host still being
		// commissioned commonly has an unreadable bundle, no AWS credentials AND no
		// cache listener at once, which is exactly the operator who must not have
		// to fix the first two before being told about the third.
		//
		// PRINTED AFTER THE HEADER, because an absent node.name is filled in from
		// the certificate below, so there is no name to print before it.
		//
		// Its refusal is DEFERRED like the GitHub verdict, and for the same reason:
		// a store nothing can reach is a failed check, and it must not hide the
		// local diagnostics that come after it.
		var cacheLines []string

		cacheLines, cacheFailure = judgeNodeCache(cfg)

		// THE SAME DEFERRAL: an authority it cannot hand a guest fails the check at
		// the end, and hides nothing on the way.
		mirrorLines, mirrorFailure := judgeRegistryMirrors(ctx, cfg, skipNetworkProbes)
		cacheFailure = errors.Join(cacheFailure, mirrorFailure)
		printNodeReport := func() {
			printNodeCache(env, cacheLines)
			printFinding(env, "mirrors", mirrorLines)

			// THE HOST'S DRIVES, WITH THE REPORT EVERY PATH PRINTS: a node whose identity,
			// cluster or VMM cannot be reached is when its root pool's drive matters most,
			// and every return below carries this failure with the cache's (#707).
			if cfg.Node.Provider.RunsOnHost() {
				cacheFailure = errors.Join(cacheFailure, checkDriveWear(ctx, env, cfg, isRoot(), hostDriveWearOps))
			}
		}

		var bundle *wirecert.Bundle
		if cfg.Node.TLS != nil {
			b, err := app.NodeBundle(cfg)
			if err != nil {
				// NO HEADER HERE: this is the one path where the node's name was
				// never established. The verdict is printed anyway, because it
				// never depended on the name.
				printNodeReport()

				return report, errors.Join(cacheFailure, fmt.Errorf("node identity: %w", err))
			}
			bundle = b
		}

		site := cfg.Node.Site
		if site == "" {
			site = "local (implicit)"
		}
		fmt.Fprintf(env.Stdout, "node     %s at %s via %s -> %s\n", cfg.Node.Name, site,
			cfg.Node.Provider, strings.Join(cfg.Node.ControlPlanes(), ", "))
		printNodeReport()

		// THE OWN ADDRESS EVERY WORKSPACE IS REFUSED (#1437), counted and never named unless asked.
		reportOwnAddress(ctx, env, cfg, opts.showAddress, skipNetworkProbes)

		// WHAT THE NODE WILL OFFER, resolved as the node resolves it at startup, and
		// refused here for the reason it would be refused there (#755).
		if cfg.Node.Provider.RunsOnHost() {
			contribution, err := app.NodeContribution(cfg)
			if err != nil {
				return report, errors.Join(cacheFailure, fmt.Errorf("node memory: %w", err))
			}
			printNodeMemory(env, cfg, contribution)
			// WHAT THIS EC2 TYPE WAS MEASURED TO HOLD FOR ITSELF, or that it never was
			// (#1030): a warning, never a refusal, since Firecracker runs wherever
			// /dev/kvm does.
			if line, warning := app.NodeHostTypeLine(cfg); line != "" {
				prefix := "host     "
				if warning {
					prefix += "warning: "
				}
				fmt.Fprintln(env.Stdout, prefix+line)
			}

			// AND WHAT ITS MEMORY GUARD READS NOW (#754), refused here as the node's
			// start refuses a host that cannot read it.
			guard, err := app.NodeMemoryGuardLine(cfg)
			if err != nil {
				return report, errors.Join(cacheFailure, fmt.Errorf("node memory guard: %w", err))
			}
			if guard != "" {
				fmt.Fprintln(env.Stdout, guard)
			}
		}

		// Config validation proves the ec2 block is COHERENT. It cannot prove this
		// machine can act on it, and the difference is a deployment that validates
		// and then fails on the first job of the day.
		// THE COST BOUND IS PRINTED FOR EVERY REMOTE BACKEND, because every one of
		// them declares priced shapes; only the ec2 credential probe is ec2's.
		// NEITHER FINDING HIDES THE OTHER, which is why every return from here to
		// the end of this block carries the cache verdict with it. A host still
		// being configured commonly cannot reach AWS at all, and that is exactly
		// the host whose operator has to be told the cache is unreachable too.
		if !cfg.Node.Provider.RunsOnHost() {
			if err := PrintRemoteCost(env, cfg); err != nil {
				return report, errors.Join(cacheFailure, err)
			}
		}

		if cfg.Node.Provider == config.ProviderEC2 && cfg.Node.EC2 != nil {
			if err := checkEC2Credentials(ctx, env, cfg, bundle, opts.authorize, skipNetworkProbes); err != nil {
				return report, errors.Join(cacheFailure, err)
			}
		}

		// THE CEILINGS ARE PRINTED WHETHER OR NOT AWS CAN BE REACHED, and the split
		// is the point: they are facts about the configuration, and the backend's
		// acceptance requires them visible before work is admitted. A check that
		// reported them only when it could also reach AWS would say nothing on the
		// machine where somebody is still writing the config — which is the one
		// moment the sentence is useful.
		if cfg.Node.Provider == config.ProviderCodeBuild && cfg.Node.CodeBuild != nil {
			printCodeBuildCeilings(env, cfg)

			if !skipNetworkProbes {
				if err := checkCodeBuildLive(ctx, env, cfg, bundle); err != nil {
					return report, errors.Join(cacheFailure, err)
				}
			}
		}

		if cfg.Node.Ceph != nil {
			// BEFORE THE CLUSTER, which can return early: whether LVM scans the mapped
			// images is this host's own configuration, and may be what explains a
			// cluster that is not answering (#922).
			reportLVMFilter(ctx, env)

			if err := checkCephCluster(ctx, env, cfg.Node.Ceph, cfg.Node.CachePoolFillPercent()); err != nil {
				return report, errors.Join(cacheFailure, err)
			}

			reportKernelMappings(ctx, env, cfg)
		}

		// ON AWS METAL, THE SITE'S STORE IS EBS AND S3, and its volumes attach only to
		// the instance this node runs on, in their own zone (ADR-030).
		if cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.EBSS3 != nil && !skipNetworkProbes {
			if err := checkMetalCacheStore(ctx, env, cfg, bundle, app.ThisInstance); err != nil {
				return report, errors.Join(cacheFailure, err)
			}
		}

		// AFTER THE STORAGE, because the storage belongs to the SITE and this belongs
		// to the machine: a cluster a host cannot reach is wrong for every node there,
		// while a missing /dev/kvm is wrong for this one. An operator reading a wall
		// of output acts on the first thing it names, and the shared fault is the more
		// useful one to name first.
		if cfg.Node.Provider == config.ProviderFirecracker && cfg.Node.Firecracker != nil {
			if err := checkFirecrackerHost(ctx, env, cfg); err != nil {
				return report, errors.Join(cacheFailure, err)
			}
			// REPORTED, NEVER FATAL: a stale image is maintenance information, and
			// the failure this line exists to catch is a refresh timer that stopped
			// firing, which looks exactly like one that is working.
			reportGuestImageFreshness(ctx, env, cfg)
			opsimages.ReportImageComponents(ctx, env, cfg)
			opsimages.ReportImageArchitectures(ctx, env, cfg)
			if !skipNetworkProbes {
				opsimages.ReportChannelImage(ctx, env, cfg)
			}
		}

		// A DOCKER TIER RUNNING BILLET'S IMAGE resolves it from this node's record
		// (ADR-037). REPORTED: a tier with nothing to run refuses its own launches.
		if cfg.Node.Provider == config.ProviderDocker {
			opsimages.ReportDockerImages(ctx, env, cfg)
		}

		if cfg.Node.Provider == config.ProviderTart {
			if err := checkTartHost(ctx, env, cfg, skipNetworkProbes); err != nil {
				return report, errors.Join(cacheFailure, err)
			}
		}
	}

	for i := range cfg.Sites {
		fmt.Fprintf(env.Stdout, "site     %-24s %s\n", cfg.Sites[i].Name, cfg.Sites[i].Store)
	}

	// Per-host policy decides what each machine may run and how many macOS
	// guests it may hold. Validating it without showing it means an operator who
	// restricted a host has no way to confirm billet read what they meant.
	for i := range cfg.Nodes {
		p := &cfg.Nodes[i]

		backend := "provider unset"
		if p.Provider != "" {
			backend = string(p.Provider)
		}

		guests := "no guest_os allowlist"
		if len(p.GuestOS) > 0 {
			guests = fmt.Sprintf("guest_os %v", p.GuestOS)
		}

		// Say WHERE the number came from, and do not report a macOS capability
		// the host cannot have. A Firecracker host printed "max 2 macOS (Apple
		// default)", which is true of the config field and false of the machine:
		// macOS guests need Apple hardware — tart on a Mac somebody owns, or a
		// codebuild MAC_ARM fleet AWS operates — and config owns that allowlist.
		// And a host whose allowlist excludes macOS has an effective limit of
		// zero — reporting that as "0 (default)" reads as though billet's
		// default were zero, sending the operator to the wrong field entirely.
		var macOS string

		switch {
		case p.Provider != "" && !p.Provider.ServesMacOS():
			macOS = fmt.Sprintf("macOS n/a (%s cannot run macOS guests)", p.Provider)
		case !p.AllowsGuestOS(config.GuestMacOS):
			macOS = "no macOS (excluded by guest_os)"
		case p.MacOSVMLimit == nil && cfg.MacOSFleetProvider(p.Name) != "":
			// A REMOTE BACKEND HAS NO APPLE DEFAULT. Its Macs are a fleet AWS
			// operates under its own agreement, so the number is required rather
			// than assumed the moment a macOS tier targets the node — and until
			// then the honest line is that nothing has been declared, not a "2"
			// attributed to Apple. Asked of config rather than of p.Provider so
			// there is one answer to "is this node a fleet"; for a config that
			// LOADED the two agree, because validation requires the limit the
			// moment the pinned tiers alone say the node is remote — which is
			// why a mutation back to p.Provider survives the rendering test and
			// is redundant rather than uncovered.
			macOS = "macOS limit undeclared (a macOS tier pinned here requires macos_vm_limit)"
		case p.MacOSVMLimit == nil:
			macOS = fmt.Sprintf("max %d macOS (Apple default)", p.MacOSLimit())
		default:
			macOS = fmt.Sprintf("max %d macOS", p.MacOSLimit())
		}

		fmt.Fprintf(env.Stdout, "  policy %-14s %-12s %-24s %s\n", p.Name, backend, guests, macOS)
	}

	fmt.Fprintf(env.Stdout, "tiers    %d\n", len(cfg.Tiers))

	// ONE VERDICT PER RUNNER GROUP PER TARGET, shared across the tiers that name
	// it. Every untrusted tier lands in the default group, so without this a
	// deployment with four of them asks GitHub the same question four times and
	// prints the same failure four times.
	reach := map[string]error{}

	// Set once a group lookup could not be answered, so every later tier says
	// its group was not probed rather than printing nothing about it.
	groupsUndecided := false

	for i := range cfg.Tiers {
		t := &cfg.Tiers[i]

		intercept := ""
		if t.Intercept {
			intercept = "  cache-intercept"
		}
		// The whole list, joined. Printing t.Provider alone showed a BLANK backend
		// for any tier written with `providers:` — and `billet check` is the one
		// place an operator looks to confirm what they configured, so a field that
		// silently reads empty is worse than no field at all.
		backends := make([]string, 0, 2)
		for _, kind := range t.AcceptableProviders() {
			backends = append(backends, string(kind))
		}

		reserved := ""
		if t.Reserved > 0 {
			reserved = fmt.Sprintf("  reserved:%d", t.Reserved)
		}

		onTarget := ""
		if len(targets) > 1 {
			onTarget = "  target:" + t.Target
		}

		// WHICH DECLARATION MADE IT, so the scale sets one `targets:` tier became
		// are never a surprise.
		if t.Declaration != "" {
			onTarget += "  from:" + t.Declaration
		}

		fmt.Fprintf(env.Stdout, "  %-34s %2d vCPU  %8s  %s/%s%s%s%s\n",
			fleetops.TierDisplay(t), t.VCPU, t.Memory, strings.Join(backends, ","), t.GuestOS,
			reserved, intercept, onTarget)

		// A SHAPE NO LIVE HOST CAN PLACE, said where the tier is listed (#140).
		// ADVISORY: a host that can is perhaps offline, or not enrolled yet, and
		// the tier's jobs wait until one registers. Said only when some host is
		// live, because with none every tier would say it and the fleet line
		// above has said why.
		if hosts, read := shapeHosts[t.Label]; read && len(hosts) == 0 && liveHosts > 0 {
			fmt.Fprintf(env.Stdout, "           UNPLACEABLE: no live host can place this shape (its providers, "+
				"each host's policy, size and macOS slots); its jobs are assigned and wait until one registers\n")
		}

		// THE SERVER REFUSES ON THIS AND CHECK USED TO PASS OVER IT.
		//
		// A trusted tier's runner group is verified at server startup, so a
		// deployment whose group is missing or misconfigured got a green check
		// and then failed to start — with `billet init` having printed that this
		// step confirms "any runner-group policy". Two operators hit exactly that
		// as their first failure on a fresh host.
		//
		// Reported per tier rather than aggregated: the group is a property of
		// the tier, and an operator with several needs to know WHICH one.
		// ONLY WHEN THE APP ITSELF WAS VERIFIED. An unreachable GitHub is
		// ADVISORY for the installation probe — check still has local facts
		// worth reporting — and a group lookup against the same unreachable API
		// cannot reach a verdict either. Running it anyway turned "could not
		// tell" into "failed", which is the distinction this command is careful
		// about everywhere else. Maintenance skips it for free: the verdict is
		// githubSkipped, not verified.
		if report.github == githubVerified {
			skipped, err := checkTierRunnerGroup(ctx, cfg, t, reach)

			switch {
			// GITHUB COULD NOT ANSWER, which is not a verdict about the group:
			// measured 2026-09-28 as `list runner groups: HTTP 503: github-launch
			// service unavailable` failing a converge whose App had just verified.
			// Advisory like the App probe's own UNVERIFIED, and it stops the later
			// tiers' lookups the same way, since report.github is no longer
			// verified.
			case err != nil && ctx.Err() == nil && github.Undecided(err):
				groupsUndecided = true
				report.github = worseGitHubVerdict(report.github, githubUnverifiable)
				fmt.Fprintf(env.Stdout, "           runner group UNVERIFIED: %v\n", err)
				fmt.Fprintf(env.Stdout, "           (GitHub could not answer; this says nothing about the "+
					"group, and nothing may treat it as a verdict)\n")

				// BUT A CONTAINER POOL NOT PROVED PRIVATE IS ONE THE SERVER REFUSES
				// (ADR-034), so could-not-tell fails the check here rather than passing
				// it as advisory.
				if config.SharesHostKernel(*t) && githubFailure == nil {
					githubFailure = fmt.Errorf("tier %q runs untrusted work in a container, and GitHub "+
						"could not be asked whether its pool keeps public repositories out: %w", t.Label, err)
				}
			case err != nil:
				report.github = githubFailed
				fmt.Fprintf(env.Stdout, "           runner group FAILED: %v\n", err)

				if githubFailure == nil {
					githubFailure = err
				}
			case skipped:
				// SAID, NOT SILENT. A repository has no runner groups, so there
				// is nothing to probe; an operator reading the tier lines must
				// see that the probe was not run rather than infer it passed.
				fmt.Fprintf(env.Stdout, "           runner group not probed: a repository target has no runner "+
					"groups, so the tier is untrusted and lands in the repository's own pool\n")
			default:
				group := fmt.Sprintf("runner group %q", t.RunnerGroup)
				private := ", and GitHub keeps public repositories out of it"

				switch {
				case targetIsRepository(cfg, t):
					group, private = "repository", ", and GitHub says it is private"
				case t.RunnerGroup == "":
					group = "default runner group"
				}

				if !config.SharesHostKernel(*t) {
					private = ""
				}

				fmt.Fprintf(env.Stdout, "           %s verified%s\n", group, private)
			}
		} else if groupsUndecided {
			fmt.Fprintf(env.Stdout, "           runner group not probed: GitHub could not answer an earlier "+
				"lookup, so nothing was asked about this tier's group\n")
		}
	}

	// A TIER THIS NODE REFUSES EVERY JOB OF, which loads and then queues forever.
	dockerFailure := errors.Join(cfg.DockerUntrustedErrors()...)
	if dockerFailure != nil {
		fmt.Fprintf(env.Stdout, "docker   REFUSED: %v\n", dockerFailure)
	} else if cfg.Node != nil && cfg.Node.Docker.AcceptsUntrusted() {
		fmt.Fprintf(env.Stdout, "docker   untrusted work accepted on a shared kernel, for repositories "+
			"GitHub proves private (node.docker.untrusted_isolation)\n")
	}

	printFinding(env, "npm", judgeNpmCache(cfg))

	// HOW MUCH OF THE MACHINE IS SPOKEN FOR, shown whenever anything is reserved.
	//
	// A reservation is held back for as long as it is UNMET, which for a tier
	// that gets no work is forever — so an operator can quietly make their
	// machine smaller with no error and no log line, because from billet's point
	// of view nothing is wrong. This is the one place they look to confirm what
	// they configured, so the total belongs here rather than in a comment they
	// have already read.
	var (
		reservedVCPU   int
		reservedMemory config.ByteSize
	)

	for i := range cfg.Tiers {
		reservedVCPU += cfg.Tiers[i].ReservedVCPU()
		reservedMemory += cfg.Tiers[i].ReservedMemory()
	}

	if reservedVCPU > 0 && cfg.Server != nil && cfg.Server.MaxVCPU > 0 {
		// FLOAT, and one decimal place. The integer form multiplied before
		// dividing, so it could wrap on a large budget — and more usefully, it
		// printed 1 of 128 vCPU as "0%", which reads as "nothing is reserved"
		// when something is.
		share := float64(reservedVCPU) * 100 / float64(cfg.Server.MaxVCPU)

		fmt.Fprintf(env.Stdout, "reserved %d of %d vCPU (%.1f%%) and %s of %s, held back from other tiers "+
			"whether or not they are used\n",
			reservedVCPU, cfg.Server.MaxVCPU, share, reservedMemory, cfg.Server.MaxMemory)
	}

	// The deferred verdicts: everything local has reported, and a check with a
	// broken App — or with a cache store nothing can reach — is still a failed
	// check. JOINED rather than ordered, because neither of them is the other's
	// consequence and an operator with both has both to fix.
	return report, errors.Join(githubFailure, workspacesFailure, cacheFailure, dockerFailure)
}

// checkTierRunnerGroup reaches the verdict the server reaches at startup for a
// TRUSTED tier, and for every other tier asks the one question that applies to
// it too: can this group be assigned a job at all.
//
// The server validates through the Actions-tenant client it builds anyway; this
// path exists because check builds no such client and should not have to. Both
// end in the same github.ValidateTrustedRunnerGroup, so the policy itself has
// one implementation — only the name-to-id lookup differs, and that difference
// is why this is a function rather than a copy of the server's block.
//
// AN UNTRUSTED TIER WAS ASKED NOTHING, and that is what this adds. It lives in
// the default group, which the trusted rules refuse outright and therefore never
// examine, so a default group with visibility "selected" and no repositories
// left every surface reporting healthy while every job queued forever. The
// acceptance lane's third run found it by waiting out its whole window.
func checkTierRunnerGroup(
	ctx context.Context, cfg *config.Config, t *config.Tier, reach map[string]error,
) (bool, error) {
	target, ok := cfg.TierTarget(t)
	if !ok {
		return false, fmt.Errorf("tier %q names target %q, which the config does not declare",
			t.Label, t.Target)
	}

	// A REPOSITORY HAS NO RUNNER GROUPS. Its runners are its own, GitHub offers
	// no group to restrict a pool with, and config has already refused a trusted
	// tier or a named group under it — so there is nothing to ask, and the
	// caller says so rather than printing "verified" over a probe never run.
	//
	// EXCEPT FOR A CONTAINER'S POOL, which the server refuses before every
	// registration unless the repository is proved private (ADR-034).
	if target.IsRepository() {
		if !config.SharesHostKernel(*t) {
			return true, nil
		}

		policy, err := checkPolicyClient(ctx, cfg, target)
		if err != nil {
			return false, err
		}

		return false, policy.ValidatePrivatePool(ctx, 0)
	}

	policy, err := checkPolicyClient(ctx, cfg, target)
	if err != nil {
		return false, err
	}

	id, isDefault, err := policy.FindRunnerGroupID(ctx, t.RunnerGroup)
	if err != nil {
		return false, err
	}

	// Keyed by target AND group id: two targets each have a group 1, and a
	// verdict about one owner's group says nothing about another's.
	key2 := target.Name + "/" + strconv.Itoa(id)

	if t.Trust == config.WorkloadTrusted {
		// The server refuses this too: the default group cannot back a trusted
		// pool, because it admits every repository in the organization.
		if isDefault {
			return false, fmt.Errorf("runner group %q is the default group, which cannot back a "+
				"trusted pool", t.RunnerGroup)
		}

		// The trusted validation contains the reach rule, so record its verdict
		// under this group rather than asking GitHub the same question again for
		// a later tier that shares it.
		err := policy.ValidateTrustedRunnerGroup(ctx, id, t.Workflows)
		reach[key2] = err

		return false, err
	}

	// ONE ANSWER PER GROUP, not per tier. Every untrusted tier in a deployment
	// shares the default group, and a check that asked GitHub once per tier
	// would spend a request per tier to learn the same fact — and report the
	// same failure several times over.
	err, asked := reach[key2]
	if !asked {
		err = policy.ValidateRunnerGroupReach(ctx, id)
		reach[key2] = err
	}

	if err != nil || !config.SharesHostKernel(*t) {
		return false, err
	}

	// A CONTAINER'S POOL IS PROVED PRIVATE, as the server proves it before every
	// registration (ADR-034), asked per tier because only some tiers sharing a
	// group run in a container.
	return false, policy.ValidatePrivatePool(ctx, id)
}

// targetIsRepository reports whether a tier's target is a repository.
func targetIsRepository(cfg *config.Config, t *config.Tier) bool {
	target, ok := cfg.TierTarget(t)

	return ok && target.IsRepository()
}

// worseGitHubVerdict combines two targets' verdicts into the one the report
// carries: failed over unverifiable over skipped over verified, so a
// deployment reads as verified only when every credential it holds is.
func worseGitHubVerdict(a, b githubVerdict) githubVerdict {
	rank := func(v githubVerdict) int {
		switch v {
		case githubFailed:
			return 3
		case githubUnverifiable:
			return 2
		case githubSkipped:
			return 1
		case githubVerified:
			return 0
		default:
			return -1
		}
	}

	if rank(b) > rank(a) {
		return b
	}

	return a
}

// reportGuestImageFreshness names the newest generation of each image this
// host's microVM tiers boot, how old it is, and whether the packaged refresh
// timer is what will replace it.
func reportGuestImageFreshness(ctx context.Context, env cli.Env, cfg *config.Config) {
	if cfg.Node == nil || cfg.Node.Ceph == nil {
		return
	}

	images, err := opsimages.FirecrackerTierImages(cfg)
	if err != nil || len(images) == 0 {
		return
	}

	store, err := opsimages.OpenGenerationDater(cfg)
	if err != nil {
		fmt.Fprintf(env.Stdout, "images   could not read the cluster's generations: %v\n", err)

		return
	}

	for _, image := range images {
		name, _, _ := strings.Cut(image, "@")

		_, why, err := opsimages.GenerationDue(ctx, store, name, imagesRefreshAge)
		if err != nil {
			fmt.Fprintf(env.Stdout, "images   %s: could not tell: %v\n", name, err)

			continue
		}

		fmt.Fprintf(env.Stdout, "images   %s: %s\n", name, why)
	}

	reportTimer(ctx, env, "refresh", deploy.ImagesRefreshTimerName,
		"nothing will replace an image that ages out of GitHub's runner window")
}

// reportTimer says whether a packaged timer is enabled, or that it could not ask.
func reportTimer(ctx context.Context, env cli.Env, label, timer, consequence string) {
	switch enabled, err := timerEnabled(ctx, timer); {
	case err != nil:
		fmt.Fprintf(env.Stdout, "%-8s could not tell whether %s is enabled: %v\n", label, timer, err)
	case enabled:
		fmt.Fprintf(env.Stdout, "%-8s %s is enabled\n", label, timer)
	default:
		fmt.Fprintf(env.Stdout, "%-8s %s is NOT enabled; %s (billet local up enables it, or: "+
			"systemctl enable --now %s)\n", label, timer, consequence, timer)
	}
}

// reportSealingKeys says whether this host holds every sealing key its
// ledger names (#1024): a promoted standby or a restore without its keys runs on,
// and opens no value sealed under a key it lacks. ADVISORY, as the backups are: a
// control plane runs without its keys, and only the values wait for them.
//
// skipProbes is a check run where nothing may be asked of a network (a host upgrade's
// maintenance probe): a key in KMS is then said not to have been asked.
func reportSealingKeys(ctx context.Context, env cli.Env, cfg *config.Config, a *alloc.Allocator,
	skipProbes bool,
) {
	keys, dangling, err := a.SealingKeysInUse(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "secrets  could not read the sealing keys from the ledger: %v\n", err)

		return
	}

	// SAID BEFORE ANYTHING ELSE, an empty registry included: a data key under a key
	// the ledger does not register opens nowhere.
	if len(dangling) > 0 {
		fmt.Fprintf(env.Stdout, "secrets  WARN the ledger wraps data keys under %d keys it does not register (%s): "+
			"nothing sealed under them opens anywhere\n", len(dangling), strings.Join(dangling, ", "))
	}

	if len(keys) == 0 {
		return
	}

	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil || !found {
		fmt.Fprintf(env.Stdout, "secrets  the ledger names %d sealing keys, and this host's identity "+
			"could not be read to open them (%v)\n", len(keys), err)

		return
	}

	// EACH KEY'S FINDING IS SAID EVEN WHEN THE KEY DIRECTORY COULD NOT BE LISTED: the
	// listing only finds files the ledger does not name.
	// A KEY HELD IN KMS IS ASKED, never looked for as a file; under the store identity
	// backend every key file is reported refused without being read, and a key in KMS is
	// still asked.
	report, err := app.CompareSealingKeys(keys, cfg.Server.IdentityDir, deployment, app.SealingKeysHere(cfg))
	if err != nil {
		fmt.Fprintf(env.Stdout, "secrets  could not list this host's key files beside the ledger's: %v\n", err)
	}

	// WHAT THE SUMMARY SPEAKS FOR is the keys values wait on (app.WaitedOn): a key retired
	// that wraps nothing is reported, and never keeps the summary from being said.
	unasked, waited := 0, 0

	for i := range report.Keys {
		if app.WaitedOn(report.Keys[i].Key) {
			waited++
		}
	}

	if skipProbes {
		for i := range report.Keys {
			if k := &report.Keys[i]; k.Remote {
				if !app.WaitedOn(k.Key) {
					fmt.Fprintf(env.Stdout, "secrets  key %s (%s), held in AWS KMS as %s, wraps nothing and is not "+
						"asked: no value waits on it\n", k.Key.ID, k.Key.State, k.Key.Ref)

					continue
				}

				unasked++

				fmt.Fprintf(env.Stdout, "secrets  key %s (%s), held in AWS KMS as %s, not asked: network probes are "+
					"skipped\n", k.Key.ID, k.Key.State, k.Key.Ref)
			}
		}
	} else {
		app.ProbeRemoteSealingKeys(ctx, deployment, &report)

		// EACH KEY IN KMS IS SAID: one that answered, by its answer, and one retired that wraps
		// nothing as not asked, since no value waits on it and its retirement told you it may
		// be destroyed. One refused or unasked is said with the keys missing, below.
		for i := range report.Keys {
			switch k := &report.Keys[i]; {
			case k.Remote && k.Probed && k.Held == nil:
				fmt.Fprintf(env.Stdout, "secrets  key %s (%s), held in AWS KMS as %s, answers from this host\n",
					k.Key.ID, k.Key.State, k.Key.Ref)
			case k.Remote && !k.Probed && !app.WaitedOn(k.Key):
				fmt.Fprintf(env.Stdout, "secrets  key %s (%s), held in AWS KMS as %s, wraps nothing and is not asked: "+
					"no value waits on it\n", k.Key.ID, k.Key.State, k.Key.Ref)
			}
		}
	}

	missing := report.Missing()
	foreign := app.ForeignOwnedKeys(cfg.Server.IdentityDir, report.Keys)

	blocking, foreignWaited := 0, 0

	for i := range missing {
		if app.WaitedOn(missing[i].Key) {
			blocking++
		}
	}

	for i := range report.Keys {
		if k := &report.Keys[i]; slices.Contains(foreign, k.Key.ID) && app.WaitedOn(k.Key) {
			foreignWaited++
		}
	}

	// EVERY ONE, never counting a key that was not asked, nor while a data key names a key the
	// ledger does not register.
	switch {
	case blocking != 0 || foreignWaited != 0 || unasked != 0 || len(dangling) != 0:
	case waited == len(report.Keys):
		fmt.Fprintf(env.Stdout, "secrets  this host holds every one of the ledger's %d sealing keys\n",
			len(report.Keys))
	case waited == 0:
		fmt.Fprintf(env.Stdout, "secrets  no value waits on any of the ledger's %d sealing keys\n", len(report.Keys))
	default:
		fmt.Fprintf(env.Stdout, "secrets  this host holds every one of the %d sealing keys values wait on, of the "+
			"ledger's %d\n", waited, len(report.Keys))
	}

	// EACH KEY FILE THIS HOST HOLDS, BY ITS FINGERPRINT (never the key), and whether values
	// wait on it: what an operator compares between two controllers before retiring one,
	// since a retirement does not yet check that the survivor holds them (#1531). A file is
	// listed only once it was read and proved the key the ledger fingerprinted, and one owned
	// by another account says the control plane may not read it.
	for i := range report.Keys {
		if k := &report.Keys[i]; !k.Remote && k.Held == nil {
			use := "values wait on it"

			switch {
			case !app.WaitedOn(k.Key):
				use = "it wraps nothing"
			case k.Key.State == alloc.SealingKeyPrevious && k.Key.UseKnown && k.Key.Wraps == 0:
				use = "it wraps nothing now, and a ledger restored from before its rotation needs it"
			}

			if slices.Contains(foreign, k.Key.ID) {
				use += "; owned by another account, so the control plane may not read it"
			}

			fmt.Fprintf(env.Stdout, "secrets  holds key %s (%s), fingerprint %s; %s\n", k.Key.ID, k.Key.State,
				k.Key.Fingerprint, use)
		}
	}

	for _, id := range foreign {
		fmt.Fprintf(env.Stdout, "secrets  WARN key %s's file is owned by another account than its directory, so the "+
			"control plane may not read it: give it to the directory's owner\n", id)
	}

	for i := range missing {
		k := &missing[i]

		switch {
		case k.Remote && (errors.Is(k.Held, sealing.ErrKeyUnusable) || errors.Is(k.Held, sealing.ErrWrongKey)):
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s (%s), held in AWS KMS as %s, is refused by KMS, so nothing "+
				"sealed under it opens here: %v\n", k.Key.ID, k.Key.State, k.Key.Ref, k.Held)

			continue
		case k.Remote:
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s (%s), held in AWS KMS as %s, could not be asked from this "+
				"host, so whether what is sealed under it opens here is not known: %v\n", k.Key.ID, k.Key.State,
				k.Key.Ref, k.Held)

			continue
		case errors.Is(k.Held, app.ErrSealingKeysNotHere):
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s (%s) is a key file, which the store identity backend "+
				"refuses: nothing sealed under it opens here\n", k.Key.ID, k.Key.State)

			continue
		}

		// A FILE THAT COULD NOT BE READ PROVES NOTHING of the key, and an import does
		// not mend a read; a retired key nothing is wrapped under is said as one, below.
		if !app.ProvedUnusable(k.Held) && app.WaitedOn(k.Key) {
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s (%s) could not be read here, so whether what is sealed "+
				"under it opens is not known: %v\n", k.Key.ID, k.Key.State, k.Held)

			continue
		}

		why := "unreadable: " + k.Held.Error()

		// THE WAY BACK IS NAMED BY WHAT WAS FOUND: an import puts an absent file back, never
		// replaces one, so a file holding another key is moved aside first; a provider this
		// billet does not know is no file at all.
		remedy := "`billet sealing key import --from <archive>` puts it back"

		switch {
		case errors.Is(k.Held, sealing.ErrKeyAbsent):
			why = "absent"
		case errors.Is(k.Held, sealing.ErrKeyMismatch), errors.Is(k.Held, sealing.ErrNotThisDeployment):
			why = "not the key the ledger recorded (its file holds another)"
			if errors.Is(k.Held, sealing.ErrNotThisDeployment) {
				why = "another deployment's (its file holds another's key)"
			}

			remedy = fmt.Sprintf("move %s aside, since an import never replaces a file, and then "+
				"`billet sealing key import --from <archive>` puts it back",
				strings.Join(keyFilesOf(cfg.Server.IdentityDir, k.Key.ID), " and "))
		case errors.Is(k.Held, app.ErrUnknownProvider):
			why = "held by a provider this billet does not know"
			remedy = "a billet that knows its provider opens it, and no import does"
		}

		if !app.WaitedOn(k.Key) {
			fmt.Fprintf(env.Stdout, "secrets  retired key %s is %s here; it wraps nothing, so nothing waits on it\n",
				k.Key.ID, why)

			continue
		}

		// A KEY ROTATED AWAY FROM THAT WRAPS NOTHING NOW opens nothing this ledger holds, and is
		// still a key a ledger restored from before its rotation needs.
		if k.Key.State == alloc.SealingKeyPrevious && k.Key.UseKnown && k.Key.Wraps == 0 {
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s (previous) is %s here: it wraps nothing now, and a ledger "+
				"restored from before its rotation needs it until it is retired; %s\n", k.Key.ID, why, remedy)

			continue
		}

		fmt.Fprintf(env.Stdout, "secrets  WARN key %s (%s) is %s here: no value sealed under it opens on this "+
			"host; %s\n", k.Key.ID, k.Key.State, why, remedy)
	}
}

// keyFilesOf is where key id's file is, of the two places a key file is read from (beside
// the others, and among the retired): each that holds something or could not be told not
// to, or the first when both are proved empty.
func keyFilesOf(identityDir, id string) []string {
	places := []string{
		filepath.Join(sealing.Dir(identityDir), sealing.FileName(id)),
		filepath.Join(sealing.Dir(identityDir), sealing.RetiredName, sealing.FileName(id)),
	}

	var there []string

	for _, p := range places {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			there = append(there, p)
		}
	}

	if len(there) == 0 {
		return places[:1]
	}

	return there
}

// localBackupDir is where the packaged backup unit writes, one directory per
// run; the unit's ExecStart is the one spelling of it. A variable so a test can
// stand a directory in for it.
var localBackupDir = app.PackagedBackupDir

// localSealingKeyBackupDir is where the packaged backup unit writes the archive of
// sealing keys (#1024): beside the ledger's archives and never among them,
// so no copy of that directory carries a ledger and its keys together.
var localSealingKeyBackupDir = app.PackagedSealingKeyBackupDir

// localBackupStale is two missed daily runs.
const localBackupStale = 48 * time.Hour

// reportLocalBackupAge names the newest local archive and how old it is, and
// whether the timer that writes them is enabled. A timer that stopped firing
// looks exactly like one that is working, and the day an operator finds out is
// the day the archive was needed. ADVISORY: reports, decides nothing.
func reportLocalBackupAge(ctx context.Context, env cli.Env) {
	entries, err := os.ReadDir(localBackupDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(env.Stdout, "backup   no local archive yet under %s\n", localBackupDir)
	case err != nil:
		fmt.Fprintf(env.Stdout, "backup   UNCHECKED: %s: %v\n", localBackupDir, err)
	default:
		var newest string
		var newestAt time.Time
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if newest == "" || info.ModTime().After(newestAt) {
				newest, newestAt = e.Name(), info.ModTime()
			}
		}
		switch {
		case newest == "":
			fmt.Fprintf(env.Stdout, "backup   no local archive yet under %s\n", localBackupDir)
		case time.Since(newestAt) > localBackupStale:
			fmt.Fprintf(env.Stdout, "backup   newest local archive %s is %s old, past two daily runs; the timer "+
				"may have stopped firing\n", newest, time.Since(newestAt).Round(time.Hour))
		default:
			fmt.Fprintf(env.Stdout, "backup   newest local archive %s, %s old\n", newest,
				time.Since(newestAt).Round(time.Minute))
		}
	}

	reportTimer(ctx, env, "backup", deploy.BackupTimerName,
		"nothing writes an archive of this deployment")
}

// imagesRefreshAge is the age past which `billet check` calls an image stale,
// the same as `images refresh`'s default: the weekly build plus a day of slack.
const imagesRefreshAge = 6 * 24 * time.Hour

// timerEnabled asks systemd whether a packaged timer is enabled. Off Linux, or
// where systemctl is absent, the answer is an error rather than false, because
// "not enabled" is a verdict and "could not ask" is not.
var timerEnabled = func(ctx context.Context, timer string) (bool, error) {
	if runtime.GOOS != "linux" {
		return false, errors.New("no systemd on " + runtime.GOOS)
	}

	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return false, err
	}

	out, err := exec.CommandContext(ctx, systemctl, "is-enabled", timer).Output()
	state := strings.TrimSpace(string(out))

	switch {
	case state == "enabled" || state == "enabled-runtime" || state == "static":
		return true, nil
	case state != "":
		// `is-enabled` exits non-zero for disabled and not-found alike, and the
		// word on stdout is the verdict.
		return false, nil
	default:
		return false, err
	}
}

// printNodeMemory says what a node whose guests run on it offers them, and from
// what: the machine, or node.max_memory, less node.reserve_memory.
func printNodeMemory(env cli.Env, cfg *config.Config, c config.Contribution) {
	declared := "unset"
	if cfg.Node.MaxMemory > 0 {
		declared = cfg.Node.MaxMemory.String()
	}

	reserved := "nothing reserved"
	if c.Reserved > 0 {
		reserved = c.Reserved.String() + " reserved for the host"
	}
	if c.HostMemory > 0 {
		reserved += ", " + c.HostMemory.String() + " held back for this " + c.HostType
	}

	fmt.Fprintf(env.Stdout, "memory   offers %s to guests: %s detected, node.max_memory %s, %s\n",
		c.Memory.Approx(), c.DetectedMemory.Approx(), declared, reserved)

	for _, w := range c.Warnings {
		fmt.Fprintf(env.Stdout, "         warning: %s\n", w)
	}
}
