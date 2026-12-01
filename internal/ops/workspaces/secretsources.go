package workspaces

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/onepassword"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// `billet workspaces secrets source` and `sync` (#1008, ADR-043): a scope's
// 1Password service account, whose token billet seals and keeps to read the values
// the scope's references name, and the sync that reads them through `op`.
//
// A TOKEN IS NEVER AN ARGUMENT, as a value is not: it is read from a file or from
// standard input. `op` is named by an absolute path and never looked up.

// defaultOpTimeout bounds one read of `op`.
const defaultOpTimeout = 60 * time.Second

func sourceCommand(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet workspaces secrets source (add | ls | token | remove)")
	}

	switch args[0] {
	case "add":
		return addSource(ctx, env, args[1:])
	case "ls", "list":
		return listSources(ctx, env, args[1:])
	case "token":
		return replaceSourceToken(ctx, env, args[1:])
	case "remove":
		return removeSource(ctx, env, args[1:])
	}

	return errors.New("unknown workspaces secrets source command; try add, ls, token or remove")
}

// readToken reads a service account's token from a file or standard input, without
// the newline that ended its line.
func readToken(env cli.Env, path string) (onepassword.Token, error) {
	raw, err := readSecretValue(env, path)
	if err != nil {
		return onepassword.Token{}, err
	}
	defer clear(raw)

	tok, err := onepassword.NewToken(string(valueFor(workspacesecret.TargetEnv, raw)))
	if err != nil {
		return onepassword.Token{}, fmt.Errorf("the token: %w", err)
	}

	return tok, nil
}

// sealingHost opens the operator's ledger, and answers the config and deployment the
// deployment's ring is made from, as `set` does.
func sealingHost(ctx context.Context, cfgPath string) (*alloc.Allocator, *config.Config, string, func(), error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, "", nil, err
	}

	deployment, err := app.SealingDeployment(cfg)
	if err != nil {
		return nil, nil, "", nil, err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return nil, nil, "", nil, err
	}

	return a, cfg, deployment, closeDB, nil
}

func addSource(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets source add", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopeFlag := fs.String("scope", "", "repository:<id> or owner:<organisation id>:<user id>, by GitHub's ids")
	name := fs.String("name", "", "the source's name at its scope: lowercase letters, digits and hyphens")
	tokenFile := fs.String("token-file", "", "read the service account's token from this regular file; standard "+
		"input when omitted")
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	const usage = "billet workspaces secrets source add --scope S --name NAME [--token-file PATH] [--by NAME]"

	if err := noArguments(fs, args, usage); err != nil {
		return err
	}

	scope, err := parseSecretScope(*scopeFlag)
	if err != nil {
		return err
	}

	if !alloc.SourceName(*name) {
		return fmt.Errorf("usage: %s: a source's name is lowercase letters, digits and hyphens", usage)
	}

	tok, err := readToken(env, *tokenFile)
	if err != nil {
		return err
	}

	a, cfg, deployment, closeDB, err := sealingHost(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	src, err := app.RegisterSecretSource(ctx, a, app.SealingRing(ctx, cfg, deployment, a), scope, *name, tok, operatorName(*by))
	if errors.Is(err, alloc.ErrNoSealingKey) {
		return fmt.Errorf("%w; `billet sealing key init` makes the deployment's first", err)
	}

	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Registered 1Password source %s at %s as source %s, its token sealed. Declare a value "+
		"from it with `billet workspaces secrets declare --source %s --reference op://<vault id>/<item id>/<field>`, "+
		"then `billet workspaces secrets sync %s --op <path to op>`.\n", src.Name, src.Scope, src.ID, src.ID, src.ID)

	return nil
}

func listSources(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets source ls", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopeFlag := fs.String("scope", "", "repository:<id> or owner:<organisation id>:<user id>; every scope when omitted")

	if err := noArguments(fs, args, "billet workspaces secrets source ls [--scope S]"); err != nil {
		return err
	}

	var scope *workspacesecret.Scope

	if *scopeFlag != "" {
		s, err := parseSecretScope(*scopeFlag)
		if err != nil {
			return err
		}

		scope = &s
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	found, err := a.ListWorkspaceSecretSources(ctx, scope, secretsListLimit)
	if err != nil {
		return err
	}

	if len(found) == 0 {
		fmt.Fprintln(env.Stdout, "No workspace secret source is registered.")

		return nil
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSCOPE\tNAME\tKIND\tSYNC\tAT\tREASON")

	for i := range found {
		s := &found[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Scope, s.Name, s.Kind, s.SyncState, dash(s.SyncedAt),
			dash(s.SyncReason))
	}

	return w.Flush()
}

func replaceSourceToken(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets source token", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	tokenFile := fs.String("token-file", "", "read the new token from this regular file; standard input when omitted")
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	id, err := oneSecretID(fs, args, "billet workspaces secrets source token <source id> [--token-file PATH] "+
		"[--by NAME]")
	if err != nil {
		return err
	}

	tok, err := readToken(env, *tokenFile)
	if err != nil {
		return err
	}

	a, cfg, deployment, closeDB, err := sealingHost(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	version, err := app.ReplaceSecretSourceToken(ctx, a, app.SealingRing(ctx, cfg, deployment, a), id, tok, operatorName(*by))
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Sealed version %d of source %s's token. The next sync reads with it. The token it "+
		"replaces is still valid until you revoke it in 1Password.\n", version, id)

	return nil
}

func removeSource(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets source remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	id, err := oneSecretID(fs, args, "billet workspaces secrets source remove <source id> [--by NAME]")
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if err := a.RemoveSource(ctx, id, operatorName(*by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Removed source %s and erased its token from the ledger's row. Archives taken before "+
		"still hold it sealed, and the token itself is still valid: revoke it in 1Password.\n", id)

	return nil
}

func syncSource(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets sync", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	op := fs.String("op", "", "the absolute path, with no link in it, of 1Password's op CLI, which billet runs "+
		"and never looks up; it and every directory above it must be root's or this user's alone")
	timeout := fs.Duration("timeout", defaultOpTimeout, "how long one read of op may take")
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	const usage = "billet workspaces secrets sync <source id> --op /ABSOLUTE/PATH/op [--timeout D] [--by NAME]"

	id, err := oneSecretID(fs, args, usage)
	if err != nil {
		return err
	}

	if !filepath.IsAbs(*op) || *timeout <= 0 {
		return fmt.Errorf("usage: %s: op is named by an absolute path, and a read has a time", usage)
	}

	a, cfg, deployment, closeDB, err := sealingHost(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	runner := onepassword.Runner{Path: *op, Timeout: *timeout, Max: workspacesecret.MaxFileValue}

	report, err := app.SyncSecretSource(ctx, a, app.SealingRing(ctx, cfg, deployment, a), runner, id, operatorName(*by))

	// WHAT OP LEFT IS KILLED BEFORE THIS PROCESS EXITS: a read that could not prove
	// op's group empty left it to a supervisor, a goroutine that would die with the
	// process and leave the token in what it was killing.
	drained := drainSupervisors(ctx, env)
	if !drained {
		fmt.Fprintln(env.Stderr, "billet: op left processes that could not be killed; look for op still running "+
			"as this user")
	}

	if errors.Is(err, alloc.ErrSourceMoved) {
		return fmt.Errorf("%w; nothing was recorded", err)
	}

	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Synced source %s: read %d values, %d changed. A workspace receives a changed value at "+
		"its next delivery.\n", report.Source.Name, report.Read, report.Changed)

	return nil
}

// drainSupervisors waits for what op left to be killed, saying so when it has to wait
// at all, and reports whether everything op started is gone.
func drainSupervisors(ctx context.Context, env cli.Env) bool {
	base := context.WithoutCancel(ctx)

	quick, stop := context.WithTimeout(base, 100*time.Millisecond)
	drained := onepassword.Drain(quick)

	stop()

	if drained {
		return true
	}

	fmt.Fprintf(env.Stderr, "billet: waiting up to %s for processes op left to be killed\n", onepassword.SuperviseFor)

	rest, stop := context.WithTimeout(base, onepassword.SuperviseFor)
	defer stop()

	return onepassword.Drain(rest)
}
