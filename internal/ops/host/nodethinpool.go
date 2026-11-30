package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/thinpool"
)

// NodeThinPool is `billet node thin-pool`: making the drive a node's root disks go on
// (ADR-033). Its one subcommand, init, erases a whole drive, so it is the one place
// a pool is made; a node's start only activates one.
func NodeThinPool(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || args[0] != "init" {
		return errors.New("billet node thin-pool: the subcommand is init")
	}

	return nodeThinPoolInit(ctx, env, args[1:], thinpool.Exec)
}

// nodeThinPoolInit gives a whole, blank drive to a root pool: it proves the drive
// blank, partitions it, formats the pool on it and prints the configuration that
// names it.
//
// THE OPERATOR NAMES THE DRIVE TWICE, the second time as the kernel calls it, and the
// two must agree before anything is written: a path through a symlink, or a
// renumbered drive, would otherwise erase whatever it now resolves to.
func nodeThinPoolInit(ctx context.Context, env cli.Env, args []string, run thinpool.Runner) error {
	flags := cli.NewFlagSet("billet node thin-pool init", env.Stdout)
	disk := flags.String("disk", "", "the whole drive to give to the pool, which is erased (required)")
	erase := flags.String("erase", "", "the drive's kernel name (nvme1n1), confirming it may be erased (required)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if *disk == "" || *erase == "" {
		return errors.New("billet node thin-pool init: --disk and --erase are both required; --erase is the drive's " +
			"kernel name, confirming it may be erased")
	}

	name, err := thinpool.DriveName(*disk)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	if name != *erase {
		return fmt.Errorf("billet node thin-pool init: %s is %s, not %s; nothing was erased", *disk, name, *erase)
	}

	// FROM HERE ON BY THE CONFIRMED KERNEL NAME, never the path: a symlink retargeted
	// after the comparison would otherwise erase another drive.
	prepared, err := thinpool.PrepareDrive(ctx, run, name)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	pool, err := thinpool.New(thinpool.PoolName, prepared.Metadata, prepared.Data, run)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	// THE DRIVE CHECKED ONCE MORE BEFORE ITS METADATA IS ZEROED: the attachment that
	// was proved and partitioned, still.
	if err := thinpool.SameAttachment(name, prepared.DiskSeq); err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	if err := pool.Format(ctx); err != nil {
		return fmt.Errorf("billet node thin-pool init: the drive is partitioned and the pool not made: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%s is now %s's root pool. Name it in the node's configuration:\n\n"+
		"node:\n  firecracker:\n    root_pool:\n      metadata: %s\n      data: %s\n", name, thinpool.PoolName,
		prepared.MetadataLink, prepared.DataLink)

	return err
}
