package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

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

	cfg, err := config.Load(o.cfgPath)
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

	if o.keyPath == "" {
		o.keyPath = filepath.Join(filepath.Dir(plan.path), workspacesKeyFile(target.Name))
	}

	// AND THE BLOCK ITSELF, rendered into this file and loaded back as billet loads
	// it, in both shapes the real write can take, before the App exists.
	for _, probe := range []WorkspacesBlock{
		{Target: target.Name, AppID: target.AppID + 1, ClientID: "probe", InstallationID: 1, PrivateKeyPath: o.keyPath},
		{Target: target.Name, AppID: target.AppID + 1, InstallationID: 1, PrivateKeyPath: o.keyPath},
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

	result, err := Onboard(ctx, github.OnboardOptions{
		Role:        github.RoleWorkspaces,
		Target:      app.GitHubTargetOf(target),
		Name:        o.name,
		Port:        o.port,
		OpenBrowser: open,
		Log:         func(format string, a ...any) { fmt.Fprintf(env.Stdout, format+"\n", a...) },
		OnAppCreated: func(created *github.App) error {
			return WriteKeyAtomically(env, keyFile, o.keyPath, []byte(created.PEM), func() {
				keyWritten = true

				fmt.Fprintf(env.Stdout, "Saved the private key to %s\n", o.keyPath)
			})
		},
	})
	if err != nil {
		if keyWritten {
			fmt.Fprintf(env.Stderr, "\nThe workspaces App was created and its key saved to %s.\nFix the problem "+
				"above, then install it on %s and run `billet check`.\n", o.keyPath, target.Path())
		}

		return err
	}

	block := WorkspacesBlock{Target: target.Name, AppID: result.App.ID, ClientID: result.App.ClientID,
		InstallationID: result.Installation.ID, PrivateKeyPath: o.keyPath}

	fmt.Fprintf(env.Stdout, "\nDone.\n\n  private key      %s\n", o.keyPath)

	// NOT FATAL, AND THE BLOCK IS PRINTED, when the write fails: the App exists and a
	// non-zero exit reads as "run it again", which would mint a second one.
	if err := writeWorkspacesApp(env, plan.path, block); err != nil {
		fmt.Fprintf(env.Stderr, "\ncould not update %s: %v\nAdd this under %s:\n\n", plan.path, err, target.Where())
		printWorkspacesBlock(env.Stderr, block)

		return nil
	}

	fmt.Fprintf(env.Stdout, "  config           %s (updated)\n\nThen run: billet check --config %s\n", plan.path,
		plan.path)

	return nil
}

// workspacesKeyFile is a target's workspaces App key's default name beside the
// config, never one an App key defaults to.
func workspacesKeyFile(target string) string {
	if target == "" || target == config.DefaultTargetName {
		return "app-private-key-workspaces.pem"
	}

	return "app-private-key-workspaces-" + target + ".pem"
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

// writeWorkspacesApp records the block in the config at path, in place.
func writeWorkspacesApp(env cli.Env, path string, b WorkspacesBlock) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	rendered, err := renderWorkspacesApp(raw, b)
	if err != nil {
		return err
	}

	return ReplaceConfig(env, path, raw, rendered)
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

// printWorkspacesBlock writes the block as YAML, for an operator to paste.
func printWorkspacesBlock(w io.Writer, b WorkspacesBlock) {
	fmt.Fprintf(w, "  workspaces_app:\n    app_id: %d\n", b.AppID)

	if b.ClientID != "" {
		fmt.Fprintf(w, "    client_id: %s\n", strconv.Quote(b.ClientID))
	}

	fmt.Fprintf(w, "    installation_id: %d\n    private_key_path: %s\n", b.InstallationID,
		strconv.Quote(b.PrivateKeyPath))
}
