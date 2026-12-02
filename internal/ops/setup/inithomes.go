package setup

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/initconfig"
)

// cmdInitHomes prints server.workspaces.homes for where owners' credential homes live
// (#513, #1176): cephfs, naming the volume and group the control plane provisions every
// home in (#1157), or efs filled from the Terraform root's outputs (#1184), so an
// operator never copies an id by hand. It writes nothing: the block goes under
// server.workspaces in billet.yaml, beside the rest of that block.
func cmdInitHomes(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet init homes", env.Stdout)
	backend := fs.String("backend", "", "where owners' homes live: "+config.HomesCephFS+" (one CephFS volume the "+
		"control plane provisions) or "+config.HomesEFS+" (one EFS file system the control plane provisions)")
	outputs := fs.String("terraform-output", "", "efs: the file `terraform output -json` wrote after applying "+
		"billet's module with enable_homes = true, which fills the file system, region and client role")
	volume := fs.String("fs", "", "cephfs: the CephFS volume the homes live in, one per deployment")
	group := fs.String("group", "", "cephfs: the subvolume group holding this deployment's homes")
	keyring := fs.String("keyring-path", "", "cephfs: the provisioning identity's keyring on the control plane's "+
		"host; empty is ceph's own search path")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	var (
		e *config.EFSHomesConfig
		c *config.CephFSHomesConfig
	)

	switch *backend {
	case config.HomesEFS:
		if *outputs == "" {
			return errors.New("--backend efs needs --terraform-output, the outputs of billet's module applied with " +
				"enable_homes = true: the file system, region and client role come from there, never by hand")
		}

		raw, err := os.ReadFile(*outputs)
		if err != nil {
			return fmt.Errorf("read --terraform-output: %w", err)
		}

		parsed, err := initconfig.ParseHomesOutput(raw)
		if err != nil {
			return err
		}

		e = &parsed
		if *volume != "" || *group != "" || *keyring != "" {
			return errors.New("--fs, --group and --keyring-path name a cephfs block; an efs block comes from " +
				"--terraform-output alone")
		}
	case config.HomesCephFS:
		if *outputs != "" {
			return errors.New("--terraform-output fills an efs block; cephfs homes are named by --fs and --group")
		}

		// THE DEFAULTS LOAD WOULD FILL, written out, so the block printed is the one billet runs.
		c = &config.CephFSHomesConfig{FS: *volume, Group: *group, KeyringPath: *keyring,
			User: config.DefaultHomesUser(*volume, *group), Size: config.DefaultCephHomeSize}
	default:
		return fmt.Errorf("--backend is %q: say where owners' homes live, %s or %s", *backend, config.HomesCephFS,
			config.HomesEFS)
	}

	block, err := initconfig.HomesBlock(*backend, e, c)
	if err != nil {
		return err
	}

	fmt.Fprint(env.Stdout, "# server.workspaces.homes for billet.yaml: put this block under server.workspaces, "+
		"indented beside golden_images and network, then run billet check.\n"+block)

	return nil
}
