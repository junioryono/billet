package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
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
func checkEFSHomes(ctx context.Context, env cli.Env, cfg *config.Config, skipNetwork bool) error {
	if cfg.HomesBackend() != config.HomesEFS {
		return nil
	}

	e := *cfg.Server.Workspaces.Homes.EFS
	creds := awscreds.Default()

	return reportEFSHomes(ctx, env, e, skipNetwork, awsefs.New(e.Region, e.EFSEndpoint, creds, nil),
		awssts.New(e.Region, e.STSEndpoint, creds, nil))
}

func reportEFSHomes(ctx context.Context, env cli.Env, e config.EFSHomesConfig, skipNetwork bool, efs efsHomesAPI,
	sts efshome.Assumer,
) error {
	uids := e.EffectiveUIDs()

	fmt.Fprintf(env.Stdout, "homes    efs %s in %s, owners' uids %d to %d (%d reserved for billet's check)\n",
		e.FileSystemID, e.Region, uids.First, uids.Last-1, uids.Reserved())

	if skipNetwork {
		fmt.Fprintln(env.Stdout, "         (the file system is not asked during maintenance)")

		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	fs, err := efs.DescribeFileSystem(ctx, e.FileSystemID)
	if err != nil {
		return fmt.Errorf("server.workspaces.homes.efs: could not read %s: %w", e.FileSystemID, err)
	}

	// THE ARN THE POLICY IS JUDGED AGAINST IS EFS'S OWN, AND NAMES THIS FILE SYSTEM: an
	// answer without one would let a policy on every resource pass for a policy on none.
	if !strings.HasPrefix(fs.ARN, "arn:") || !strings.HasSuffix(fs.ARN, ":file-system/"+e.FileSystemID) {
		return fmt.Errorf("server.workspaces.homes.efs: EFS described %s without its own ARN", e.FileSystemID)
	}

	var errs []error

	switch {
	case !fs.Encrypted:
		errs = append(errs, fmt.Errorf("%s is not encrypted at rest; a home holds its owner's login and "+
			"conversations, so its file system must be (create it encrypted: EFS cannot encrypt one in place)",
			e.FileSystemID))
	case fs.LifeCycleState != "available":
		errs = append(errs, fmt.Errorf("%s is %q, not available", e.FileSystemID, fs.LifeCycleState))
	}

	policy, err := efs.FileSystemPolicy(ctx, e.FileSystemID)

	switch {
	case errors.Is(err, awsefs.ErrPolicyNotFound):
		errs = append(errs, fmt.Errorf("%s: %w; write billet's deny-only policy (billet's Terraform module "+
			"homes-efs does)", e.FileSystemID, efshome.ErrNoPolicy))
	case err != nil:
		errs = append(errs, fmt.Errorf("could not read %s's policy: %w", e.FileSystemID, err))
	default:
		if err := efshome.JudgePolicy(policy, fs.ARN); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintf(env.Stdout, "         policy denies %d ways in and allows nothing\n",
				len(efshome.RequiredDenials))
		}
	}

	if mts, err := efs.MountTargets(ctx, e.FileSystemID); err != nil {
		errs = append(errs, fmt.Errorf("could not list %s's mount targets: %w", e.FileSystemID, err))
	} else {
		var up []string

		for _, mt := range mts {
			if mt.LifeCycleState == "available" {
				up = append(up, mt.IP+" ("+mt.AvailabilityZone+")")
			}
		}

		if len(up) == 0 {
			errs = append(errs, fmt.Errorf("%s has no available mount target, so no node could mount a home",
				e.FileSystemID))
		} else {
			fmt.Fprintf(env.Stdout, "         mount targets %s\n", strings.Join(up, ", "))
		}
	}

	if aps, err := efs.AccessPoints(ctx, e.FileSystemID); err != nil {
		errs = append(errs, fmt.Errorf("could not list %s's access points: %w", e.FileSystemID, err))
	} else {
		fmt.Fprintf(env.Stdout, "         %d access points of EFS's %d a file system\n", len(aps),
			efsAccessPointLimit)
	}

	probe := strings.Replace(fs.ARN, ":file-system/"+e.FileSystemID, ":access-point/"+checkProbeAccessPoint, 1)

	if _, err := efshome.Mint(ctx, sts, efshome.MintRequest{RoleARN: e.ClientRoleARN, AccessPointARN: probe,
		FileSystemID: e.FileSystemID, SessionName: efshome.CheckSessionName, ReadOnly: true}); err != nil {
		errs = append(errs, fmt.Errorf("the control plane could not mint from %s under a session policy, so no "+
			"workspace could mount its home: %w", e.ClientRoleARN, err))
	} else {
		fmt.Fprintf(env.Stdout, "         mints from %s, one access point a credential\n", e.ClientRoleARN)
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("server.workspaces.homes.efs: this control plane cannot prove an owner's home would be "+
			"confined to them: %w", err)
	}

	return nil
}
