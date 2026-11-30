package workspaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/hostauthority"
	"github.com/junioryono/billet/internal/lifeops"
	"github.com/junioryono/billet/internal/retirement"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
)

// `billet workspaces secrets` is the operator's view of workspace secrets (#1008).
// Its `key` commands are the custody of the keys that seal them: a key-encryption
// key is a file under the identity directory, the ledger names it by id, and the
// two never travel in one archive.
func secrets(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || args[0] != "key" {
		return errors.New("usage: billet workspaces secrets key status|init|rotate|retire|export|import")
	}

	return secretKey(ctx, env, args[1:])
}

func secretKey(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet workspaces secrets key status|init|rotate|retire|export|import")
	}

	switch args[0] {
	case "status":
		return keyStatus(ctx, env, args[1:])
	case "init":
		return keyInit(ctx, env, args[1:])
	case "rotate":
		return keyRotate(ctx, env, args[1:])
	case "retire":
		return keyRetire(ctx, env, args[1:])
	case "export":
		return keyExport(ctx, env, args[1:])
	case "import":
		return keyImport(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown secrets key command %q; try status, init, rotate, retire, export or import", args[0])
}

// keyHost is the configuration and deployment a key command acts for.
func keyHost(cfgPath string) (*config.Config, string, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, "", err
	}

	if err := app.SecretKeysHere(cfg); err != nil {
		return nil, "", err
	}

	// PEEKED, NEVER MINTED: a key command does not commission a host.
	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		return nil, "", err
	}

	if !found {
		return nil, "", fmt.Errorf("%s holds no deployment identity yet; a control plane mints one the first "+
			"time it starts", cfg.Server.IdentityDir)
	}

	return cfg, deployment, nil
}

// withKeys runs fn under the identity directory's exclusion, with the ledger opened
// under it, and hands back to the service account every key file fn says it wrote.
func withKeys(ctx context.Context, env cli.Env, cfgPath string,
	fn func(cfg *config.Config, deployment string, a *alloc.Allocator) (wrote []string, err error),
) error {
	cfg, deployment, err := keyHost(cfgPath)
	if err != nil {
		return err
	}

	// THE EXCLUSION BEFORE THE LEDGER, which borrows it, and before any key file.
	acc, err := hostauthority.Open(ctx, cfg.Server.IdentityDir, hostauthority.Intent{Wait: hostauthority.Wait})
	if err != nil {
		return err
	}

	defer func() {
		if rerr := acc.Release(); rerr != nil {
			fmt.Fprintf(env.Stdout, "warn     could not release the authority exclusion: %v\n", rerr)
		}
	}()

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	wrote, err := fn(cfg, deployment, a)

	if herr := HandBackSecretKeys(cfg.Server.IdentityDir, wrote); herr != nil {
		err = errors.Join(err, herr)
	}

	return err
}

func keyStatus(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key status", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, deployment, err := keyHost(*cfgPath)
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	report, err := app.ReadSecretKeys(ctx, a, cfg.Server.IdentityDir, deployment)
	if err != nil {
		return err
	}

	printKeyReport(env.Stdout, report, secretkeys.Dir(cfg.Server.IdentityDir))

	if missing := report.Missing(); len(missing) > 0 {
		return fmt.Errorf("%d of the ledger's keys cannot be opened on this host, so the values sealed under "+
			"them cannot be either; import them with `billet workspaces secrets key import --from <archive>`",
			len(missing))
	}

	return nil
}

func printKeyReport(out io.Writer, report app.SecretKeysReport, dir string) {
	if len(report.Keys) == 0 {
		fmt.Fprintf(out, "The ledger names no secret key yet; `billet workspaces secrets key init` makes the first.\n")
	}

	for _, k := range report.Keys {
		held := "held"

		switch {
		case errors.Is(k.Held, secretkeys.ErrKeyAbsent):
			held = "ABSENT: no file under " + dir + " holds it"
		case k.Held != nil:
			held = "UNREADABLE: " + k.Held.Error()
		}

		fmt.Fprintf(out, "key %s  %-8s  made %s by %s  %s\n", k.Key.ID, k.Key.State, k.Key.CreatedAt,
			dash(k.Key.CreatedBy), held)
	}

	for _, id := range report.Unnamed {
		fmt.Fprintf(out, "file %s  named by no row of this ledger (a mint that lost a race, or another ledger's); "+
			"left where it is\n", id)
	}
}

func keyInit(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key init", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return withKeys(ctx, env, *cfgPath, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		id, minted, err := app.MintSecretKey(ctx, a, cfg.Server.IdentityDir, deployment, operatorName(*by))
		if err != nil {
			return nil, err
		}

		if !minted {
			fmt.Fprintf(env.Stdout, "The ledger's current secret key is already %s; nothing was made.\n", id)

			return nil, nil
		}

		fmt.Fprintf(env.Stdout, "Made secret key %s under %s and named it current in the ledger.\n", id,
			secretkeys.Dir(cfg.Server.IdentityDir))
		fmt.Fprintf(env.Stdout, "Archive it now, somewhere other than the ledger's backups: `billet workspaces "+
			"secrets key export --to <dir>`. Without it, no backup of this ledger opens a value.\n")

		return []string{id}, nil
	})
}

func keyRotate(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key rotate", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return withKeys(ctx, env, *cfgPath, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		id, n, err := app.RotateSecretKey(ctx, a, app.SecretKeyRing(cfg, deployment), cfg.Server.IdentityDir,
			operatorName(*by))
		if err != nil {
			return []string{id}, err
		}

		fmt.Fprintf(env.Stdout, "Secret key %s is current; %d data keys were re-wrapped under it, and no value "+
			"was touched.\n", id, n)
		fmt.Fprintf(env.Stdout, "Archive it before the previous key is retired: `billet workspaces secrets key "+
			"export --to <dir>`.\n")

		return []string{id}, nil
	})
}

func keyRetire(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key retire", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}

	if err := secretkeys.CheckID(id); err != nil {
		return fmt.Errorf("usage: billet workspaces secrets key retire <key> [--by NAME]: %w", err)
	}

	return withKeys(ctx, env, *cfgPath, func(cfg *config.Config, _ string, a *alloc.Allocator) ([]string, error) {
		if err := app.RetireSecretKey(ctx, a, cfg.Server.IdentityDir, id, operatorName(*by)); err != nil {
			return nil, err
		}

		fmt.Fprintf(env.Stdout, "Retired secret key %s: the ledger proved no data key is wrapped under it, and its "+
			"file is moved aside under %s, never deleted.\n", id,
			filepath.Join(secretkeys.Dir(cfg.Server.IdentityDir), secretkeys.RetiredName))

		return []string{id}, nil
	})
}

func keyExport(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key export", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	to := fs.String("to", "", "the directory to write the key archive under (created 0700 if absent)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *to == "" {
		return errors.New("billet workspaces secrets key export needs --to <dir>, somewhere other than the " +
			"ledger's backups")
	}

	cfg, deployment, err := keyHost(*cfgPath)
	if err != nil {
		return err
	}

	parent, err := filepath.Abs(*to)
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	path, written, err := app.ArchiveSecretKeys(ctx, a, cfg.Server.IdentityDir, deployment, parent, time.Now())

	switch {
	case err != nil:
		return err
	case path == "":
		return errors.New("the ledger names no secret key, so there is nothing to export")
	case !written:
		fmt.Fprintf(env.Stdout, "%s already holds exactly these keys; nothing was written.\n", path)
	default:
		fmt.Fprintf(env.Stdout, "Wrote the key archive %s.\n", path)
	}

	fmt.Fprintf(env.Stdout, "Keep it apart from the ledger's backups: an archive of the ledger and one of its "+
		"keys together open every value.\n")

	return nil
}

func keyImport(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets key import", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	from := fs.String("from", "", "the key archive to import, as `key export` or `local backup` wrote it")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *from == "" {
		return errors.New("billet workspaces secrets key import needs --from <archive>")
	}

	return withKeys(ctx, env, *cfgPath, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		got, err := ImportSecretKeys(cfg.Server.IdentityDir, deployment, *from)
		if err != nil {
			return nil, err
		}

		printImport(env.Stdout, got)

		report, err := app.ReadSecretKeys(ctx, a, cfg.Server.IdentityDir, deployment)
		if err != nil {
			return got.Installed, err
		}

		printKeyReport(env.Stdout, report, secretkeys.Dir(cfg.Server.IdentityDir))

		if missing := report.Missing(); len(missing) > 0 {
			return got.Installed, fmt.Errorf("%d of the ledger's keys are still not held here", len(missing))
		}

		return got.Installed, nil
	})
}

// ImportSecretKeys installs a key archive's keys under identityDir, for a command
// that holds the identity directory's exclusion: `key import`, and a restore given
// --secret-keys. The caller hands the installed files back.
func ImportSecretKeys(identityDir, deployment, from string) (secretkeys.ImportResult, error) {
	src, err := filepath.Abs(from)
	if err != nil {
		return secretkeys.ImportResult{}, err
	}

	return secretkeys.Import(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, src)
}

func printImport(out io.Writer, got secretkeys.ImportResult) {
	for _, id := range got.Installed {
		fmt.Fprintf(out, "imported secret key %s\n", id)
	}

	for _, id := range got.Already {
		fmt.Fprintf(out, "secret key %s was already here, byte for byte\n", id)
	}
}

// HandBackSecretKeys gives the key files a privileged command wrote, and the
// directories holding them, to the account the control plane runs as: a 0600 file
// root owns would refuse the control plane every value sealed under it. Named, never
// walked, through lifeops' one repair (no link followed, no second name); nothing
// happens for anyone but root, or on a host whose service account is not recorded.
func HandBackSecretKeys(identityDir string, ids []string) error {
	if len(ids) == 0 || os.Geteuid() != 0 || !retirement.SupportedHere() {
		return nil
	}

	acct, err := retirement.ReadServiceAccount()

	switch {
	case errors.Is(err, retirement.ErrNoServiceAccount):
		return nil
	case err != nil:
		return fmt.Errorf("the secret keys written under %s could not be handed to the service account, "+
			"because its record could not be read: %w", identityDir, err)
	}

	dir := secretkeys.DirName
	retired := filepath.Join(dir, secretkeys.RetiredName)
	targets := []lifeops.RepairTarget{{Name: dir, Dir: true}}

	if _, err := os.Lstat(filepath.Join(identityDir, retired)); err == nil {
		targets = append(targets, lifeops.RepairTarget{Name: retired, Dir: true})
	}

	for _, id := range ids {
		for _, under := range []string{dir, retired} {
			name := filepath.Join(under, secretkeys.FileName(id))
			if _, err := os.Lstat(filepath.Join(identityDir, name)); err == nil {
				targets = append(targets, lifeops.RepairTarget{Name: name})
			}
		}
	}

	if _, err := lifeops.NewConverger(lifeops.NewInspector()).RepairPaths(identityDir, targets, acct.UID,
		acct.GID); err != nil {
		return fmt.Errorf("give the secret keys under %s to %s: %w", identityDir, acct.User, err)
	}

	return nil
}
