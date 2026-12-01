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
	"github.com/junioryono/billet/internal/hostauthority"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
)

// `billet workspaces secrets` is the operator's view of workspace secrets (#1008).
// Its `key` commands are the custody of the keys that seal them: a key-encryption
// key is a file under the identity directory, the ledger names it by id and
// fingerprint, and the two never travel in one archive.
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

// keyConfig is the configuration a key command acts for, refused where the keys
// are not kept as files.
func keyConfig(cfgPath string) (*config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}

	if err := app.SecretKeysHere(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// keyDeployment is the deployment whose identity directory this is, peeked and
// never minted: a key command does not commission a host.
func keyDeployment(cfg *config.Config) (string, error) {
	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		return "", err
	}

	if !found {
		return "", fmt.Errorf("%s holds no deployment identity yet; a control plane mints one the first time it starts",
			cfg.Server.IdentityDir)
	}

	return deployment, nil
}

// withKeys runs fn under the identity directory's exclusion, taken before the
// directory is first read, with the deployment read and the ledger opened under it,
// and hands back to the service account every key file fn touched, a failure's
// included.
func withKeys(ctx context.Context, env cli.Env, cfgPath string,
	fn func(cfg *config.Config, deployment string, a *alloc.Allocator) (touched []string, err error),
) error {
	cfg, err := keyConfig(cfgPath)
	if err != nil {
		return err
	}

	// THE EXCLUSION BEFORE THE FIRST ACCESS, the identity's read included: a
	// deployment read before it could be another one's by the time the lock is held.
	acc, err := hostauthority.Open(ctx, cfg.Server.IdentityDir, hostauthority.Intent{Wait: hostauthority.Wait})
	if err != nil {
		return err
	}

	defer func() {
		if rerr := acc.Release(); rerr != nil {
			fmt.Fprintf(env.Stdout, "warn     could not release the authority exclusion: %v\n", rerr)
		}
	}()

	deployment, err := keyDeployment(cfg)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	touched, err := fn(cfg, deployment, a)

	dirs, files := app.SecretKeyArtefacts(cfg.Server.IdentityDir, touched)

	switch herr := acc.HandBackNamed(dirs, files); {
	case errors.Is(herr, hostauthority.ErrNotHandedBack):
		fmt.Fprintf(env.Stdout, "WARN     %v: the key files are readable by root alone\n", herr)
	case herr != nil:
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

	cfg, err := keyConfig(*cfgPath)
	if err != nil {
		return err
	}

	// AN OBSERVER: no exclusion, nothing created.
	deployment, err := keyDeployment(cfg)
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

	if blocking := report.Blocking(); len(blocking) > 0 {
		return fmt.Errorf("%d of the ledger's keys that values are sealed under cannot be opened on this host as "+
			"the ledger recorded them; import them with `billet workspaces secrets key import --from <archive>`",
			len(blocking))
	}

	return nil
}

// heldWords says what this host holds of a registered key.
func heldWords(held error, dir string) string {
	switch {
	case held == nil:
		return "held"
	case errors.Is(held, secretkeys.ErrKeyAbsent):
		return "ABSENT: no file under " + dir + " holds it"
	case errors.Is(held, secretkeys.ErrKeyMismatch):
		return "WRONG KEY: the file under its name is not the key the ledger recorded"
	default:
		return "UNREADABLE: " + held.Error()
	}
}

func printKeyReport(out io.Writer, report app.SecretKeysReport, dir string) {
	if len(report.Keys) == 0 {
		fmt.Fprintf(out, "The ledger names no secret key yet; `billet workspaces secrets key init` makes the first.\n")
	}

	for _, k := range report.Keys {
		fmt.Fprintf(out, "key %s  %-8s  made %s by %s  %s\n", k.Key.ID, k.Key.State, k.Key.CreatedAt,
			dash(k.Key.CreatedBy), heldWords(k.Held, dir))
	}

	for _, id := range report.Unnamed {
		fmt.Fprintf(out, "file %s  named by no row of this ledger (a mint that lost a race, or another ledger's); "+
			"left where it is\n", id)
	}
}

// onlyHere is said after a key is made: until it is exported, this host holds the
// only copy, and every other controller of the deployment opens nothing sealed
// under it.
func onlyHere(out io.Writer, id string) {
	fmt.Fprintf(out, "Key %s exists on this host only. Export it now, apart from the ledger's backups, and import it "+
		"on every other controller of this deployment: `billet workspaces secrets key export --to <dir>`. Until "+
		"then no backup of the ledger, and no other controller, opens a value sealed under it.\n", id)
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
		id, minted, wrote, err := app.MintSecretKey(ctx, a, cfg.Server.IdentityDir, deployment, operatorName(*by))
		if err != nil {
			return wrote, err
		}

		if !minted {
			fmt.Fprintf(env.Stdout, "The ledger's current secret key is already %s, and this host holds it; nothing "+
				"was made.\n", id)

			return wrote, nil
		}

		fmt.Fprintf(env.Stdout, "Made secret key %s under %s and named it current in the ledger.\n", id,
			secretkeys.Dir(cfg.Server.IdentityDir))
		onlyHere(env.Stdout, id)

		return wrote, nil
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
		id, n, wrote, err := app.RotateSecretKey(ctx, a, app.SecretKeyRing(ctx, cfg, deployment, a),
			cfg.Server.IdentityDir, operatorName(*by))
		if err != nil {
			return wrote, err
		}

		fmt.Fprintf(env.Stdout, "Secret key %s is current; %d data keys were re-wrapped under it, and no value "+
			"was touched. A rotation does not replace the data keys: it is no remedy for a key that leaked with a "+
			"copy of the ledger.\n", id, n)
		onlyHere(env.Stdout, id)

		return wrote, nil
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

	return withKeys(ctx, env, *cfgPath, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		// NO FILE IS NAMED FOR HAND-BACK: a retirement moves a key by a hard link, which
		// keeps its owner, and the directory it may make is handed back with the others.
		moved, err := app.RetireSecretKey(ctx, a, cfg.Server.IdentityDir, deployment, id, operatorName(*by))
		if err != nil {
			return nil, err
		}

		if !moved {
			fmt.Fprintf(env.Stdout, "Retired secret key %s: the ledger proved no data key is wrapped under it, and "+
				"no file of it is here to move.\n", id)

			return nil, nil
		}

		fmt.Fprintf(env.Stdout, "Retired secret key %s: the ledger proved no data key is wrapped under it, and its "+
			"file is moved aside under %s, never deleted.\n", id,
			filepath.Join(secretkeys.Dir(cfg.Server.IdentityDir), secretkeys.RetiredName))

		return nil, nil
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

	cfg, err := keyConfig(*cfgPath)
	if err != nil {
		return err
	}

	parent, err := filepath.Abs(*to)
	if err != nil {
		return err
	}

	if err := app.CheckKeyArchiveDestination(parent, cfg.Server.IdentityDir, app.PackagedBackupDir); err != nil {
		return fmt.Errorf("--to: %w", err)
	}

	deployment, err := keyDeployment(cfg)
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return err
	}

	path, written, missing, err := app.ArchiveSecretKeys(keys, cfg.Server.IdentityDir, deployment, parent,
		time.Now())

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

	for _, id := range missing {
		fmt.Fprintf(env.Stdout, "Retired key %s is held by no file here, and wraps nothing; it is not in the "+
			"archive.\n", id)
	}

	// WRITTEN BY ROOT, IT IS ROOT'S: a backup run as the service account into the same
	// directory then cannot read it, and refuses rather than trusting it by its name.
	if written && os.Geteuid() == 0 {
		fmt.Fprintf(env.Stdout, "WARN     %s is root's: a backup run as the service account cannot read it, so "+
			"keep it out of the directory the packaged backup archives keys into\n", path)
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
		src, err := filepath.Abs(*from)
		if err != nil {
			return nil, err
		}

		archive, err := secretkeys.ReadArchive(src, deployment)
		if err != nil {
			return nil, err
		}

		ledger, err := app.LedgerKeys(ctx, a)
		if err != nil {
			return nil, err
		}

		got, err := app.ImportSecretKeys(cfg.Server.IdentityDir, deployment, archive, ledger)
		printImport(env.Stdout, got)

		if err != nil {
			return got.Touched(), err
		}

		report, err := app.ReadSecretKeys(ctx, a, cfg.Server.IdentityDir, deployment)
		if err != nil {
			return got.Touched(), err
		}

		printKeyReport(env.Stdout, report, secretkeys.Dir(cfg.Server.IdentityDir))

		if blocking := report.Blocking(); len(blocking) > 0 {
			return got.Touched(), fmt.Errorf("%d of the ledger's keys that values are sealed under are still not "+
				"held here", len(blocking))
		}

		return got.Touched(), nil
	})
}

func printImport(out io.Writer, got secretkeys.ImportResult) {
	for _, id := range got.Installed {
		fmt.Fprintf(out, "imported secret key %s\n", id)
	}

	for _, id := range got.Already {
		fmt.Fprintf(out, "secret key %s was already here, byte for byte\n", id)
	}
}
