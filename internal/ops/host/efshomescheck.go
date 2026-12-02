package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
)

// efsHomesAPI is what checkEFSHomes asks EFS: internal/awsefs's Client, or a test's.
type efsHomesAPI interface {
	DescribeFileSystem(ctx context.Context, id string) (awsefs.FileSystem, error)
	FileSystemPolicy(ctx context.Context, id string) (string, error)
	MountTargets(ctx context.Context, fileSystem string) ([]awsefs.MountTarget, error)
	AccessPoints(ctx context.Context, fileSystem string) ([]efshome.AccessPoint, error)
}

// efsAccessPointLimit is how many access points EFS allows on one file system unless an
// increase is asked for (https://docs.aws.amazon.com/efs/latest/APIReference/API_CreateAccessPoint.html,
// read 2026-12-02): one per owner, so the most owners one file system's homes hold.
const efsAccessPointLimit = 10000

// checkProbeAccessPoint names an access point no file system has, which the check's mint
// scopes its session policy to: STS judges a session policy's shape, never whether what
// it names exists, so the mint proves the control plane may assume the role and can
// reach nothing.
const checkProbeAccessPoint = "fsap-00000000000000000"

// checkEFSHomes proves what an EFS home rests on (server.workspaces.homes.efs, #1176)
// and fails the check on anything it could not prove: the file system is there and
// encrypted, its policy holds every denial billet's does and allows nothing, it has a
// mount target a node can be sent to, and the control plane can mint a credential from
// the client role under a session policy.
//
// A FILE SYSTEM WITH NO POLICY FAILS: EFS then admits any client that reaches a mount
// target, anonymous or not. A FAILED READ IS NOT A PASS: each question here is yes, no
// or could not tell, and the last fails the check the way no does.
func checkEFSHomes(ctx context.Context, env cli.Env, cfg *config.Config, uids efsUIDs, skipNetwork bool) error {
	if cfg.HomesBackend() != config.HomesEFS {
		return nil
	}

	e := *cfg.Server.Workspaces.Homes.EFS
	creds := awscreds.Default()

	// THE DEPLOYMENT EVERY MINT JUDGES THE FILE SYSTEM'S ACCESS POINTS BY: this host's own
	// identity. One that cannot be read judges them as one deployment's, whichever.
	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)

	switch {
	case err != nil:
		// UNREADABLE IS NOT ABSENT: judging as one deployment's, whichever, would pass
		// another's file system exactly when this one's identity cannot be told.
		return fmt.Errorf("server.workspaces.homes.efs: could not read this host's deployment identity, which "+
			"the file system's access points are judged by: %w", err)
	case !found:
		deployment = ""
	}

	// THE CHECK ACCESS POINT'S UID AS THE LEDGER RECORDED IT, which every mint holds it to.
	checkUID, _, err := uids.ReadEFSHomeUID(ctx, 0, 0)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.efs: could not read the check access point's uid: %w", err)
	}

	targets, reportErr := reportEFSHomes(ctx, env, e, deployment, checkUID, skipNetwork,
		awsefs.New(e.Region, e.EFSEndpoint, creds, nil), awssts.New(e.Region, e.STSEndpoint, creds, nil))

	// THE NODES' TUNNELS ARE REPORTED, NEVER REFUSED, as a backup's age is: they are the
	// fleet's state, not this control plane's, and only its own running controller asks
	// them again. A check that refused them would refuse the converge that upgrades the
	// plane before its nodes, and the one that starts a controller stopped long enough for
	// every answer to age. Neither of its two answers is ever "reached".
	notReached, unchecked := checkEFSHomeProbes(ctx, env, e.FileSystemID, targets, uids)

	// TWO ANSWERS, NEVER ONE: a target a node did not reach, and a node whose tunnel could
	// not be told (no answer, an old one, an older wire, a row that does not read).
	if notReached != nil {
		fmt.Fprintf(env.Stdout, "         NOT REACHED: %v\n", notReached)
	}

	if unchecked != nil {
		fmt.Fprintf(env.Stdout, "         UNCHECKED: %v\n", unchecked)
	}

	if notReached != nil || unchecked != nil {
		fmt.Fprintln(env.Stdout, "         (reported, not refused: the running controller asks each node again "+
			"every ten minutes and at each registration)")
	}

	return reportErr
}

// checkEFSHomeProbes reads the nodes' tunnels from the ledger alone, which maintenance does
// not take away, and judges them: what no node reached, and what could not be told.
func checkEFSHomeProbes(ctx context.Context, env cli.Env, fileSystem string, targets []string, uids efsUIDs,
) (error, error) {
	nodes, err := uids.WorkspaceNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list the nodes that run workspaces, whose tunnels are judged: %w", err)
	}

	probes, err := uids.EFSHomeProbes(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read the nodes' tunnel probes: %w", err)
	}

	return reportEFSHomeProbes(env, fileSystem, targets, nodes, probes, time.Now())
}

// efsUIDs reads what the ledger recorded of the EFS homes: the allocator, or a test's.
type efsUIDs interface {
	ReadEFSHomeUID(ctx context.Context, org, user int64) (int64, bool, error)
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
}

// efsProbeSkew is how far ahead of this host's clock an answer may be dated before the two
// clocks are taken to disagree.
const efsProbeSkew = time.Minute

// efsProbeStale is how old a node's last answer may be: three of the controller's probes,
// asked every ten minutes, missed. An older answer is could-not-tell, never reached.
const efsProbeStale = 30 * time.Minute

// reportEFSHomeProbes judges each node that runs workspaces by its last probe of the EFS
// homes (#1184): every mount target reached over the tunnel's TLS, from this file system,
// within efsProbeStale. A target a node did not reach is notReached; a node with no answer,
// an old one, one of another file system or one older than the probe's wire is unchecked,
// could-not-tell, never reached. targets is
// the mount targets EFS lists now, nil when they were not read (maintenance, or a failed
// read already reported): each must be one the answer reached.
//
// "REACHED OVER TLS", NEVER MORE: an NFS NULL call answers before any operation is
// authorised, so whether the tunnel's credential would be refused on another owner's
// access point is not what a probe shows.
func reportEFSHomeProbes(env cli.Env, fileSystem string, targets []string, nodes []alloc.WorkspaceNode,
	probes []alloc.EFSHomeProbe, now time.Time,
) (error, error) {
	byNode := map[string]alloc.EFSHomeProbe{}

	for _, p := range probes {
		byNode[p.Node] = p
	}

	var (
		errs    []error
		unknown []error
		asked   int
	)

	for _, n := range nodes {
		if !n.Runs {
			continue
		}

		asked++

		p, ok := byNode[n.Name]

		switch {
		case n.Wire < nodeapi.VersionHomesProbe:
			unknown = append(unknown, fmt.Errorf("node %s speaks wire %d, older than the probe's %d, so whether it "+
				"reaches the homes could not be told: upgrade it", n.Name, n.Wire, nodeapi.VersionHomesProbe))

			continue
		case !ok:
			unknown = append(unknown, fmt.Errorf("node %s has not answered a probe of its tunnel yet, so whether it "+
				"reaches the homes could not be told: is it registered, with node.efs_homes set, and is the "+
				"controller running?", n.Name))

			continue
		case p.FileSystem != fileSystem:
			unknown = append(unknown, fmt.Errorf("node %s was last probed against %s, not %s", n.Name, p.FileSystem,
				fileSystem))

			continue
		case now.Sub(p.ProbedAt) > efsProbeStale:
			unknown = append(unknown, fmt.Errorf("node %s last answered a probe at %s, more than %s ago, so whether it "+
				"reaches the homes now could not be told: is the controller running?", n.Name,
				p.ProbedAt.UTC().Format(time.RFC3339), efsProbeStale))

			continue
		case p.ProbedAt.After(now.Add(efsProbeSkew)):
			// LATER THAN NOW: this host's clock and the controller's disagree, and how old the
			// answer is could not be told.
			unknown = append(unknown, fmt.Errorf("node %s's last answer is dated %s, later than this host's clock, so "+
				"how old it is could not be told", n.Name, p.ProbedAt.UTC().Format(time.RFC3339)))

			continue
		}

		var (
			reached []string
			failed  bool
			named   = map[string]bool{}
		)

		for _, t := range p.Targets {
			named[t.Target.String()] = true

			if t.Outcome == nodeapi.ProbeReached {
				reached = append(reached, t.Target.String())

				continue
			}

			failed = true

			errs = append(errs, fmt.Errorf("node %s did not reach mount target %s: %s", n.Name, t.Target,
				probeMeaning(t.Outcome)))
		}

		// EVERY MOUNT TARGET EFS LISTS NOW: one added since the answer was never asked.
		for _, t := range targets {
			if !named[t] {
				failed = true

				unknown = append(unknown, fmt.Errorf("node %s's last answer did not ask mount target %s, so whether it "+
					"reaches it could not be told", n.Name, t))
			}
		}

		if !failed {
			fmt.Fprintf(env.Stdout, "         node %s reached %s over TLS, %s ago\n", n.Name,
				strings.Join(reached, ", "), now.Sub(p.ProbedAt).Round(time.Second))
		}
	}

	if asked == 0 {
		fmt.Fprintln(env.Stdout, "         no node runs workspaces yet, so no tunnel has been probed")
	}

	return errors.Join(errs...), errors.Join(unknown...)
}

// probeMeaning is a mount target's outcome in an operator's words.
func probeMeaning(outcome string) string {
	switch outcome {
	case nodeapi.ProbeUnreachable:
		return "no TCP connection to port 2049 (a route, a security group, or a connector's range)"
	case nodeapi.ProbeTLS:
		return "its TLS handshake failed (its name, Amazon's roots, or the client certificate)"
	case nodeapi.ProbeRefused:
		return "it refused the NFS NULL call"
	case nodeapi.ProbeTimeout:
		return "it did not answer within the probe's bound"
	default:
		return "an outcome billet does not define"
	}
}

// reportEFSHomes judges the file system as every mint does, and answers the mount targets
// EFS listed, nil when they were not read.
func reportEFSHomes(ctx context.Context, env cli.Env, e config.EFSHomesConfig, deployment string, checkUID int64,
	skipNetwork bool, efs efsHomesAPI, sts efshome.Assumer,
) ([]string, error) {
	uids := e.EffectiveUIDs()

	fmt.Fprintf(env.Stdout, "homes    efs %s in %s, owners' uids from %d to %d\n", e.FileSystemID, e.Region,
		uids.First, uids.Last)

	if skipNetwork {
		fmt.Fprintln(env.Stdout, "         (the file system is not asked during maintenance)")

		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	fs, err := efs.DescribeFileSystem(ctx, e.FileSystemID)
	if err != nil {
		return nil, fmt.Errorf("server.workspaces.homes.efs: could not read %s: %w", e.FileSystemID, err)
	}

	policy, policyErr := efs.FileSystemPolicy(ctx, e.FileSystemID)

	// THE SAME JUDGEMENT EVERY MINT MAKES (app.JudgeEFSFileSystem), so what passes here is
	// what a start is given a credential on.
	errs := app.JudgeEFSFileSystem(e, fs, policy, policyErr)
	if len(errs) == 0 {
		fmt.Fprintf(env.Stdout, "         policy denies %d ways in and allows nothing\n", len(efshome.RequiredDenials))
	}

	if len(errs) > 0 && errors.Is(errs[0], app.ErrEFSNoOwnARN) {
		return nil, fmt.Errorf("server.workspaces.homes.efs: %w", errs[0])
	}

	var targets []string

	if mts, err := efs.MountTargets(ctx, e.FileSystemID); err != nil {
		errs = append(errs, fmt.Errorf("could not list %s's mount targets: %w", e.FileSystemID, err))
	} else if up := app.EFSMountTargetAddrs(mts); len(up) == 0 {
		errs = append(errs, fmt.Errorf("%s has no available mount target with an IPv4 address, so no node could "+
			"mount a home", e.FileSystemID))
	} else {
		targets = up
		fmt.Fprintf(env.Stdout, "         mount targets %s\n", strings.Join(up, ", "))
	}

	if aps, err := efs.AccessPoints(ctx, e.FileSystemID); err != nil {
		errs = append(errs, fmt.Errorf("could not list %s's access points: %w", e.FileSystemID, err))
	} else {
		// EVERY ACCESS POINT A HOME OF ONE DEPLOYMENT, AS EVERY MINT REQUIRES.
		errs = append(errs, app.JudgeEFSAccessPoints(aps, deployment, e.FileSystemID, checkUID)...)

		fmt.Fprintf(env.Stdout, "         %d access points of EFS's %d a file system\n", len(aps),
			efsAccessPointLimit)
	}

	probe := strings.Replace(fs.ARN, ":file-system/"+e.FileSystemID, ":access-point/"+checkProbeAccessPoint, 1)

	if _, err := efshome.Mint(ctx, sts, efshome.MintRequest{RoleARN: e.ClientRoleARN, AccessPointARN: probe,
		FileSystemARN: fs.ARN, SessionName: efshome.CheckSessionName, ReadOnly: true}); err != nil {
		errs = append(errs, fmt.Errorf("the control plane could not mint from %s under a session policy, so no "+
			"workspace could mount its home: %w", e.ClientRoleARN, err))
	} else {
		fmt.Fprintf(env.Stdout, "         mints from %s, one access point a credential\n", e.ClientRoleARN)
	}

	if err := errors.Join(errs...); err != nil {
		return targets, fmt.Errorf("server.workspaces.homes.efs: this control plane cannot prove an owner's home "+
			"would be confined to them: %w", err)
	}

	return targets, nil
}
