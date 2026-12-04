package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/drivewear"
	"github.com/junioryono/billet/internal/thinpool"
)

// driveWearDueAt is the wear at which `billet check` says a drive is due to be
// replaced: the default of the host role's health alert, which mails at
// billet_ceph_wear_alert_percent and may be told another.
const driveWearDueAt = 80

// driveWearOps is what the drive check asks of the host; a test stands answers in.
type driveWearOps struct {
	// controllers lists the NVMe controllers the kernel names, which needs no root.
	controllers func() ([]string, error)
	read        func(context.Context) ([]drivewear.Drive, error)
	// poolDrive is the controller that carries the root pool's data partition, and
	// identity the drive a controller carries now.
	poolDrive func(data string) (string, error)
	identity  func(controller string) (string, error)
}

// hostDriveWearOps asks the host itself.
var hostDriveWearOps = driveWearOps{
	controllers: drivewear.Controllers,
	read:        func(ctx context.Context) ([]drivewear.Drive, error) { return drivewear.Read(ctx, drivewear.Exec) },
	poolDrive: func(data string) (string, error) {
		name, err := thinpool.DriveName(data)
		if err != nil {
			return "", err
		}

		return drivewear.DriveOf(name)
	},
	identity: drivewear.IdentityOf,
}

// checkDriveWear says how worn each NVMe drive of the host is, by its own health
// log (#707), marking the root pool's: that drive is a consumable, replaced on its
// wear. A drive saying it is failing fails the check only when it is, or may be, the
// root pool's, since the node's guests write to it; anything else is said.
//
// SMARTCTL NEEDS ROOT to open a controller, so a check run as another user on a host
// with NVMe drives says it could not tell rather than reporting drives it did not
// read; a drive that could not be read is said so, never shown unworn.
func checkDriveWear(ctx context.Context, env cli.Env, cfg *config.Config, root bool, ops driveWearOps) error {
	controllers, err := ops.controllers()
	if err != nil {
		fmt.Fprintf(env.Stdout, "drive    the NVMe drives' wear cannot be told: %v\n", err)

		return nil
	}

	if len(controllers) == 0 {
		fmt.Fprintf(env.Stdout, "drive    no NVMe drive on this host reports its wear\n")

		return nil
	}

	if !root {
		fmt.Fprintf(env.Stdout, "drive    the wear of %d NVMe drive(s) cannot be read without root; run billet "+
			"check as root\n", len(controllers))

		return nil
	}

	drives, err := ops.read(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "drive    the NVMe drives' wear cannot be told: %v\n", err)

		return nil
	}

	pooled := cfg.Node.Firecracker != nil && cfg.Node.Firecracker.RootPool != nil
	pool, poolUnknown := "", false

	if pooled {
		pool, poolUnknown = poolDriveID(env, cfg.Node.Firecracker.RootPool.Data, drives, ops)
	}

	var failing error

	for i := range drives {
		d := &drives[i]

		role := ""
		if pool != "" && d.ID == pool {
			role = " (the root pool's)"
		}

		if d.Err != nil {
			fmt.Fprintf(env.Stdout, "drive    %s %s%s: its wear cannot be told: %v\n", d.Controller, d.ID, role, d.Err)

			continue
		}

		note := ""
		if d.PercentageUsed >= driveWearDueAt {
			note = fmt.Sprintf("; due for replacement, past %d%%", driveWearDueAt)
		}

		if d.Failing {
			note += fmt.Sprintf("; it says it is FAILING (critical warning 0x%02x)", d.CriticalWarning)
		}

		fmt.Fprintf(env.Stdout, "drive    %s %s%s: %d%% of its rated endurance used, %d%% spare, %.1f TB written%s\n",
			d.Controller, d.ID, role, d.PercentageUsed, d.AvailableSpare, d.WrittenBytes/1e12, note)

		// WHETHER A FAILING DRIVE IS THE POOL'S IS ANSWERED, never assumed no: a pool
		// whose drive cannot be placed fails on any drive saying it is failing, and the
		// pool's drive fails on any path to it that says so.
		switch {
		case !d.Failing:
		case pool != "" && d.ID == pool:
			failing = errors.Join(failing, fmt.Errorf("the root pool's drive %s (%s) says it is failing, and the "+
				"node's guests write to it; replace it", d.Controller, d.ID))
		case poolUnknown:
			failing = errors.Join(failing, fmt.Errorf("%s (%s) says it is failing, and whether it holds the root "+
				"pool cannot be told", d.Controller, d.ID))
		}
	}

	return failing
}

// poolDriveID is the drive, by its ID, that holds the root pool's data: the controller
// the data partition is on, named by the identity read through it, and by the same
// identity read again once the partition is placed, since the kernel gives a
// controller's name to whatever drive it attaches next. It answers unknown, said, when
// either cannot be told or the two disagree, since another path to the same drive
// could then be the pool's.
func poolDriveID(env cli.Env, data string, drives []drivewear.Drive, ops driveWearOps) (string, bool) {
	controller, err := ops.poolDrive(data)
	if err != nil {
		fmt.Fprintf(env.Stdout, "drive    which drive holds the root pool cannot be told: %v\n", err)

		return "", true
	}

	now, err := ops.identity(controller)
	if err != nil {
		fmt.Fprintf(env.Stdout, "drive    which drive holds the root pool cannot be told: %v\n", err)

		return "", true
	}

	for i := range drives {
		if drives[i].Controller != controller || drives[i].ID == "" {
			continue
		}

		if drives[i].ID != now {
			fmt.Fprintf(env.Stdout, "drive    which drive holds the root pool cannot be told: %s carried %s when "+
				"read, and carries %s now\n", controller, drives[i].ID, now)

			return "", true
		}

		return now, false
	}

	fmt.Fprintf(env.Stdout, "drive    which drive holds the root pool cannot be told: %s's identity could not be "+
		"read\n", controller)

	return "", true
}
