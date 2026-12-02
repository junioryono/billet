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
// (#513, #1176): cephfs, or efs filled from the Terraform root's outputs (#1184), so an
// operator never copies an id by hand. It writes nothing: the block goes under
// server.workspaces in billet.yaml, beside the rest of that block.
func cmdInitHomes(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet init homes", env.Stdout)
	backend := fs.String("backend", "", "where owners' homes live: "+config.HomesCephFS+" (each workspace node's "+
		"CephFS) or "+config.HomesEFS+" (one EFS file system the control plane provisions)")
	outputs := fs.String("terraform-output", "", "efs: the file `terraform output -json` wrote after applying "+
		"billet's module with enable_homes = true, which fills the file system, region and client role")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	var e *config.EFSHomesConfig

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
	case config.HomesCephFS:
		if *outputs != "" {
			return errors.New("--terraform-output fills an efs block; cephfs homes are each node's node.ceph.homes")
		}
	default:
		return fmt.Errorf("--backend is %q: say where owners' homes live, %s or %s", *backend, config.HomesCephFS,
			config.HomesEFS)
	}

	block, err := initconfig.HomesBlock(*backend, e)
	if err != nil {
		return err
	}

	fmt.Fprint(env.Stdout, "# server.workspaces.homes for billet.yaml: put this block under server.workspaces, "+
		"indented beside golden_images and network, then run billet check.\n"+block)

	return nil
}
