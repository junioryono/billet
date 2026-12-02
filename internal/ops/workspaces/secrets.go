package workspaces

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// `billet workspaces secrets` (#1008, ADR-043): an operator's declarations of what
// a scope's workspaces receive, and the values billet holds for them. An operator on
// the controller host already holds the ledger and the use of its sealing keys, so
// what is declared here is recorded as `operator <name>`, and said plainly to be
// unproved by GitHub; a person signed in declares through the API instead.
//
// A VALUE IS NEVER AN ARGUMENT: it is read from a file or from standard input, so it
// never stands in a shell's history or a process listing.

// secretsListLimit is how many declarations or events a listing shows.
const secretsListLimit = 500

// secrets is `billet workspaces secrets`. No error it answers carries an argument
// shaped as an id back: what was typed as one may have been a credential.
func secrets(ctx context.Context, env cli.Env, args []string) error {
	err := dispatchSecrets(ctx, env, args)

	for _, arg := range args {
		if isSecretID(arg) {
			err = withoutID(err, arg)
		}
	}

	return err
}

// isSecretID is 32 lowercase hexadecimal digits.
func isSecretID(s string) bool { return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == "" }

func dispatchSecrets(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return listSecrets(ctx, env, args)
	}

	switch args[0] {
	case "ls", "list":
		return listSecrets(ctx, env, args[1:])
	case "show":
		return showSecret(ctx, env, args[1:])
	case "declare":
		return declareSecret(ctx, env, args[1:])
	case "set":
		return setSecret(ctx, env, args[1:])
	case "remove":
		return removeSecret(ctx, env, args[1:])
	case "access":
		return accessSecret(ctx, env, args[1:])
	case "audit":
		return auditSecrets(ctx, env, args[1:])
	case "source":
		return sourceCommand(ctx, env, args[1:])
	case "sync":
		return syncSource(ctx, env, args[1:])
	}

	return errors.New("unknown workspaces secrets command; try ls, show, declare, set, remove, access, audit, " +
		"source or sync")
}

// ErrOrganisationScope is a declaration at an organisation's scope, which nothing the
// workspaces App holds proves an admin of (the workspace secrets record).
var ErrOrganisationScope = errors.New("an organisation's secrets are refused: nothing the workspaces App holds " +
	"proves an organisation's admin (measured 2026-11-30, docs/reference/records/workspace-secrets.md)")

// parseSecretScope is a scope as an operator writes it: repository:<id> or
// owner:<organisation id>:<user id>, GitHub's numeric ids.
func parseSecretScope(s string) (workspacesecret.Scope, error) {
	// NOTHING GIVEN IS QUOTED BACK, as everywhere in this command.
	bad := fmt.Errorf("%w: a scope is repository:<id> or owner:<organisation id>:<user id>, GitHub's ids",
		workspacesecret.ErrBadScope)

	kind, id, ok := strings.Cut(s, ":")
	if !ok {
		return workspacesecret.Scope{}, bad
	}

	scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(kind), id)
	if err != nil {
		return workspacesecret.Scope{}, bad
	}

	if scope.Kind == workspacesecret.ScopeOrganisation {
		return workspacesecret.Scope{}, ErrOrganisationScope
	}

	return scope, nil
}

// repositoriesFlag is a repeatable --repo <id>:<owner/name>.
type repositoriesFlag []alloc.SecretRepository

func (r *repositoriesFlag) String() string { return fmt.Sprint(len(*r)) }

func (r *repositoriesFlag) Set(v string) error {
	id, name, ok := strings.Cut(v, ":")

	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n <= 0 || name == "" {
		return fmt.Errorf("a repository is <id>:<owner/name>, GitHub's id and its name, not %q", v)
	}

	*r = append(*r, alloc.SecretRepository{ID: n, Name: name})

	return nil
}

func listSecrets(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets ls", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopeFlag := fs.String("scope", "", "repository:<id> or owner:<organisation id>:<user id>; every scope when omitted")

	if err := noArguments(fs, args, "billet workspaces secrets ls [--scope S]"); err != nil {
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

	found, err := a.ListWorkspaceSecrets(ctx, scope, secretsListLimit)
	if err != nil {
		return err
	}

	if len(found) == 0 {
		fmt.Fprintln(env.Stdout, "No workspace secret is declared.")

		return nil
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSCOPE\tTARGET\tNAME\tVALUE\tVERSION\tSOURCE")

	for i := range found {
		s := &found[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", s.ID, s.Scope, s.Target, s.Name, s.ValueState, s.Version,
			s.Source)
	}

	return w.Flush()
}

func showSecret(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets show", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	id, err := oneSecretID(fs, args, "billet workspaces secrets show <id>")
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	s, repos, err := a.WorkspaceSecretAndReach(ctx, id)
	if err != nil {
		return err
	}

	printSecret(env.Stdout, s, repos)

	return nil
}

// printSecret says a declaration and never its value, which no command shows.
func printSecret(out io.Writer, s alloc.WorkspaceSecret, repos []alloc.SecretRepository) {
	fmt.Fprintf(out, "secret      %s\n", s.ID)
	fmt.Fprintf(out, "scope       %s %s\n", s.Scope, dash(s.ScopeName))
	fmt.Fprintf(out, "target      %s %s\n", s.Target, s.Name)

	if s.Confirmed {
		fmt.Fprintln(out, "confirmed   yes: a tool executes or reads this path on entry")
	}

	fmt.Fprintf(out, "source      %s %s\n", s.Source, dash(s.Reference))
	fmt.Fprintf(out, "value       %s, version %d, at %s\n", s.ValueState, s.Version, dash(s.ValueAt))

	if s.StaleReason != "" {
		fmt.Fprintf(out, "stale       %s\n", s.StaleReason)
	}

	if s.Scope.Kind == workspacesecret.ScopeOwner {
		fmt.Fprintf(out, "reaches     %d repositories\n", len(repos))

		for _, r := range repos {
			fmt.Fprintf(out, "            %d %s\n", r.ID, r.Name)
		}
	}

	fmt.Fprintf(out, "declared    %s by %s\n", s.DeclaredAt, s.DeclaredBy)

	if s.RemovedAt != "" {
		fmt.Fprintf(out, "removed     %s by %s\n", s.RemovedAt, s.RemovedBy)
	}
}

func declareSecret(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets declare", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopeFlag := fs.String("scope", "", "repository:<id> or owner:<organisation id>:<user id>, by GitHub's ids")
	scopeName := fs.String("scope-name", "", "the scope as a person reads it (owner/name, a login); never what "+
		"identifies it")
	envName := fs.String("env", "", "the environment variable the value becomes")
	file := fs.String("file", "", "the path the value becomes: in the checkout (api/.env) or under ~/.billet/secrets/")
	confirm := fs.Bool("confirm", false, "confirm a path a tool executes or reads on entry (.envrc, a Makefile, a "+
		"hook directory)")
	source := fs.String("source", "", "a source of the same scope the value is read from (`source ls`); billet "+
		"holds the value when omitted")
	reference := fs.String("reference", "", "with --source, what the value is read from there: "+
		"op://<vault id>/<item id>/<field>, or op://<vault id>/<item id> for a document")
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	var repos repositoriesFlag
	fs.Var(&repos, "repo", "a repository an owner's secret reaches, <id>:<owner/name>; repeat it for each")

	if err := noArguments(fs, args, "billet workspaces secrets declare --scope S (--env NAME | --file PATH) ..."); err != nil {
		return err
	}

	scope, err := parseSecretScope(*scopeFlag)
	if err != nil {
		return err
	}

	// A REPOSITORY'S SECRET NAMES ITS REPOSITORY AS owner/name: every later proof
	// through the API resolves it by that name and compares GitHub's id with the scope.
	if scope.Kind == workspacesecret.ScopeRepository && !alloc.SecretRepositoryName(*scopeName) {
		return errors.New("a repository's secret needs --scope-name owner/name, the repository its id names, " +
			"written as GitHub writes it")
	}

	target, name := workspacesecret.TargetEnv, *envName
	if *file != "" {
		target, name = workspacesecret.TargetFile, *file
	}

	// A SOURCE IS NAMED BY ITS ID, held to that shape before the ledger is opened: what
	// was given may be a credential pasted in its place. A flag given empty is still
	// given, and never read as billet's own value.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	switch {
	case given["source"] != given["reference"] || (given["reference"] && *reference == ""):
		return errors.New("usage: billet workspaces secrets declare: --source and --reference come together, " +
			"the reference not empty")
	case given["source"] && !isSecretID(*source):
		return errors.New("usage: billet workspaces secrets declare: --source is a source's id, 32 lowercase " +
			"hexadecimal digits (`billet workspaces secrets source ls`)")
	}

	if (*envName == "") == (*file == "") {
		return errors.New("usage: billet workspaces secrets declare --scope S (--env NAME | --file PATH) [--source " +
			"ID --reference REF] [--repo ID:OWNER/NAME ...] [--confirm] [--by NAME]")
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	req := alloc.DeclareSecretRequest{
		Scope: scope, ScopeName: *scopeName, Target: target, Name: name, Confirmed: *confirm,
		Policy: alloc.PolicySelected, Repositories: repos, By: operatorName(*by),
	}

	if given["source"] {
		req.SourceID, req.Reference = *source, *reference

		s, err := app.DeclareSecretReference(ctx, a, req)
		if errors.Is(err, alloc.ErrSourceNotFound) {
			// WHATEVER SPELLING GAVE IT, the source's id is never quoted back, not even
			// to a caller that unwraps: the error keeps only what it is.
			return fmt.Errorf("no standing source has that id: %w", alloc.ErrSourceNotFound)
		}

		if err != nil {
			return withoutID(err, *source)
		}

		fmt.Fprintf(env.Stdout, "Declared %s %s at %s as secret %s, read from source %s, recorded as made by %s, "+
			"unproved by GitHub. It has no value until `billet workspaces secrets sync %s`.\n", s.Target, s.Name,
			s.Scope, s.ID, s.SourceID, s.DeclaredBy, s.SourceID)

		return nil
	}

	s, err := a.DeclareSecret(ctx, req)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Declared %s %s at %s as secret %s, recorded as made by %s, unproved by GitHub. It has "+
		"no value until `billet workspaces secrets set %s`.\n", s.Target, s.Name, s.Scope, s.ID, s.DeclaredBy, s.ID)

	return nil
}

func setSecret(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets set", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	fromFile := fs.String("from-file", "", "read the value from this regular file; standard input when omitted. "+
		"An environment variable's value loses one trailing newline; a file's is kept byte for byte")
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	id, err := oneSecretID(fs, args, "billet workspaces secrets set <id> [--from-file PATH] [--by NAME]")
	if err != nil {
		return err
	}

	raw, err := readSecretValue(env, *fromFile)
	if err != nil {
		return err
	}
	defer clear(raw)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	deployment, err := app.SealingDeployment(cfg)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	s, err := a.WorkspaceSecret(ctx, id)
	if err != nil {
		return err
	}

	value := workspacesecret.NewValue(valueFor(s.Target, raw))

	version, err := app.SealSecretValue(ctx, a, app.SealingRing(ctx, cfg, deployment, a), id, value,
		operatorName(*by))
	if errors.Is(err, alloc.ErrNoSealingKey) {
		return fmt.Errorf("%w; `billet sealing key init` makes the deployment's first", err)
	}

	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Sealed version %d of secret %s's value (%d bytes). A workspace receives it at its next "+
		"delivery; one already running keeps what it read.\n", version, id, value.Len())

	return nil
}

// maxSecretInput bounds what is read for a value: past the largest a target holds,
// so a value one byte past its bound is refused by the target's own rule.
const maxSecretInput = workspacesecret.MaxFileValue + 1

// valueFor is what a target receives of what was read: an environment variable's
// value without the one newline `echo` and an editor end a line with, since no
// environment value means it; a file's byte for byte.
func valueFor(target workspacesecret.TargetKind, raw []byte) []byte {
	if target != workspacesecret.TargetEnv {
		return raw
	}

	if b, ok := bytes.CutSuffix(raw, []byte("\r\n")); ok {
		return b
	}

	return bytes.TrimSuffix(raw, []byte("\n"))
}

// ErrTypedSecret is a value or a token on standard input when standard input is a
// terminal, where typing or pasting it would show it on the screen and in whatever
// records the session.
var ErrTypedSecret = errors.New("a value or a token is never typed at a terminal, where it would be shown: " +
	"give it in a file, or on standard input from a pipe")

// fedInput reports whether f is proved to be fed by something other than a person
// typing: a pipe, a socket or a regular file, by its own fstat. Anything else (a
// terminal, any other character device, a directory) and a failed fstat are refused:
// a terminal whose ioctl failed would otherwise show what is pasted at it.
func fedInput(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}

	t := fi.Mode().Type()

	return t == os.ModeNamedPipe || t == os.ModeSocket || fi.Mode().IsRegular()
}

// readSecretValue reads a value from a regular file, or from standard input when it
// is not a terminal, never from an argument. The caller clears what it answers.
//
// NOTHING GIVEN IS QUOTED BACK: a credential pasted where the file's name belongs
// would be the name, and every error opening or reading a file names it.
func readSecretValue(env cli.Env, path string) ([]byte, error) {
	r := env.Stdin

	if path != "" {
		f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
		if err != nil {
			return nil, fileError("the file given could not be opened as a regular file", err)
		}
		defer func() { _ = f.Close() }()

		r = f
	} else if f, ok := r.(*os.File); ok && !fedInput(f) {
		return nil, ErrTypedSecret
	}

	if r == nil {
		return nil, errors.New("no value: give it in a file, or on standard input")
	}

	b, err := io.ReadAll(io.LimitReader(r, maxSecretInput))
	if err != nil {
		clear(b)

		return nil, fileError("the value could not be read", err)
	}

	return b, nil
}

// fileError is words for a file that could not be opened or read, keeping only
// whether it was absent or refused: the error a file's operations answer carries
// its name, and the name may be a credential pasted in its place, so no part of it
// is kept, not even for a caller that unwraps.
func fileError(words string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s: %w", words, os.ErrNotExist)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%s: %w", words, os.ErrPermission)
	}

	return errors.New(words)
}

func removeSecret(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	id, err := oneSecretID(fs, args, "billet workspaces secrets remove <id> [--by NAME]")
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if err := a.RemoveSecret(ctx, id, operatorName(*by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Removed secret %s and erased its value from the ledger. A workspace already running "+
		"keeps what it read; no later delivery carries it.\n", id)

	return nil
}

func accessSecret(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets access", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	var repos repositoriesFlag
	fs.Var(&repos, "repo", "a repository an owner's secret reaches, <id>:<owner/name>; repeat it for each")

	id, err := oneSecretID(fs, args, "billet workspaces secrets access <id> --repo ID:OWNER/NAME ... [--by NAME]")
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	if err := a.SetSecretRepositories(ctx, id, alloc.PolicySelected, repos, operatorName(*by)); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Secret %s now reaches %d repositories.\n", id, len(repos))

	return nil
}

func auditSecrets(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces secrets audit", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	scopeFlag := fs.String("scope", "", "repository:<id> or owner:<organisation id>:<user id>; every scope when omitted")
	limit := fs.Int("limit", 100, "how many events, newest first")

	if err := noArguments(fs, args, "billet workspaces secrets audit [--scope S] [--limit N]"); err != nil {
		return err
	}

	if *limit <= 0 || *limit > secretsListLimit {
		return fmt.Errorf("--limit is 1 to %d", secretsListLimit)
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

	events, err := a.SecretEvents(ctx, scope, *limit)
	if err != nil {
		return err
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "AT\tKIND\tSCOPE\tNAME\tACTOR\tDETAIL")

	for i := range events {
		e := &events[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", e.At, e.Kind, dash(e.Scope), dash(e.Name), e.Actor, dash(e.Detail))
	}

	return w.Flush()
}

// quietParser parses a secrets command's flags quoting nothing it was given: a
// value written by mistake where an id or a flag belongs must not reach a terminal
// or a log, and the flag package prints an unknown flag's name, so it prints nothing
// here but the usage asked for.
func quietParser(fs *flag.FlagSet, usage string) func(args []string) error {
	out := fs.Output()
	fs.SetOutput(io.Discard)

	return func(args []string) error {
		err := fs.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			// THE FLAG PACKAGE'S OWN HEADER, which the CLI reference's test reads to
			// prove a documented command reached its own flag set.
			fs.SetOutput(out)
			fmt.Fprintf(out, "Usage of %s:\n  %s\n", fs.Name(), usage)
			fs.PrintDefaults()

			return err
		}

		if err != nil {
			return fmt.Errorf("usage: %s", usage)
		}

		return nil
	}
}

// noArguments parses a command that takes flags alone, quoting nothing it was given.
func noArguments(fs *flag.FlagSet, args []string, usage string) error {
	if err := quietParser(fs, usage)(args); err != nil {
		return err
	}

	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s (no arguments but its flags)", usage)
	}

	return nil
}

// withoutID is err with every occurrence of id in its words replaced, keeping what
// it wraps: an id is what the operator typed, and a credential typed where the id
// belongs must not come back in an error.
func withoutID(err error, id string) error {
	if err == nil || id == "" || !strings.Contains(err.Error(), id) {
		return err
	}

	return &unquoted{err: err, words: strings.ReplaceAll(err.Error(), id, "<id>")}
}

type unquoted struct {
	err   error
	words string
}

func (u *unquoted) Error() string { return u.words }

// Is answers for what the error wraps, which is not unwrapped: errors.As would
// otherwise reach an error still quoting what was typed.
func (u *unquoted) Is(target error) bool { return errors.Is(u.err, target) }

// oneSecretID is a command's one declaration id, before or among its flags.
func oneSecretID(fs *flag.FlagSet, args []string, usage string) (string, error) {
	var id string

	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}

	parse := quietParser(fs, usage)

	if err := parse(args); err != nil {
		return "", err
	}

	if id == "" && fs.NArg() > 0 {
		id = fs.Arg(0)

		if err := parse(fs.Args()[1:]); err != nil {
			return "", err
		}
	}

	if fs.NArg() > 0 {
		return "", fmt.Errorf("usage: %s (one id, and the value on standard input or in --from-file)", usage)
	}

	if !isSecretID(id) {
		return "", fmt.Errorf("usage: %s: a secret's id is 32 lowercase hexadecimal digits", usage)
	}

	return id, nil
}
