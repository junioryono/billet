package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// loadWorkspacesConfig is the first read of the config, a seam so a test can change
// the file between it and the plan's read, which the plan's own parse must catch.
var loadWorkspacesConfig = config.Load

// workspacesCreate is `billet github-app create --workspaces`, as its flags said.
type workspacesCreate struct {
	cfgPath   string
	target    string
	name      string
	keyPath   string
	noBrowser bool
	port      int
}

// WorkspacesBlock is a target's workspaces App identity, as `workspaces_app` takes it.
type WorkspacesBlock struct {
	Target         string
	AppID          int64
	ClientID       string
	InstallationID int64
	PrivateKeyPath string
}

// githubAppCreateWorkspaces creates a target's workspaces App by the manifest flow
// and records it under the target's block (ADR-017, #512).
//
// A SECOND APP FOR A TARGET THE CONFIG ALREADY DECLARES. Its scope is the target's,
// read from the config rather than from flags, so the App cannot be created for
// another owner than the runners it sits beside. Everything this can refuse is
// refused before github.Onboard, as the runner App's create does, because the App's
// private key is issued once.
func githubAppCreateWorkspaces(ctx context.Context, env cli.Env, o workspacesCreate) error {
	if o.cfgPath == "" {
		return errors.New("--workspaces needs --config: a workspaces App belongs to a target the config declares")
	}

	cfg, err := loadWorkspacesConfig(o.cfgPath)
	if err != nil {
		return fmt.Errorf("--workspaces needs a config that loads, with the target's runner App in it: %w", err)
	}

	target, ok := cfg.GitHubTarget(o.target)
	if !ok {
		return fmt.Errorf("%s declares no target %q to give a workspaces App", o.cfgPath, o.target)
	}

	switch {
	case cfg.Server != nil && cfg.Server.TokenBroker != nil:
		return fmt.Errorf("%s has server.token_broker, and a workspaces App's key is kept only in a file on "+
			"this host so far (%s)", o.cfgPath, config.WorkspacesAppKeyFollowUp)
	case cfg.Server != nil && cfg.Server.IdentityBackendKind() == config.IdentitySSM:
		return fmt.Errorf("%s keeps its keys in Parameter Store, and a workspaces App's key is kept only in a "+
			"file so far (%s)", o.cfgPath, config.WorkspacesAppKeyFollowUp)
	case target.WorkspacesApp != nil:
		return fmt.Errorf("%s already has a workspaces App (%d); remove its workspaces_app block first to "+
			"replace it", target.Where(), target.WorkspacesApp.AppID)
	}

	// THE SAME PREFLIGHT AS THE RUNNER APP'S: a symlink resolved, the directory
	// writable, the owner preserved. Its probe of the target's own identity changes
	// nothing that is kept.
	plan, err := planConfigEdit(o.cfgPath, GitHubBlock{Target: target.Name, Org: target.Org,
		Repository: target.Repository})
	if err != nil {
		return err
	}

	// ONE SNAPSHOT: the bytes the write will compare against are the ones the target
	// is decided from, so a block another run installed, or an owner changed, between
	// the load above and the plan's read is a refusal rather than an overwrite.
	planned, err := config.Parse(plan.path, plan.body)
	if err != nil {
		return fmt.Errorf("%s changed while it was read, and no longer loads: %w", plan.path, err)
	}

	if again, ok := planned.GitHubTarget(target.Name); !ok || again.WorkspacesApp != nil ||
		again.Org != target.Org || again.Repository != target.Repository || again.AppID != target.AppID {
		return fmt.Errorf("%s changed while it was read: its target %s is not the one this run decided on; "+
			"run it again", plan.path, target.Name)
	}

	// A PROBE'S APP IS NO RUNNER'S: one past every runner App the file names, since
	// config refuses a workspaces App that is any target's runner App.
	var probeApp int64

	for _, t := range planned.GitHubTargets() {
		probeApp = max(probeApp, t.AppID)
	}

	probeApp++

	if o.keyPath == "" {
		o.keyPath = filepath.Join(filepath.Dir(plan.path), workspacesKeyFile(target.Name))
	}

	// ABSOLUTE, because the service reads it from its own working directory, which
	// is not the operator's.
	if abs, err := filepath.Abs(o.keyPath); err == nil {
		o.keyPath = abs
	} else {
		return fmt.Errorf("--key-path %s: %w", o.keyPath, err)
	}

	// AND THE BLOCK ITSELF, rendered into this file and loaded back as billet loads
	// it, in both shapes the real write can take, before the App exists.
	for _, probe := range []WorkspacesBlock{
		{Target: target.Name, AppID: probeApp, ClientID: "probe", InstallationID: 1, PrivateKeyPath: o.keyPath},
		{Target: target.Name, AppID: probeApp, InstallationID: 1, PrivateKeyPath: o.keyPath},
	} {
		if _, err := renderWorkspacesApp(plan.body, probe); err != nil {
			return fmt.Errorf("%s cannot take the workspaces App: %w\n\nRefused now rather than after the App "+
				"exists: GitHub issues its private key exactly once", plan.path, err)
		}
	}

	keyFile, err := ReserveKeyFile(o.keyPath)
	if err != nil {
		return err
	}

	defer keyFile.Close()

	sayWorkspacesPermissions(env.Stdout, target)

	open := openBrowser
	if o.noBrowser {
		open = nil
	}

	keyWritten := false

	var created *github.App

	result, err := Onboard(ctx, github.OnboardOptions{
		Role:        github.RoleWorkspaces,
		Target:      app.GitHubTargetOf(target),
		Name:        o.name,
		Port:        o.port,
		OpenBrowser: open,
		Log:         func(format string, a ...any) { fmt.Fprintf(env.Stdout, format+"\n", a...) },
		OnAppCreated: func(app *github.App) error {
			created = app

			return WriteKeyAtomically(env, keyFile, o.keyPath, []byte(app.PEM), func() {
				keyWritten = true

				fmt.Fprintf(env.Stdout, "Saved the private key to %s\n", o.keyPath)
			})
		},
	})
	if err != nil {
		// THE APP EXISTS ONCE ITS CREDENTIALS DID, and what is known of it is said, so
		// the record survives what failed after: as the runner App's create does.
		if created != nil {
			fmt.Fprintf(env.Stderr, "\nThe workspaces App %d was created", created.ID)

			if keyWritten {
				fmt.Fprintf(env.Stderr, " and its key saved to %s", o.keyPath)
			}

			fmt.Fprintf(env.Stderr, ".\nFix the problem above, install it on %s, and add its workspaces_app "+
				"block under %s with the installation's id; then run `billet check`.\n", target.Path(), target.Where())
		}

		return err
	}

	block := WorkspacesBlock{Target: target.Name, AppID: result.App.ID, ClientID: result.App.ClientID,
		InstallationID: result.Installation.ID, PrivateKeyPath: o.keyPath}

	fmt.Fprintf(env.Stdout, "\nDone.\n\n  private key      %s\n", o.keyPath)

	// NOT FATAL, AND THE BLOCK IS PRINTED, when the write fails: the App exists and a
	// non-zero exit reads as "run it again", which would mint a second one. AGAINST
	// THE FILE AS IT WAS PLANNED: one another run or an operator changed meanwhile is
	// left as it is, never overwritten with an edit of what it used to say.
	if err := writeWorkspacesApp(env, plan.path, plan.body, block); err != nil {
		reportWorkspacesBlock(block, fmt.Sprintf("\ncould not update %s: %v\nThe App exists, so do not run this "+
			"command again, whatever the line above advises: add the block below to the file by hand.\n",
			plan.path, err), env.Stderr, env.Stdout)

		return nil
	}

	fmt.Fprintf(env.Stdout, "  config           %s (updated)\n\nThen run: billet check --config %s\n", plan.path,
		plan.path)

	return nil
}

// workspacesKeyFile is a target's workspaces App key's default name beside the
// config, never one an App key defaults to.
//
// A NAME OF ITS OWN, NOT app-private-key-*: a runner target named `workspaces`
// defaults to app-private-key-workspaces.pem, and the two keys would be one file.
func workspacesKeyFile(target string) string {
	if target == "" || target == config.DefaultTargetName {
		return "workspaces-app-private-key.pem"
	}

	return "workspaces-app-private-key-" + target + ".pem"
}

// sayWorkspacesPermissions discloses the workspaces set before anything is created.
func sayWorkspacesPermissions(w io.Writer, target config.GitHubTarget) {
	perms := github.WorkspacesPermissions()

	names := make([]string, 0, len(perms))
	for name := range perms {
		names = append(names, name)
	}

	sort.Strings(names)

	fmt.Fprintf(w, "billet requests exactly these permissions for %s's workspaces App:\n", target.Path())

	for _, name := range names {
		fmt.Fprintf(w, "  %-32s %s\n", name, perms[name])
	}

	fmt.Fprintf(w, "\nContents write lets a workspace push a branch, and it is the App's alone: the runner App\n"+
		"keeps no Contents permission. billet mints each workspace a token for its one repository,\n"+
		"for an hour, and only after GitHub says the workspace's owner may write to that repository.\n"+
		"Install it on the repositories workspaces may be made for, and no others.\n"+
		"GitHub allows one hour to finish; if it lapses, just run this again.\n\n")
}

// writeWorkspacesApp records the block in the config at path, in place, rendered
// from planned, the bytes the preflight read: ReplaceConfig refuses a file that no
// longer says them.
func writeWorkspacesApp(env cli.Env, path string, planned []byte, b WorkspacesBlock) error {
	rendered, err := renderWorkspacesApp(planned, b)
	if err != nil {
		return err
	}

	return ReplaceConfig(env, path, planned, rendered)
}

// renderWorkspacesApp sets a target's workspaces_app in a config's bytes, leaving
// everything else as it was, and proves the result loads with exactly that block.
func renderWorkspacesApp(raw []byte, b WorkspacesBlock) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the config is not a mapping")
	}

	root := doc.Content[0]

	var (
		gh  *yaml.Node
		err error
	)

	if b.Target == "" || b.Target == config.DefaultTargetName {
		gh, err = mappingFor(root, "github")
	} else {
		gh, err = targetEntryFor(root, b.Target)
	}

	if err != nil {
		return nil, err
	}

	ws, err := mappingFor(gh, "workspaces_app")
	if err != nil {
		return nil, err
	}

	SetScalar(ws, "app_id", strconv.FormatInt(b.AppID, 10))
	SetScalar(ws, "installation_id", strconv.FormatInt(b.InstallationID, 10))
	SetScalar(ws, "private_key_path", b.PrivateKeyPath)

	if b.ClientID != "" {
		SetScalar(ws, "client_id", b.ClientID)
	} else {
		RemoveScalar(ws, "client_id")
	}

	var out bytes.Buffer

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)

	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}

	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}

	// READ BACK AS BILLET READS IT, so a block that renders and does not load, or
	// loads as something else, is found here rather than at the next start.
	cfg, err := config.Parse("rendered config", out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("the config would not load with the workspaces App in it: %w", err)
	}

	t, ok := cfg.GitHubTarget(b.Target)
	if b.Target == "" {
		t, ok = cfg.GitHubTarget(config.DefaultTargetName)
	}

	if !ok || t.WorkspacesApp == nil || *t.WorkspacesApp != (config.WorkspacesAppConfig{AppID: b.AppID,
		ClientID: b.ClientID, InstallationID: b.InstallationID, PrivateKeyPath: b.PrivateKeyPath}) {
		return nil, errors.New("the workspaces App does not survive being written into this file")
	}

	return out.Bytes(), nil
}

// reportWorkspacesBlock writes why and the block to the first stream that takes them
// whole: the only record of an App that exists, so a stream that fails is not the end.
func reportWorkspacesBlock(b WorkspacesBlock, why string, streams ...io.Writer) {
	for _, w := range streams {
		if _, err := io.WriteString(w, why); err != nil {
			continue
		}

		if printWorkspacesBlock(w, b) == nil {
			return
		}
	}
}

// printWorkspacesBlock writes the block as YAML for an operator to paste, indented
// for where it goes: under `github:`, or inside the target's `targets:` entry.
func printWorkspacesBlock(w io.Writer, b WorkspacesBlock) error {
	where, indent := "Add this under github:", "  "
	if b.Target != "" && b.Target != config.DefaultTargetName {
		where, indent = "Add this inside the targets entry named "+b.Target+":", "    "
	}

	text := where + "\n\n" + indent + "workspaces_app:\n" + indent + "  app_id: " + strconv.FormatInt(b.AppID, 10) + "\n"

	if b.ClientID != "" {
		text += indent + "  client_id: " + strconv.Quote(b.ClientID) + "\n"
	}

	text += indent + "  installation_id: " + strconv.FormatInt(b.InstallationID, 10) + "\n" + indent +
		"  private_key_path: " + strconv.Quote(b.PrivateKeyPath) + "\n"

	_, err := io.WriteString(w, text)

	return err
}
