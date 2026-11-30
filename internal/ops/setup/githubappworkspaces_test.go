package setup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// stubWorkspacesOnboard is the manifest flow for a workspaces App: it holds the
// role and the target it was asked for, saves the key, and answers app 4242.
func stubWorkspacesOnboard(t *testing.T, wantOwner string) *int {
	t.Helper()

	calls := 0
	key := testKey(t)

	prev := Onboard
	t.Cleanup(func() { Onboard = prev })

	Onboard = func(_ context.Context, opts github.OnboardOptions) (*github.Onboarding, error) {
		calls++

		if opts.Role != github.RoleWorkspaces || opts.Actions != github.ActionsNone {
			t.Errorf("the flow was asked for role %d with actions %d, want the workspaces role and none",
				opts.Role, opts.Actions)
		}

		if opts.Target.Owner != wantOwner {
			t.Errorf("the flow was asked for %s, want the target's owner %s", opts.Target, wantOwner)
		}

		app := &github.App{ID: 4242, ClientID: "Iv1.ws", PEM: string(key)}
		if err := opts.OnAppCreated(app); err != nil {
			return nil, err
		}

		return &github.Onboarding{App: app, Installation: &github.Installation{ID: 8484}}, nil
	}

	return &calls
}

// workspacesFixture is a config that loads, with the runner App for acme and a
// targets entry for beta, and a comment that must survive the edit.
func workspacesFixture(t *testing.T, extra string) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "billet.yaml")

	body := "# operators' note: keep me\nserver:\n  listen: 127.0.0.1:7717\n  state_dir: " +
		filepath.Join(dir, "state") + "\n  max_vcpu: 8\n  max_memory: 32GiB\n" + extra +
		"github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n  private_key_path: " +
		filepath.Join(dir, "app.pem") + "\ntargets:\n  - name: beta\n    org: beta\n    app_id: 3\n" +
		"    installation_id: 4\n    private_key_path: " + filepath.Join(dir, "beta.pem") + "\n"

	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}

	return path
}

func runCreate(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := GitHubAppCreate(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }},
		append([]string{"--no-browser"}, args...))

	return out.String(), err
}

func TestAWorkspacesAppIsRecordedUnderItsTarget(t *testing.T) {
	for _, tc := range []struct{ target, owner, keyFile string }{
		{config.DefaultTargetName, "acme", "app-private-key-workspaces.pem"},
		{"beta", "beta", "app-private-key-workspaces-beta.pem"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			path := workspacesFixture(t, "")
			calls := stubWorkspacesOnboard(t, tc.owner)

			out, err := runCreate(t, "--workspaces", "--config", path, "--target", tc.target)
			if err != nil {
				t.Fatalf("create: %v\n%s", err, out)
			}

			if *calls != 1 {
				t.Errorf("the flow ran %d times", *calls)
			}

			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("the edited config does not load: %v", err)
			}

			target, _ := cfg.GitHubTarget(tc.target)
			keyPath := filepath.Join(filepath.Dir(path), tc.keyFile)

			if w := target.WorkspacesApp; w == nil || *w != (config.WorkspacesAppConfig{AppID: 4242, ClientID: "Iv1.ws",
				InstallationID: 8484, PrivateKeyPath: keyPath}) {
				t.Errorf("target %s's workspaces App is %+v", tc.target, target.WorkspacesApp)
			}

			if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the key at %s: %v, %v", keyPath, info, err)
			}

			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(body), "# operators' note: keep me") {
				t.Errorf("the edit lost the operator's comment:\n%s", body)
			}

			if !strings.Contains(out, "contents") || !strings.Contains(out, "pull_requests") {
				t.Errorf("the permissions were not disclosed before the flow:\n%s", out)
			}
		})
	}
}

// EVERYTHING IT CAN REFUSE IS REFUSED BEFORE THE APP EXISTS.
func TestAWorkspacesCreateRefusesBeforeTheAppExists(t *testing.T) {
	ssm := "  identity_dir: /tmp/billet-ssm-id\n  identity:\n    backend: aws-ssm\n" +
		"    aws_ssm:\n      region: us-west-2\n      prefix: /billet/prod\n"

	for _, tc := range []struct {
		name string
		cfg  func(t *testing.T) string
		args []string
		want string
	}{
		{"no config", func(*testing.T) string { return "" }, nil, "needs --config"},
		{"an unknown target", func(t *testing.T) string { return workspacesFixture(t, "") },
			[]string{"--target", "gamma"}, "declares no target \"gamma\""},
		{"a scope flag", func(t *testing.T) string { return workspacesFixture(t, "") },
			[]string{"--org", "other"}, "--org does not go with --workspaces"},
		{"an actions flag", func(t *testing.T) string { return workspacesFixture(t, "") },
			[]string{"--actions-write"}, "--actions-write does not go with --workspaces"},
		{"one already there", func(t *testing.T) string {
			path := workspacesFixture(t, "")
			body, _ := os.ReadFile(path)
			edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n  workspaces_app:\n"+
				"    app_id: 9\n    installation_id: 10\n    private_key_path: /etc/billet/ws.pem\n", 1)
			if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}, nil, "already has a workspaces App"},
		{"the runner App's own key path", func(t *testing.T) string { return workspacesFixture(t, "") },
			[]string{"--key-path", "APPKEY"}, "cannot take the workspaces App"},
		{"keys in Parameter Store", func(t *testing.T) string {
			path := workspacesFixture(t, ssm)
			body, _ := os.ReadFile(path)
			// THE STORE REFUSES A KEY PATH, so the fixture's paths go.
			lines := strings.Split(string(body), "\n")
			kept := lines[:0]
			for _, l := range lines {
				if !strings.Contains(l, "private_key_path") && !strings.Contains(l, "state_dir") {
					kept = append(kept, l)
				}
			}
			if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}, nil, "keeps its keys in Parameter Store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := stubWorkspacesOnboard(t, "acme")

			path := tc.cfg(t)
			args := []string{"--workspaces"}

			if path != "" {
				args = append(args, "--config", path)
			}

			for _, a := range tc.args {
				args = append(args, strings.ReplaceAll(a, "APPKEY", filepath.Join(filepath.Dir(path), "app.pem")))
			}

			out, err := runCreate(t, args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("create = %v, want it to say %q\n%s", err, tc.want, out)
			}

			if *calls != 0 {
				t.Errorf("the App was created (%d flows) before the refusal", *calls)
			}
		})
	}
}
