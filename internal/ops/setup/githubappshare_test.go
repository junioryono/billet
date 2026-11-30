package setup

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// shareFixture is a config whose github block holds an App for acme/widgets,
// installed as installation 99, and the key it names.
type shareFixture struct {
	dir, cfgPath, keyPath string
}

func newShareFixture(t *testing.T, extra string) shareFixture {
	t.Helper()

	dir := t.TempDir()
	f := shareFixture{dir: dir, cfgPath: filepath.Join(dir, "billet.yaml"), keyPath: filepath.Join(dir, "app.pem")}

	if err := os.WriteFile(f.keyPath, testKey(t), 0o600); err != nil {
		t.Fatalf("write the key: %v", err)
	}

	body := `server:
  listen: 127.0.0.1:7717
  state_dir: ` + filepath.Join(dir, "state") + `
  max_vcpu: 4
  max_memory: 8GiB
release: {automatic: false}
github:
  repository: acme/widgets
  app_id: 4242
  installation_id: 99
  private_key_path: ` + f.keyPath + `
tiers:
  - label: plain
    target: default
    provider: docker
    trust: untrusted
    vcpu: 2
    memory: 4GiB
    disk: 20GiB
    image: ghcr.io/actions/actions-runner:latest
    command: ["./run.sh"]
` + extra

	if err := os.WriteFile(f.cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	if _, err := config.Load(f.cfgPath); err != nil {
		t.Fatalf("the fixture does not load: %v", err)
	}

	return f
}

// installations is a fake GitHub answering the App's installation on each
// repository: a 404 for the first misses asks of a repository, then its id.
type installations struct {
	mu     sync.Mutex
	ids    map[string]int64
	misses map[string]int
	asked  map[string]int
}

func serveInstallations(t *testing.T, ids map[string]int64, misses map[string]int) *installations {
	t.Helper()

	inst := &installations{ids: ids, misses: misses, asked: map[string]int{}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repository, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/installation")
		if !ok || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)

			return
		}

		inst.mu.Lock()
		inst.asked[repository]++
		id, known := inst.ids[repository]
		missed := inst.asked[repository] <= inst.misses[repository]
		inst.mu.Unlock()

		if !known || missed {
			http.NotFound(w, r)

			return
		}

		_, _ = fmt.Fprintf(w, `{"id": %d, "account": {"login": "acme", "type": "User"},
			"permissions": {"metadata": "read", "administration": "write", "actions": "read"}}`, id)
	}))
	t.Cleanup(srv.Close)

	prevBase, prevPoll := app.GitHubAPIBase, shareInstallPoll
	app.GitHubAPIBase, shareInstallPoll = srv.URL, time.Millisecond

	t.Cleanup(func() { app.GitHubAPIBase, shareInstallPoll = prevBase, prevPoll })

	return inst
}

func (i *installations) askedOf(repository string) int {
	i.mu.Lock()
	defer i.mu.Unlock()

	return i.asked[repository]
}

func shareEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(""), Getenv: os.Getenv}, &out
}

// pemFiles lists the key files in a directory, so a test can prove the share
// path reserved none.
func pemFiles(t *testing.T, dir string) []string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, "*.pem*"))
	if err != nil {
		t.Fatal(err)
	}

	return matches
}

// A FURTHER REPOSITORY OF THE SAME OWNER IS SERVED BY THE APP THE CONFIG HOLDS:
// no App is created, no key file reserved, and the entry names the App, which the
// config then resolves for it.
func TestCreateSharesTheOwnersAppForAFurtherRepository(t *testing.T) {
	for name, misses := range map[string]int{
		"already in the installation": 0,
		"added while billet waits":    2,
	} {
		t.Run(name, func(t *testing.T) {
			f := newShareFixture(t, "")
			inst := serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/gadgets": 99},
				map[string]int{"acme/gadgets": misses})
			onboarded := stubOnboard(t, testKey(t), errors.New("the share path created an App"))
			env, out := shareEnv()

			if err := GitHubAppCreate(t.Context(), env, []string{"--config", f.cfgPath, "--repository",
				"acme/gadgets", "--target", "gadgets", "--no-browser"}); err != nil {
				t.Fatalf("github-app create: %v\n%s", err, out)
			}

			if *onboarded != 0 {
				t.Error("an App was created for a repository the config's App could serve")
			}

			if got := pemFiles(t, f.dir); len(got) != 1 || got[0] != f.keyPath {
				t.Errorf("the key files are %v, want only the holder's", got)
			}

			if got := inst.askedOf("acme/gadgets"); got != misses+1 {
				t.Errorf("GitHub was asked about acme/gadgets %d times, want %d", got, misses+1)
			}

			if misses > 0 && !strings.Contains(out.String(), "/settings/installations/99") {
				t.Errorf("the operator was not sent to the installation's page:\n%s", out)
			}

			body, err := os.ReadFile(f.cfgPath)
			if err != nil {
				t.Fatal(err)
			}

			// The tier needs a target once there are two, which an operator adds
			// with the tier that runs the new repository's jobs.
			loadable := strings.Replace(string(body), "  - label: plain\n    target: default\n",
				"  - label: plain\n    target: gadgets\n", 1)

			if loadable == string(body) {
				t.Fatalf("the written config's tier changed shape:\n%s", body)
			}

			if err := os.WriteFile(f.cfgPath, []byte(loadable), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg, err := config.Load(f.cfgPath)
			if err != nil {
				t.Fatalf("the written config does not load: %v\n%s", err, body)
			}

			sharer, ok := cfg.GitHubTarget("gadgets")
			if !ok || sharer.AppHolder != config.DefaultTargetName || sharer.InstallationID != 99 ||
				sharer.Repository != "acme/gadgets" {
				t.Errorf("the written entry resolves as %+v, want acme/gadgets on the github block's App", sharer)
			}
		})
	}
}

// What GitHub says decides: a repository in another installation, or an
// installation that never reports it, leaves the config as it was.
func TestASharedRepositoryOutsideTheAppsInstallationIsRefused(t *testing.T) {
	f := newShareFixture(t, "")
	serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/gadgets": 100}, nil)
	stubOnboard(t, testKey(t), errors.New("the share path created an App"))
	env, out := shareEnv()

	before, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	err = GitHubAppCreate(t.Context(), env, []string{"--config", f.cfgPath, "--repository", "acme/gadgets",
		"--target", "gadgets", "--no-browser"})
	if err == nil || !strings.Contains(err.Error(), "through installation 100") {
		t.Fatalf("github-app create: %v, want the other installation named\n%s", err, out)
	}

	after, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(before, after) {
		t.Errorf("the config changed on a refused share:\n%s", after)
	}
}

// Which App to share is the operator's to say when the config holds several
// for the owner, and the flags that shape a NEW App say nothing on a share.
func TestTheAppToShareIsNamedWhenThereAreSeveral(t *testing.T) {
	const tools = "targets:\n  - name: tools\n    repository: acme/tools\n    app_id: 777\n    installation_id: 88\n" +
		"    private_key_path: "

	fixture := func(t *testing.T) shareFixture {
		t.Helper()

		f := newShareFixture(t, "")

		body, err := os.ReadFile(f.cfgPath)
		if err != nil {
			t.Fatal(err)
		}

		toolsKey := filepath.Join(f.dir, "app-tools.pem")
		if err := os.WriteFile(toolsKey, testKey(t), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(f.cfgPath, append(body, []byte(tools+toolsKey+"\n")...), 0o600); err != nil {
			t.Fatal(err)
		}

		return f
	}

	for name, tc := range map[string]struct {
		args   []string
		refuse string
		holder string
	}{
		"two candidates and no choice": {refuse: "holds 2 Apps for repositories of acme (default, tools)"},
		"--app names one":              {args: []string{"--app", "tools"}, holder: "tools"},
		"--app names no candidate":     {args: []string{"--app", "nobody"}, refuse: "--app nobody names no target"},
		"--key-path on a share": {args: []string{"--app", "tools", "--key-path", "/tmp/x.pem"},
			refuse: "--key-path shape a new App"},
		"--actions-write on a share": {args: []string{"--app", "tools", "--actions-write"},
			refuse: "--actions-write shape a new App"},
		"--app with --new-app": {args: []string{"--app", "tools", "--new-app"}, refuse: "pass one"},
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t)
			serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/tools": 88, "acme/gadgets": 88}, nil)
			onboarded := stubOnboard(t, testKey(t), errors.New("the share path created an App"))
			env, out := shareEnv()

			args := append([]string{"--config", f.cfgPath, "--repository", "acme/gadgets", "--target",
				"gadgets", "--no-browser"}, tc.args...)

			err := GitHubAppCreate(t.Context(), env, args)

			if *onboarded != 0 {
				t.Error("an App was created")
			}

			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
					t.Fatalf("github-app create: %v, want %q\n%s", err, tc.refuse, out)
				}

				return
			}

			if err != nil {
				t.Fatalf("github-app create: %v\n%s", err, out)
			}

			body, err := os.ReadFile(f.cfgPath)
			if err != nil {
				t.Fatal(err)
			}

			got, _, ok := existingIdentity(body, "gadgets")
			if !ok || got.App != tc.holder || got.AppID != 0 {
				t.Errorf("the entry written is %+v, want app %s and no identity of its own", got, tc.holder)
			}
		})
	}
}

// --new-app, another owner, an organization and an entry holding its own App are
// not shared: the first three create an App as before, the last is refused
// before anything is spent.
func TestCreateSharesOnlyWhereItShould(t *testing.T) {
	for name, tc := range map[string]struct {
		extra   string
		args    []string
		created bool
		refuse  string
	}{
		"--new-app": {
			args: []string{"--repository", "acme/gadgets", "--target", "gadgets", "--new-app"}, created: true,
		},
		"another owner": {
			args: []string{"--repository", "someone/gadgets", "--target", "gadgets"}, created: true,
		},
		"the github block": {
			args: []string{"--repository", "acme/gadgets"}, created: true,
		},
		"--app on the github block": {
			args: []string{"--repository", "acme/gadgets", "--app", "default"}, refuse: "the github block",
		},
		"--app on an organization": {
			args: []string{"--org", "acme", "--target", "org", "--app", "default"}, refuse: "organization target",
		},
		"an entry with an App of its own": {
			extra: "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app_id: 5\n" +
				"    installation_id: 6\n    private_key_path: /etc/billet/app-gadgets.pem\n",
			args:   []string{"--repository", "acme/gadgets", "--target", "gadgets"},
			refuse: "already holds App 5 of its own",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShareFixture(t, "")
			if tc.extra != "" {
				body, err := os.ReadFile(f.cfgPath)
				if err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(f.cfgPath, append(body, []byte(tc.extra)...), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			inst := serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/gadgets": 99}, nil)
			stop := errors.New("onboarding stopped by the test")
			onboarded := stubOnboard(t, testKey(t), stop)
			env, out := shareEnv()

			args := append([]string{"--config", f.cfgPath, "--no-browser", "--key-path",
				filepath.Join(f.dir, "new.pem")}, tc.args...)
			if tc.refuse != "" {
				args = append([]string{"--config", f.cfgPath, "--no-browser"}, tc.args...)
			}

			err := GitHubAppCreate(t.Context(), env, args)

			if tc.created {
				if *onboarded != 1 || !errors.Is(err, stop) {
					t.Errorf("onboarded %d times with %v, want a new App created\n%s", *onboarded, err, out)
				}

				if got := inst.askedOf("acme/gadgets"); got != 0 {
					t.Errorf("a run creating an App asked GitHub about a shared installation %d times", got)
				}

				return
			}

			if *onboarded != 0 || err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Errorf("onboarded %d times with %v, want %q refused before anything\n%s", *onboarded, err,
					tc.refuse, out)
			}
		})
	}
}

// A TARGET SHARING AN APP HOLDS NO KEY OF ITS OWN to publish, and store-key says
// whose it is rather than writing the holder's parameter under its name.
func TestStoreKeyRefusesATargetSharingAnApp(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "billet.yaml")

	if err := os.WriteFile(cfgPath, []byte(`server:
  listen: 127.0.0.1:7717
  state_dir: `+filepath.Join(dir, "state")+`
  max_vcpu: 4
  max_memory: 8GiB
  identity:
    backend: aws-ssm
    aws_ssm:
      region: us-east-1
      prefix: /billet/test
release: {automatic: false}
github:
  repository: acme/widgets
  app_id: 4242
  installation_id: 99
targets:
  - name: gadgets
    repository: acme/gadgets
    app: default
`), 0o600); err != nil {
		t.Fatal(err)
	}

	env, out := shareEnv()

	err := githubAppStoreKey(t.Context(), env, []string{"--config", cfgPath, "--target", "gadgets", "--from",
		filepath.Join(dir, "unread.pem")})
	if err == nil || !strings.Contains(err.Error(), "publish that App's key with --target default") {
		t.Errorf("store-key: %v, want the holder named\n%s", err, out)
	}
}
