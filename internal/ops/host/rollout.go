package host

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/ops/fleetops"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/releasesource"
	"github.com/junioryono/billet/internal/rollout"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/upgradeclaim"
	"github.com/junioryono/billet/internal/version"
)

// cmdRollout is the operator's view of, and control over, one durable fleet
// decision.
//
// ONE DECISION, NOT A COMMAND PER HOST. Updating billet is meant to be a thing
// somebody does once: a channel is resolved to one immutable target, that target
// is recorded, and every controller and node converges on it without another
// version edit. Everything under this command either creates that decision,
// reports where it has got to, or records an operator's judgement about a
// component the rollout cannot resolve by itself.
func Rollout(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || args[0] == "status" {
		rest := args
		if len(args) > 0 {
			rest = args[1:]
		}

		return cmdRolloutStatus(ctx, env, rest)
	}

	switch args[0] {
	case "start":
		return cmdRolloutStart(ctx, env, args[1:])
	case "abort":
		return cmdRolloutAbort(ctx, env, args[1:])
	case "retry":
		return cmdRolloutNodePhase(ctx, env, args[1:], rollout.PhasePending, "retry")
	case "exempt":
		return cmdRolloutNodePhase(ctx, env, args[1:], rollout.PhaseExempt, "exempt")
	case "decommission":
		return cmdRolloutNodePhase(ctx, env, args[1:], rollout.PhaseDecommissioned, "decommission")
	case "registration":
		return cmdRolloutRegistration(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown rollout command %q; try status, start, abort, retry, exempt, "+
		"decommission or registration", args[0])
}

// rolloutStore opens the ledger the way every operator command does, through
// OpenAdmin, so this works WHILE a control plane is running.
func rolloutStore(ctx context.Context, cfgPath string,
) (*rollout.Store, *alloc.Allocator, func(), error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, nil, err
	}

	if cfg.Server == nil {
		return nil, nil, nil, errors.New("a rollout is a property of the control plane, " +
			"and this config has no server section")
	}

	db, err := openStateAdmin(ctx, cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("server state: %w", err)
	}

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		_ = db.Close()

		return nil, nil, nil, fmt.Errorf("capacity allocator: %w", err)
	}

	return rollout.New(db), a, func() { _ = db.Close() }, nil
}

// cmdRolloutStart resolves a target and records the decision.
//
// THE CHANNEL IS RESOLVED ONCE, HERE, AND THE DIGEST IS WHAT IS PERSISTED. A
// channel that advances later must not retarget a rollout already underway —
// which is why nothing downstream ever consults the channel again, and why the
// record carries the manifest's digest rather than only its tag.
func cmdRolloutStart(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet rollout start", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	channel := fs.String("channel", releasesource.ChannelStable,
		"the signed channel to resolve, e.g. stable or candidate")
	pin := fs.String("version", "",
		"an exact release to install instead of following a channel; it never moves")
	cohort := fs.Int("cohort", 0, "how many hosts may be past pending at once (default 1)")
	failureBudget := fs.Int("failure-budget", 1,
		"how many hosts may end blocked or rolled back before this stops starting new ones")
	skipVerify := fs.Bool("skip-signature-verification", false,
		"trust this source by other means; only for an air-gapped mirror")
	allowDowngrade := fs.Bool("allow-downgrade", false,
		"move the fleet to a release OLDER than the one this control plane is running; "+
			"the ledger's release watermark is lowered to admit it")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	store, a, closeDB, err := rolloutStore(ctx, *cfgPath)
	if err != nil {
		return err
	}

	defer closeDB()

	// ALREADY RUNNING IS REPORTED, and the store decides that rather than this
	// command: between a read here and the write below another process can start
	// one, and reporting from the snapshot would tell an operator nothing is
	// running while a rollout is midway through draining a host.
	client := &releasesource.Client{}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	policy, err := app.ReleasePolicyFor(cfg, *skipVerify)
	if err != nil {
		return err
	}

	target, digest, err := app.ResolveTarget(ctx, client, policy, *channel, *pin)
	if err != nil {
		return err
	}

	// A DOWNGRADE IS A DECISION SOMEBODY MAKES BY NAME. Every host's updater
	// would otherwise be refused by the ledger's release watermark at the probe
	// and roll back, one drain at a time, for a target nobody meant.
	if err := checkDowngrade(target.Version, version.Version(), *allowDowngrade); err != nil {
		return err
	}

	if *allowDowngrade {
		if err := checkConvergibleDowngrade(target.Version); err != nil {
			return err
		}
	}

	current := releasesource.Host(version.Version(),
		releasesource.Range{Min: nodeapi.MinVersion, Max: nodeapi.Version},
		state.LatestSchemaVersion(), firecracker.GuestContract)

	// THE PREFLIGHT RUNS BEFORE THE DECISION IS RECORDED, not before each step of
	// it. A rollout that persisted an incompatible target would have every
	// component fail the same way in turn, and the operator would read a fleet
	// problem rather than the one refusal that explains all of it.
	warnings, err := releasesource.Compatibility(target, current)
	for _, w := range warnings {
		fmt.Fprintf(env.Stdout, "NOTE: %v\n\n", w)
	}

	// A REFUSAL IS A REFUSAL WHATEVER ELSE CAME BACK. See the comment in
	// hostupgrade.go: picking a warning out of a joined error and carrying on is
	// how a candidate that shares no wire version gets installed.
	if err != nil {
		return err
	}

	nodes, err := a.RegisteredNodes(ctx)
	if err != nil {
		return err
	}

	names := make([]string, 0, len(nodes))
	for i := range nodes {
		names = append(names, nodes[i].Name)
	}

	recorded, err := store.Start(ctx, rollout.StartRequest{
		Channel:       channelOrPin(*channel, *pin),
		TargetVersion: target.Version,
		TargetDigest:  digest,
		PriorVersion:  version.Version(),
		Policy: rollout.Policy{
			Cohort:         *cohort,
			FailureBudget:  *failureBudget,
			AllowDowngrade: *allowDowngrade,
		},
		CreatedBy: fleetops.Actor(env),
		Nodes:     names,
	})
	if err != nil {
		if errors.Is(err, rollout.ErrOpen) {
			return fmt.Errorf("%w. `billet rollout status` says where it has got to", err)
		}

		return err
	}

	fmt.Fprintf(env.Stdout, "Rollout %s: %s -> %s\n", recorded.ID, recorded.PriorVersion,
		recorded.TargetVersion)
	fmt.Fprintf(env.Stdout, "  manifest %s\n", recorded.TargetDigest)
	fmt.Fprintf(env.Stdout, "  %d host(s), %d at a time\n", len(names), recorded.Policy.Cohort)
	fmt.Fprintf(env.Stdout, "\nThe control plane picks this up and converges the fleet. Nothing here\n")
	fmt.Fprintf(env.Stdout, "drains or installs: a rollout waits for the work already running on a host\n")
	fmt.Fprintf(env.Stdout, "for as long as it takes, and no elapsed time ever ends a job.\n")
	fmt.Fprintf(env.Stdout, "\nWatch it with `billet rollout status`.\n")

	return nil
}

// ErrDowngrade means a target older than the running release was asked for
// without saying so.
var ErrDowngrade = errors.New("this target is older than the release running here")

// checkDowngrade refuses a proved downgrade nobody asked for by name.
//
// PROVED, NOT SUSPECTED. A development build cannot be ordered against a release
// and is neither refused nor waved through on that basis: the ledger's own
// watermark is the backstop for whatever this could not tell. What this adds is
// an answer BEFORE anything is recorded or drained, in the one sentence that
// names the flag.
func checkDowngrade(target, running string, allowed bool) error {
	if allowed {
		return nil
	}

	order, ok := version.Compare(target, running)
	if !ok || order >= 0 {
		return nil
	}

	return fmt.Errorf("%w: %s is older than %s. A downgrade is refused unless asked for by "+
		"name with --allow-downgrade, because the ledger has been served by the newer release "+
		"and an older binary would otherwise be refused by its release watermark, one drain "+
		"at a time", ErrDowngrade, target, running)
}

// firstSelfNamingRelease is the first release that names itself by its tag. A
// release before it reports the bare "0.9.1" and compares it with the rollout's
// "v0.9.1" as unequal, so a control plane downgraded to one never sees itself on
// the target and dispatches no node.
const firstSelfNamingRelease = "v0.9.2"

// checkConvergibleDowngrade refuses a downgrade rollout to a release that could
// not converge it, and names the way to do it one host at a time.
//
// THE DOWNGRADED CONTROL PLANE RUNS THE COORDINATOR. A rollout to a release before
// firstSelfNamingRelease installs a binary that compares its own bare version to
// the tag the ledger recorded and never finds itself there, so the rollout waits
// forever for a controller that is already on the target, and no node is ever
// told to move. This binary cannot fix that binary; what it can do is refuse to
// record a decision nothing will finish.
func checkConvergibleDowngrade(target string) error {
	order, ok := version.Compare(target, firstSelfNamingRelease)
	if !ok || order >= 0 {
		return nil
	}

	return fmt.Errorf("%w: a rollout to %s cannot converge: releases before %s name themselves "+
		"without the tag's v and never see themselves on a rollout's target, so the downgraded "+
		"control plane would dispatch no node. Move hosts one at a time with "+
		"`billet host-upgrade --version %s --allow-downgrade`", ErrDowngrade, target,
		firstSelfNamingRelease, target)
}

func channelOrPin(channel, pin string) string {
	if pin != "" {
		return ""
	}

	return channel
}

// cmdRolloutStatus reports where one fleet decision has got to.
//
// THROUGH THE INSPECTION OPEN, NEVER THE OPERATOR ONE, and as the ledger's
// owner when run as root: a status read is what a converge's check job runs
// on every controller, and one that migrated, locked, minted or left a
// root-owned file behind would hand the converge a host the check changed.
func cmdRolloutStatus(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet rollout status", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the report as JSON: the rollout, its hosts with the "+
		"reason their last dispatch was refused, every host's current registration, and the "+
		"ledger's deployment binding")
	environmentFile := fs.String("environment-file", "", "read the PostgreSQL connection string "+
		"from this systemd environment file, the one the unit names, instead of the process "+
		"environment")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Server == nil {
		return errors.New("a rollout is a property of the control plane, " +
			"and this config has no server section")
	}

	// A REFUSAL TO DECIDE IS A REFUSAL: an owner that could not be read is not
	// "run in place", or root would run the report over a directory it could
	// not judge and leave its sidecars there.
	done, err := runAsLedgerOwner(ctx, env, cfg, append([]string{"rollout", "status"}, args...))
	if err != nil || done {
		return err
	}

	dsn, err := ledgerDSNFrom(cfg, *environmentFile)
	if err != nil {
		return err
	}

	db, err := openStateInspect(ctx, cfg, dsn)
	if err != nil {
		return fmt.Errorf("server state: %w", err)
	}

	defer func() { _ = db.Close() }()

	if statusAfterOpen != nil {
		statusAfterOpen(db)
	}

	store := rollout.New(db)

	if *asJSON {
		// PEEKED, NEVER MINTED: an absent identity file is an empty identity, and
		// the report then carries the ledger's binding alone.
		identity, _, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
		if err != nil {
			return err
		}

		report, err := buildRolloutStatusReport(ctx, store, identity)
		if err != nil {
			return err
		}

		return printRolloutStatusJSON(env, report)
	}

	if err := printRetirementRow(ctx, env, db); err != nil {
		return err
	}

	current, err := store.Open(ctx)
	if err != nil {
		if !errors.Is(err, rollout.ErrNoRollout) {
			return err
		}

		if err := reportLastRollout(ctx, env, store); err != nil {
			return err
		}

		return printKeptClaims(ctx, env, store, nil)
	}

	fmt.Fprintf(env.Stdout, "rollout   %s  %s -> %s\n", current.ID, current.PriorVersion,
		current.TargetVersion)

	if current.Channel != "" {
		fmt.Fprintf(env.Stdout, "          following the %s channel; the target is pinned to the manifest "+
			"below and does not move if the channel does\n", current.Channel)
	} else {
		fmt.Fprintf(env.Stdout, "          started from an exact version pin\n")
	}

	fmt.Fprintf(env.Stdout, "          manifest %s\n", current.TargetDigest)
	fmt.Fprintf(env.Stdout, "          started by %s at %s\n", current.CreatedBy, current.CreatedAt)
	fmt.Fprintf(env.Stdout, "controller %s\n", current.ControllerPhase)

	nodes, err := store.Nodes(ctx, current.ID)
	if err != nil {
		return err
	}

	printRolloutNodes(env, nodes)

	return printKeptClaims(ctx, env, store, movingHosts(nodes))
}

// movingHosts are the hosts a rollout has told to move and not yet seen settle:
// each holds its own transaction's claim while it runs, a rollback included.
func movingHosts(nodes []rollout.Node) map[string]bool {
	moving := map[string]bool{}

	for i := range nodes {
		switch nodes[i].Phase {
		case rollout.PhaseDraining, rollout.PhaseReadyToInstall, rollout.PhaseInstalling, rollout.PhaseVerifying,
			rollout.PhaseRollingBack:
			moving[nodes[i].Node] = true
		}
	}

	return moving
}

// printKeptClaims names every host whose node reports a claim on its upgrade
// root that refuses every upgrade until somebody acts (#1256), with what holds
// it and the commands that clear it; `billet rollout retry` is refused for such
// a host here. A host the open rollout is moving holds its own transaction's
// claim while that runs, so it is marked so and its remedy is for an updater
// that stopped: one that died mid-drain leaves the host and the rollout where
// nothing else names them. A read that fails is the command's error.
func printKeptClaims(ctx context.Context, env cli.Env, store *rollout.Store, moving map[string]bool) error {
	registrations, err := store.Registrations(ctx)
	if err != nil {
		return err
	}

	said := false

	for i := range registrations {
		r := &registrations[i]
		if !r.UpgradeClaim.Refuses() {
			continue
		}

		if !said {
			fmt.Fprintf(env.Stdout, "\nupgrade claims held (a host refuses every upgrade while one is held):\n")

			said = true
		}

		// A NODE'S REPORT IS A FOREIGN PROCESS'S TEXT and each is one line.
		if moving[r.Name] {
			fmt.Fprintf(env.Stdout, "  %s (this rollout is moving it)  %s\n    if its updater stopped: %s, and "+
				"read this status again\n", r.Name, escapeControl(r.UpgradeClaim.Describe()),
				escapeControl(r.UpgradeClaim.HostRemedy(r.Name)))

			continue
		}

		fmt.Fprintf(env.Stdout, "  %s  %s\n    to clear it: %s\n", r.Name, escapeControl(r.UpgradeClaim.Describe()),
			escapeControl(r.UpgradeClaim.Remedy(r.Name)))
	}

	return nil
}

// forgetHost removes a host from the fleet, and tolerates one that is already
// gone.
//
// A ROLLOUT NAMES HOSTS FROM A SNAPSHOT TAKEN WHEN IT STARTED, so a name in the
// rollout with no fleet row is a machine something already removed — and that is
// exactly when an operator needs to record the decision, because that host is
// otherwise holding the rollout open with nothing able to resolve it. Passing the
// refusal through would leave a rollout that can never complete.
//
// THE MEMBERSHIP READ HAPPENS ONLY ON THE FAILURE PATH, AND ONLY WIDENS ONE
// ANSWER. `alloc.Decommission` deliberately establishes its own proof inside its
// own transaction rather than trusting a clearance read beforehand, and nothing
// here weakens that: the refusals about outstanding leases and a host that is
// still talking all concern a host that HAS a row, so this read cannot turn any
// of them into a success. What it can do is tell "never registered" apart from
// them, which the error alone does not.
//
// WHAT IT DOES NOT PROVE is that the host is still absent a moment later. A
// machine can register between this read and the record — but the phase being
// written is a decision an operator made to stop expecting that host, not a claim
// that billet proved anything, and `store.Advance` still refuses a name that is
// not part of this rollout.
func forgetHost(ctx context.Context, env cli.Env, a *alloc.Allocator, node string, force bool) error {
	proven, err := a.Decommission(ctx, alloc.DecommissionRequest{
		Node: node, Actor: fleetops.Actor(env), Force: force,
	})

	switch {
	case err == nil:
		if !proven {
			fmt.Fprintf(env.Stdout, "Nothing proved %s is running no compute, so the exclusion is "+
				"recorded as UNPROVEN\nand every later drain will say so.\n\n", node)
		}

		return nil

	case errors.Is(err, alloc.ErrNotDecommissionable):
		known, checkErr := hostIsRegistered(ctx, a, node)
		if checkErr != nil {
			return errors.Join(err, checkErr)
		}

		if known {
			return err
		}

		fmt.Fprintf(env.Stdout, "This deployment already has no row for %q; recording the decision so "+
			"the rollout can complete.\n\n", node)

		return nil

	default:
		return err
	}
}

// hostIsRegistered reports whether the fleet still has a row for a name.
func hostIsRegistered(ctx context.Context, a *alloc.Allocator, node string) (bool, error) {
	nodes, err := a.RegisteredNodes(ctx)
	if err != nil {
		return false, err
	}

	for i := range nodes {
		if nodes[i].Name == node {
			return true, nil
		}
	}

	return false, nil
}

// printRetirementRow says which controller of this deployment is retiring or
// has retired, from the ledger's row, before the rollout is described: a
// deployment with a `done` row has no survivor for a second retirement, and an
// operator reading the rollout should see that first. Nothing is printed when
// the ledger is unbound or holds no row; a read that fails is the command's
// error, never a silent omission.
func printRetirementRow(ctx context.Context, env cli.Env, db *state.DB) error {
	binding, err := db.DeploymentBinding(ctx)
	if err != nil || binding == "" {
		return err
	}

	row, present, err := db.ReadRetirement(ctx, binding)
	if err != nil || !present {
		return err
	}

	fmt.Fprintf(env.Stdout, "retirement %s -> %s is %s (transition %s, reserved %s by run %s)\n",
		row.Retiring, row.Survivor, row.State, row.TransitionID, row.ReservedAt, row.Run)

	if row.State == state.RetirementDone {
		fmt.Fprintf(env.Stdout, "           completed by %s at %s; this deployment has no survivor for a second retirement\n",
			row.CompletedBy, row.CompletedAt)
	}

	return nil
}

func printRolloutNodes(env cli.Env, nodes []rollout.Node) {
	if len(nodes) == 0 {
		return
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NODE\tPHASE\tPROVED BY\tATTEMPTS\tNEXT TRY\tDETAIL")

	var converged, decided, unproved int

	for i := range nodes {
		n := &nodes[i]

		// THE REFUSAL IS THE LAST RESORT: a blocker, an exemption and a rollback
		// result each say more about where the host is than why its last
		// dispatch was refused, and a host with any of them is past retrying.
		detail := n.Blocker
		switch {
		case detail == "" && n.ExemptReason != "":
			detail = n.ExemptReason
		case detail == "" && n.RollbackResult != "":
			detail = n.RollbackResult
		case detail == "" && n.LastRefusal != "":
			// A DISPATCH ERROR IS A FOREIGN PROCESS'S TEXT and the row is one line.
			detail = "last dispatch refused: " + escapeControl(n.LastRefusal)
		}

		next := n.NextAttemptAt
		if next == "" {
			next = "-"
		} else if when, err := time.Parse(time.RFC3339Nano, next); err == nil {
			next = when.Format(time.RFC3339)
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
			n.Node, n.Phase, describeProof(n), n.Attempts, next, detail)

		switch {
		case n.Phase.Converged():
			converged++

			if n.ConvergedDigest == "" {
				unproved++
			}
		case n.Phase.Terminal():
			decided++
		}
	}

	_ = w.Flush()

	fmt.Fprintf(env.Stdout, "\n%d of %d host(s) converged", converged, len(nodes))

	if unproved > 0 {
		// SAID SEPARATELY, BECAUSE IT IS A WEAKER CLAIM THAN THE LINE ABOVE. Those
		// hosts reached the target VERSION and could not say which bytes they
		// installed — which is every host in the field until one billet-driven
		// upgrade has run, and is exactly the thing that used to be invisible.
		fmt.Fprintf(env.Stdout, "; %d on their version alone, having named no release manifest", unproved)
	}

	if decided > 0 {
		// SAID SEPARATELY, because it is not the same fact. An exempted or
		// decommissioned host lets the rollout complete and is still running the
		// old release; folding it into "converged" is how a protocol gets retired
		// while a live machine still needs it.
		fmt.Fprintf(env.Stdout, "; %d decided by an operator and still on the old release", decided)
	}

	fmt.Fprintln(env.Stdout)
}

// describeProof says what a rollout accepted as evidence for one host.
//
// READ BESIDE THE PHASE, NEVER INSTEAD OF IT. A committed host with no digest is
// one that reached the target version and could not name the manifest that
// produced it; a host that is not committed has proved nothing yet, and saying
// "version only" about it would read as a weaker success rather than as no
// success at all.
func describeProof(n *rollout.Node) string {
	switch {
	case !n.Phase.Converged():
		return "-"
	case n.ConvergedDigest == "":
		return "version only"
	default:
		return "manifest " + n.ConvergedDigest[:12]
	}
}

func reportLastRollout(ctx context.Context, env cli.Env, store *rollout.Store) error {
	history, err := store.History(ctx, 1)
	if err != nil {
		return err
	}

	if len(history) == 0 {
		fmt.Fprintf(env.Stdout, "No rollout has ever run on this deployment.\n")
		fmt.Fprintf(env.Stdout, "\n`billet rollout start` resolves the stable channel to one immutable\n")
		fmt.Fprintf(env.Stdout, "release and records it as the fleet's target.\n")

		return nil
	}

	last := history[0]
	fmt.Fprintf(env.Stdout, "No rollout is running. The last one was %s: %s -> %s, %s at %s\n",
		last.ID, last.PriorVersion, last.TargetVersion, last.State, last.FinishedAt)

	if last.TerminalReason != "" {
		fmt.Fprintf(env.Stdout, "  %s\n", last.TerminalReason)
	}

	return nil
}

// printRollout reports a rollout in one line, for `billet status`.
//
// A POINTER, NOT THE WHOLE PICTURE. `billet rollout status` is where the per-host
// detail lives; what belongs in the single-glance command is the fact that a
// rollout explains what the operator is looking at — hosts on two versions,
// capacity down by one machine, a node reporting nothing.
//
// IT NEVER FAILS THE COMMAND. `billet status` is what somebody runs when
// something is already wrong, and a ledger read that failed must not take the
// rest of the report with it.
func PrintRollout(ctx context.Context, env cli.Env, db *state.DB) {
	store := rollout.New(db)

	current, err := store.Open(ctx)
	if err != nil {
		if !errors.Is(err, rollout.ErrNoRollout) {
			fmt.Fprintf(env.Stdout, "rollout   unavailable: %v\n", err)
		}

		return
	}

	nodes, err := store.Nodes(ctx, current.ID)
	if err != nil {
		fmt.Fprintf(env.Stdout, "rollout   %s -> %s (could not read its hosts: %v)\n",
			current.PriorVersion, current.TargetVersion, err)

		return
	}

	var converged, decided, blocked int

	for i := range nodes {
		switch {
		case nodes[i].Phase.Converged():
			converged++
		case nodes[i].Phase.Terminal():
			decided++
		case nodes[i].Phase == rollout.PhaseBlocked:
			blocked++
		}
	}

	fmt.Fprintf(env.Stdout, "rollout   %s IN PROGRESS: %s -> %s, %d of %d host(s) converged\n",
		current.ID, current.PriorVersion, current.TargetVersion, converged, len(nodes))

	// THE TWO NUMBERS THAT CHANGE WHAT AN OPERATOR DOES NEXT. A blocked host needs
	// somebody to look at a machine; a decided one is a host that will stay on the
	// old release, which is why the fleet is mixed and why a protocol is still
	// open.
	if blocked > 0 {
		fmt.Fprintf(env.Stdout, "          %d host(s) BLOCKED and advertising nothing; "+
			"`billet rollout status` says why\n", blocked)
	}

	if decided > 0 {
		fmt.Fprintf(env.Stdout, "          %d exempted or decommissioned by an operator and staying on "+
			"the old release\n", decided)
	}

	if current.ControllerPhase != rollout.PhaseCommitted {
		fmt.Fprintf(env.Stdout, "          the control plane itself is %s\n", current.ControllerPhase)
	}
}

// cmdRolloutAbort abandons a rollout.
//
// IT STOPS THE DECISION, NOT THE MACHINES. Components already converged stay
// converged and components midway through an install finish or roll back on their
// own; what ends is billet's intent to move anything else. A command that also
// reverted hosts would be a second, undeclared rollout in the opposite direction.
func cmdRolloutAbort(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet rollout abort", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	reason := fs.String("reason", "", "why this rollout is being abandoned")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *reason == "" {
		return errors.New("--reason is required: an abandoned rollout with nothing recorded " +
			"is one nobody can explain to whoever finds the fleet on two versions")
	}

	store, _, closeDB, err := rolloutStore(ctx, *cfgPath)
	if err != nil {
		return err
	}

	defer closeDB()

	current, err := store.Open(ctx)
	if err != nil {
		return err
	}

	if err := store.Finish(ctx, current.ID, rollout.StateAborted, *reason); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Abandoned rollout %s.\n\n", current.ID)
	fmt.Fprintf(env.Stdout, "Hosts that already converged are on %s and stay there; the rest are on\n",
		current.TargetVersion)
	fmt.Fprintf(env.Stdout, "%s. `billet status` under `protocol` says which is which. Nothing was\n",
		current.PriorVersion)
	fmt.Fprintf(env.Stdout, "reverted: an abort ends the decision, not the machines.\n")

	return nil
}

// cmdRolloutNodePhase records an operator's judgement about one host.
func cmdRolloutNodePhase(ctx context.Context, env cli.Env, args []string, to rollout.Phase, verb string,
) error {
	name := "billet rollout retry"
	switch verb {
	case "exempt":
		name = "billet rollout exempt"
	case "decommission":
		name = "billet rollout decommission"
	}

	fs := cli.NewFlagSet(name, env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	reason := fs.String("reason", "", "the operator's reason, recorded against this host")

	// ONLY MEANINGFUL FOR A DECOMMISSION, and offered on both so the flag set does
	// not change shape between two subcommands that share this function. An
	// exemption asserts nothing about compute, so it ignores this.
	force := fs.Bool("force", false,
		"record the decommission even though nothing has proved the host is running no "+
			"compute; the exclusion is recorded as UNPROVEN and every later drain says so")

	node, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if node == "" {
		return fmt.Errorf("usage: billet rollout %s <node>", verb)
	}

	store, a, closeDB, err := rolloutStore(ctx, *cfgPath)
	if err != nil {
		return err
	}

	defer closeDB()

	current, err := store.Open(ctx)
	if err != nil {
		return err
	}

	// THE NODE IS FORGOTTEN BEFORE THE ROLLOUT RECORDS IT, and the reverse order
	// was a defect a review caught. These are two transactions in two packages and
	// cannot be one, so the question is which failure is survivable: recording the
	// decision first and then failing to delete leaves a rollout that COMPLETES
	// while the node row survives, still holding its protocol window open with
	// nothing saying so. Deleting first and then failing to record leaves a
	// forgotten host and an unrecorded decision, which the same command fixes on
	// its next run — Decommission is idempotent about a host that is already gone.
	//
	// THE PROOF IS THE LEDGER'S, INSIDE ITS OWN TRANSACTION, and this deliberately
	// does not read a clearance first. A preflight here — which this command used
	// to do — is a statement about an incarnation that can be superseded before it
	// is acted on: the host re-registers, and the exclusion is recorded as proved
	// about a machine that has just come back. The compute barrier settled that,
	// and a rollout is not a reason to answer the question differently.
	//
	// UNPROVEN IS RECORDED, NOT REFUSED. A host in a rollout is usually one nothing
	// can reach — that is why an operator is deciding about it at all — so refusing
	// without a current proof would leave the rollout open with no way to resolve
	// it. What `--force` buys is a DURABLE note that nothing proved the machine
	// idle, which every later drain and `billet status` repeat.
	if to == rollout.PhaseDecommissioned {
		if err := forgetHost(ctx, env, a, node, *force); err != nil {
			return err
		}
	}

	// A RETRY A HOST WOULD REFUSE IS REFUSED HERE (#1256): its node reports its
	// upgrade root claimed, read in the advance's own transaction, and the refusal
	// names what clears it.
	if err := store.Advance(ctx, rollout.AdvanceRequest{
		RolloutID:       current.ID,
		Node:            node,
		To:              to,
		ExemptReason:    *reason,
		RefuseKeptClaim: verb == "retry",
	}); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Recorded %s as %s in rollout %s.\n", node, to, current.ID)

	if verb == "retry" {
		noteUnreportedClaim(ctx, env, store, node)
	}

	return nil
}

// noteUnreportedClaim says so when a retried host's node has not reported its
// upgrade claim: the host still refuses an upgrade a kept claim holds, and the
// rollout then records that refusal, but nothing here could check beforehand.
func noteUnreportedClaim(ctx context.Context, env cli.Env, store *rollout.Store, node string) {
	registrations, err := store.Registrations(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "Whether %s keeps an upgrade claim could not be read: %v\n", node, err)

		return
	}

	for i := range registrations {
		if registrations[i].Name != node {
			continue
		}

		switch claim := registrations[i].UpgradeClaim; claim.State {
		case upgradeclaim.StateNone, upgradeclaim.StateHeld:
			return
		case upgradeclaim.StateUnreadable:
			fmt.Fprintf(env.Stdout, "%s's node could not read its upgrade claim (%s); if the host keeps one, "+
				"it refuses the upgrade itself and the rollout records why.\n", node, escapeControl(claim.Reason))

			return
		}
	}

	fmt.Fprintf(env.Stdout, "%s's node has not reported its upgrade claim (a node below wire %d, or one that "+
		"has just registered); if the host keeps one, it refuses the upgrade itself and the rollout records "+
		"why.\n", node, nodeapi.VersionUpgradeClaim)
}
