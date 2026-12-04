package host

import (
	"context"
	"fmt"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/drivewear"
	"github.com/junioryono/billet/internal/thinpool"
)

// driveWearReplaceAt is the wear at which `billet check` says a drive is due to be
// replaced: the host role's health alert mails at the same default
// (billet_ceph_wear_alert_percent).
const driveWearReplaceAt = 80

// driveWearOps is what the drive check asks of the host; a test stands answers in.
type driveWearOps struct {
	read func(context.Context) ([]drivewear.Drive, error)
	// poolDrive is the controller that carries the root pool's data partition.
	poolDrive func(data string) (string, error)
}

// hostDriveWearOps asks the host itself.
var hostDriveWearOps = driveWearOps{
	read: func(ctx context.Context) ([]drivewear.Drive, error) { return drivewear.Read(ctx, drivewear.Exec) },
	poolDrive: func(data string) (string, error) {
		name, err := thinpool.DriveName(data)
		if err != nil {
			return "", err
		}

		return drivewear.DriveOf(name)
	},
}

// checkDriveWear says how worn each NVMe drive of the host is, by its own health
// log (#707), marking the root pool's: that drive is a consumable, replaced on its
// wear. Only a root pool's drive saying it is failing fails the check, since the
// node's guests write to it; anything else is said.
//
// SMARTCTL NEEDS ROOT to open a controller, so a check run as another user says it
// could not tell rather than reporting drives it did not read; a drive that could
// not be read is said so, never shown unworn.
func checkDriveWear(ctx context.Context, env cli.Env, cfg *config.Config, root bool, ops driveWearOps) error {
	if !root {
		fmt.Fprintf(env.Stdout, "drive    the NVMe drives' wear cannot be read without root; run billet check "+
			"as root\n")

		return nil
	}

	drives, err := ops.read(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "drive    the NVMe drives' wear cannot be told: %v\n", err)

		return nil
	}

	if len(drives) == 0 {
		fmt.Fprintf(env.Stdout, "drive    no NVMe drive on this host reports its wear\n")

		return nil
	}

	pool := ""

	if cfg.Node.Firecracker != nil && cfg.Node.Firecracker.RootPool != nil {
		pool, err = ops.poolDrive(cfg.Node.Firecracker.RootPool.Data)
		if err != nil {
			fmt.Fprintf(env.Stdout, "drive    which drive holds the root pool cannot be told: %v\n", err)
		}
	}

	var failing error

	for i := range drives {
		d := &drives[i]

		role := ""
		if d.Controller == pool {
			role = " (the root pool's)"
		}

		if d.Err != nil {
			fmt.Fprintf(env.Stdout, "drive    %s %s%s: its wear cannot be told: %v\n", d.Controller, d.ID, role, d.Err)

			continue
		}

		note := ""
		if d.PercentageUsed >= driveWearReplaceAt {
			note = fmt.Sprintf("; past the %d%% at which it is replaced", driveWearReplaceAt)
		}

		if d.Failing {
			note += fmt.Sprintf("; it says it is FAILING (critical warning %d)", d.CriticalWarning)
		}

		fmt.Fprintf(env.Stdout, "drive    %s %s%s: %d%% of its rated endurance used, %d%% spare, %.1f TB written%s\n",
			d.Controller, d.ID, role, d.PercentageUsed, d.AvailableSpare, d.WrittenBytes/1e12, note)

		if d.Failing && d.Controller == pool {
			failing = fmt.Errorf("the root pool's drive %s (%s) says it is failing, and the node's guests write "+
				"to it; replace it", d.Controller, d.ID)
		}
	}

	return failing
}
