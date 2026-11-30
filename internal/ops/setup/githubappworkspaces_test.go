package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// workspacesOnboard is the manifest flow for a workspaces App as a test scripts it.
type workspacesOnboard struct {
	calls int
	// seen is what the command had printed when the flow was entered.
	seen string
	// during runs inside the flow, after the App's credentials exist.
	during func()
	// fail ends the flow with an error after the key was saved.
	fail error
}

// stubWorkspacesOnboard is the manifest flow: it holds the role and the target it
// was asked for, saves the key, and answers app 4242.
func stubWorkspacesOnboard(t *testing.T, wantOwner string, out *bytes.Buffer) *workspacesOnboard {
	t.Helper()

	s := &workspacesOnboard{}
	key := testKey(t)

	prev := Onboard
	t.Cleanup(func() { Onboard = prev })

	Onboard = func(_ context.Context, opts github.OnboardOptions) (*github.Onboarding, error) {
		s.calls++
		s.seen = out.String()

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

		if s.during != nil {
			s.during()
		}

		if s.fail != nil {
			return nil, s.fail
		}

		return &github.Onboarding{App: app, Installation: &github.Installation{ID: 8484}}, nil
	}

	return s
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

func runCreate(t *testing.T, out *bytes.Buffer, args ...string) error {
	t.Helper()

	return GitHubAppCreate(t.Context(), cli.Env{Stdout: out, Stderr: out, Getenv: func(string) string { return "" }},
		append([]string{"--no-browser"}, args...))
}

func TestAWorkspacesAppIsRecordedUnderItsTarget(t *testing.T) {
	for _, tc := range []struct{ target, owner, keyFile string }{
		{config.DefaultTargetName, "acme", "workspaces-app-private-key.pem"},
		{"beta", "beta", "workspaces-app-private-key-beta.pem"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			path := workspacesFixture(t, "")

			var out bytes.Buffer

			flow := stubWorkspacesOnboard(t, tc.owner, &out)

			if err := runCreate(t, &out, "--workspaces", "--config", path, "--target", tc.target); err != nil {
				t.Fatalf("create: %v\n%s", err, out.String())
			}

			if flow.calls != 1 {
				t.Errorf("the flow ran %d times", flow.calls)
			}

			// DISCLOSED BEFORE THE FLOW, not after it.
			if !strings.Contains(flow.seen, "contents") || !strings.Contains(flow.seen, "pull_requests") {
				t.Errorf("the permissions were not disclosed before the flow:\n%s", flow.seen)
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
		})
	}
}

// A CONFIG CHANGED WHILE THE BROWSER WAS OPEN IS LEFT AS IT IS: the App exists, so
// the run exits 0 and prints the block where it goes, never an edit of what the
// file used to say.
func TestAConfigChangedDuringTheFlowIsNotOverwritten(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)
	flow.during = func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := f.WriteString("# another run's edit\n"); err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if err := runCreate(t, &out, "--workspaces", "--config", path, "--target", "beta"); err != nil {
		t.Fatalf("a run whose config write failed exited with %v, which reads as \"run it again\"", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "workspaces_app") || !strings.Contains(string(body), "# another run's edit") {
		t.Errorf("the changed config was overwritten:\n%s", body)
	}

	want := "Add this inside the targets entry named beta:\n\n    workspaces_app:\n      app_id: 4242\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("the block was not printed where it goes; want %q in:\n%s", want, out.String())
	}
}

// A BLOCK INSTALLED BETWEEN THE FIRST READ AND THE PLAN'S IS SEEN BEFORE THE APP
// EXISTS: the plan's own bytes decide, so no second App is made for a target another
// run has just given one.
func TestABlockInstalledBeforeThePlanIsSeenBeforeTheFlow(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)

	prev := loadWorkspacesConfig
	t.Cleanup(func() { loadWorkspacesConfig = prev })

	loadWorkspacesConfig = func(p string) (*config.Config, error) {
		cfg, err := prev(p)

		body := strings.Replace(string(mustRead(t, p)), "    installation_id: 4\n",
			"    installation_id: 4\n    workspaces_app:\n      app_id: 77\n      installation_id: 78\n"+
				"      private_key_path: "+filepath.Join(filepath.Dir(p), "other.pem")+"\n", 1)
		if werr := os.WriteFile(p, []byte(body), 0o640); werr != nil {
			t.Fatal(werr)
		}

		return cfg, err
	}

	err := runCreate(t, &out, "--workspaces", "--config", path, "--target", "beta")
	if err == nil || !strings.Contains(err.Error(), "changed while it was read") {
		t.Errorf("a block installed between the reads: %v", err)
	}

	if flow.calls != 0 {
		t.Errorf("the App was created (%d flows) over a block another run installed", flow.calls)
	}
}

// THE RECOVERY BLOCK SURVIVES A STREAM THAT FAILS: written whole to stdout when
// stderr takes nothing, with every field of the App, indented for its targets entry.
func TestTheRecoveryBlockFallsBackToStdout(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "beta", &out)
	flow.during = func() {
		if err := os.WriteFile(path, append(mustRead(t, path), "# changed\n"...), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	env := cli.Env{Stdout: &out, Stderr: failingWriter{}, Getenv: func(string) string { return "" }}
	if err := GitHubAppCreate(t.Context(), env, []string{"--no-browser", "--workspaces", "--config", path,
		"--target", "beta"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	keyPath := filepath.Join(filepath.Dir(path), "workspaces-app-private-key-beta.pem")
	want := "    workspaces_app:\n      app_id: 4242\n      client_id: \"Iv1.ws\"\n      installation_id: 8484\n" +
		"      private_key_path: \"" + keyPath + "\"\n"

	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "do not run this command again") {
		t.Errorf("stdout does not carry the whole block; want %q in:\n%s", want, out.String())
	}
}

// ADJACENT RUNNER APPS DO NOT BLOCK THE PREFLIGHT: its probe is no runner's App.
func TestAdjacentRunnerAppsDoNotBlockTheProbe(t *testing.T) {
	path := workspacesFixture(t, "")
	if err := os.WriteFile(path, []byte(strings.Replace(string(mustRead(t, path)), "    app_id: 3\n",
		"    app_id: 2\n", 1)), 0o640); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)

	if err := runCreate(t, &out, "--workspaces", "--config", path); err != nil {
		t.Errorf("a target whose App id is one below another's: %v\n%s", err, out.String())
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// failingWriter takes nothing.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("this stream takes nothing") }

// A FAILURE AFTER THE APP EXISTS NAMES IT, so the record of it survives.
func TestAFailureAfterTheAppExistsNamesIt(t *testing.T) {
	path := workspacesFixture(t, "")

	var out bytes.Buffer

	flow := stubWorkspacesOnboard(t, "acme", &out)
	flow.fail = errors.New("the installation never arrived")

	err := runCreate(t, &out, "--workspaces", "--config", path)
	if err == nil {
		t.Fatal("the installation's failure was not returned")
	}

	if !strings.Contains(out.String(), "The workspaces App 4242 was created and its key saved to") {
		t.Errorf("the failure does not name the App that exists:\n%s", out.String())
	}
}

// A RELATIVE --config STILL RECORDS AN ABSOLUTE KEY PATH: the service reads it from
// its own working directory.
func TestTheKeyPathRecordedIsAbsolute(t *testing.T) {
	path := workspacesFixture(t, "")
	t.Chdir(filepath.Dir(path))

	var out bytes.Buffer

	stubWorkspacesOnboard(t, "acme", &out)

	if err := runCreate(t, &out, "--workspaces", "--config", "billet.yaml"); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if w := cfg.GitHub.WorkspacesApp; w == nil || !filepath.IsAbs(w.PrivateKeyPath) {
		t.Errorf("the recorded key path is not absolute: %+v", w)
	}
}

// plainFixture is workspacesFixture with nothing added.
func plainFixture(t *testing.T) string {
	t.Helper()

	return workspacesFixture(t, "")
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
		{"an unknown target", plainFixture,
			[]string{"--target", "gamma"}, "declares no target \"gamma\""},
		{"a scope flag", plainFixture,
			[]string{"--org", "other"}, "--org does not go with --workspaces"},
		{"an actions flag", plainFixture,
			[]string{"--actions-write"}, "--actions-write does not go with --workspaces"},
		{"a shared runner App", plainFixture,
			[]string{"--app", "default"}, "--app does not go with --workspaces"},
		{"a new runner App", plainFixture,
			[]string{"--new-app"}, "--new-app does not go with --workspaces"},
		{"one already there", func(t *testing.T) string {
			t.Helper()

			path := workspacesFixture(t, "")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "  installation_id: 2\n", "  installation_id: 2\n  workspaces_app:\n"+
				"    app_id: 9\n    installation_id: 10\n    private_key_path: /etc/billet/ws.pem\n", 1)
			if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
				t.Fatal(err)
			}

			return path
		}, nil, "already has a workspaces App"},
		{"the runner App's own key path", plainFixture,
			[]string{"--key-path", "APPKEY"}, "cannot take the workspaces App"},
		{"keys in Parameter Store", func(t *testing.T) string {
			t.Helper()

			path := workspacesFixture(t, ssm)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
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
			var out bytes.Buffer

			flow := stubWorkspacesOnboard(t, "acme", &out)

			path := tc.cfg(t)
			args := []string{"--workspaces"}

			if path != "" {
				args = append(args, "--config", path)
			}

			for _, a := range tc.args {
				args = append(args, strings.ReplaceAll(a, "APPKEY", filepath.Join(filepath.Dir(path), "app.pem")))
			}

			err := runCreate(t, &out, args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("create = %v, want it to say %q\n%s", err, tc.want, out.String())
			}

			if flow.calls != 0 {
				t.Errorf("the App was created (%d flows) before the refusal", flow.calls)
			}
		})
	}
}
