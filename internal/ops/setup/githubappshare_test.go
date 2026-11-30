package setup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// shareFixture is a config whose github block holds an App for acme/widgets,
// installed as installation 99, and the key it names.
type shareFixture struct {
	dir, cfgPath, keyPath string
}

func newShareFixture(t *testing.T) shareFixture {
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
    provider: docker
    trust: untrusted
    vcpu: 2
    memory: 4GiB
    disk: 20GiB
    image: ghcr.io/actions/actions-runner:latest
    command: ["./run.sh"]
`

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
	// issuers is the App each repository was asked about as, from the JWT's iss.
	issuers map[string][]string
	// answers replaces a repository's whole answer, for a case about its content.
	answers map[string]string
}

func serveInstallations(t *testing.T, ids map[string]int64, misses map[string]int) *installations {
	t.Helper()

	inst := &installations{ids: ids, misses: misses, asked: map[string]int{}, issuers: map[string][]string{},
		answers: map[string]string{}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repository, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/installation")
		if !ok || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)

			return
		}

		inst.mu.Lock()
		inst.asked[repository]++
		inst.issuers[repository] = append(inst.issuers[repository], jwtIssuer(t, r.Header.Get("Authorization")))
		id, known := inst.ids[repository]
		missed := inst.asked[repository] <= inst.misses[repository]
		answer, replaced := inst.answers[repository]
		inst.mu.Unlock()

		if !known || missed {
			http.NotFound(w, r)

			return
		}

		if replaced {
			_, _ = fmt.Fprint(w, answer)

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

func (i *installations) issuersOf(repository string) []string {
	i.mu.Lock()
	defer i.mu.Unlock()

	return slices.Clone(i.issuers[repository])
}

// answer replaces a repository's whole answer.
func (i *installations) answer(repository, body string) {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.answers[repository] = body
}

// jwtIssuer is the `iss` of the App JWT a bearer header carries, read without
// verifying it: the fake proves which App billet asked as, not GitHub's auth.
func jwtIssuer(t *testing.T, authorization string) string {
	t.Helper()

	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		t.Errorf("a request carried no App JWT: %q", authorization)

		return ""
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Errorf("decode the JWT's claims: %v", err)

		return ""
	}

	var claims struct {
		Issuer any `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Errorf("parse the JWT's claims: %v", err)
	}

	return fmt.Sprint(claims.Issuer)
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
			f := newShareFixture(t)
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

			// AS THE HOLDER'S APP: every read of the new repository's installation is
			// signed with the holder's app_id.
			for _, issuer := range inst.issuersOf("acme/gadgets") {
				if issuer != "4242" {
					t.Errorf("acme/gadgets was asked about as App %s, want the holder's, 4242", issuer)
				}
			}

			if misses > 0 && !strings.Contains(out.String(), "/settings/installations/99") {
				t.Errorf("the operator was not sent to the installation's page:\n%s", out)
			}

			body, err := os.ReadFile(f.cfgPath)
			if err != nil {
				t.Fatal(err)
			}

			// AS WRITTEN: the tier that named no target belonged to the only one, and
			// is written naming it, so the second target leaves the file loadable.
			cfg, err := config.Load(f.cfgPath)
			if err != nil {
				t.Fatalf("the written config does not load: %v\n%s", err, body)
			}

			if tier, ok := cfg.TierByLabel("plain"); !ok || tier.Target != config.DefaultTargetName {
				t.Errorf("the existing tier now belongs to %+v, want the target it had", tier)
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
	for name, tc := range map[string]struct {
		answer string
		refuse string
	}{
		"another installation": {
			answer: `{"id": 100, "permissions": {"metadata": "read", "administration": "write"}}`,
			refuse: "through installation 100",
		},
		"a suspended installation": {
			answer: `{"id": 99, "suspended_at": "2026-11-30T00:00:00Z",
				"permissions": {"metadata": "read", "administration": "write"}}`,
			refuse: "SUSPENDED",
		},
		"a permission billet never asked for": {
			answer: `{"id": 99, "permissions": {"metadata": "read", "administration": "write",
				"contents": "read"}}`,
			refuse: "permissions differ from what billet requested",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShareFixture(t)
			inst := serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/gadgets": 99}, nil)
			inst.answer("acme/gadgets", tc.answer)
			stubOnboard(t, testKey(t), errors.New("the share path created an App"))
			env, out := shareEnv()

			before, err := os.ReadFile(f.cfgPath)
			if err != nil {
				t.Fatal(err)
			}

			err = GitHubAppCreate(t.Context(), env, []string{"--config", f.cfgPath, "--repository", "acme/gadgets",
				"--target", "gadgets", "--no-browser"})
			if err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Fatalf("github-app create: %v, want %q\n%s", err, tc.refuse, out)
			}

			after, err := os.ReadFile(f.cfgPath)
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(before, after) {
				t.Errorf("the config changed on a refused share:\n%s", after)
			}
		})
	}
}

// Which App to share is the operator's to say when the config holds several
// for the owner, and the flags that shape a NEW App say nothing on a share.
func TestTheAppToShareIsNamedWhenThereAreSeveral(t *testing.T) {
	const tools = "targets:\n  - name: tools\n    repository: acme/tools\n    app_id: 777\n    installation_id: 88\n" +
		"    private_key_path: "

	fixture := func(t *testing.T) shareFixture {
		t.Helper()

		f := newShareFixture(t)

		body, err := os.ReadFile(f.cfgPath)
		if err != nil {
			t.Fatal(err)
		}

		toolsKey := filepath.Join(f.dir, "app-tools.pem")
		if err := os.WriteFile(toolsKey, testKey(t), 0o600); err != nil {
			t.Fatal(err)
		}

		// TWO TARGETS, so the tier names its own.
		pinned := strings.Replace(string(body), "  - label: plain\n", "  - label: plain\n    target: default\n", 1)
		if pinned == string(body) {
			t.Fatal("the fixture's tier has changed, so this case patches nothing")
		}

		if err := os.WriteFile(f.cfgPath, []byte(pinned+tools+toolsKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := config.Load(f.cfgPath); err != nil {
			t.Fatalf("the fixture does not load: %v", err)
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
			inst := serveInstallations(t, map[string]int64{"acme/widgets": 99, "acme/tools": 88, "acme/gadgets": 88}, nil)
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

				if got := inst.askedOf("acme/tools") + inst.askedOf("acme/gadgets"); got != 0 {
					t.Errorf("a refused share asked GitHub %d times before refusing", got)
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

			if issuers := inst.issuersOf("acme/gadgets"); len(issuers) == 0 || slices.ContainsFunc(issuers,
				func(issuer string) bool { return issuer != "777" }) {
				t.Errorf("acme/gadgets was asked about as %v, want tools' App, 777, every time", issuers)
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
		// says is what the run must have told the operator before the App exists.
		says string
	}{
		"--new-app": {
			args: []string{"--repository", "acme/gadgets", "--target", "gadgets", "--new-app"}, created: true,
		},
		"--new-app over a sharer": {
			extra:   "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app: default\n",
			args:    []string{"--repository", "acme/gadgets", "--target", "gadgets", "--new-app"},
			created: true,
			says:    "serves target gadgets with target default's App. Finishing this gives it a new App of its own",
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
		"replacing an App another target shares": {
			extra:  "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app: default\n",
			args:   []string{"--repository", "acme/widgets"},
			refuse: "target default's App also serves gadgets",
		},
		"moving a sharer to another App": {
			extra: "targets:\n  - name: tools\n    repository: acme/tools\n    app_id: 777\n" +
				"    installation_id: 88\n    private_key_path: /etc/billet/app-tools.pem\n" +
				"  - name: gadgets\n    repository: acme/gadgets\n    app: default\n",
			args:   []string{"--repository", "acme/gadgets", "--target", "gadgets", "--app", "tools"},
			refuse: "already shares target default's App",
		},
		"--new-app for a repository a sharer serves": {
			extra:  "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app: default\n",
			args:   []string{"--repository", "acme/gadgets", "--target", "duplicate", "--new-app"},
			refuse: "acme/gadgets is already served by target gadgets",
		},
		"a repository another target serves": {
			args:   []string{"--repository", "Acme/Widgets", "--target", "dup"},
			refuse: "Acme/Widgets is already served by target default",
		},
		"targets it cannot read": {
			extra:  "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app_id: pending\n",
			args:   []string{"--repository", "acme/gadgets", "--target", "gadgets"},
			refuse: "read its targets",
		},
		"an entry with an App of its own": {
			extra: "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app_id: 5\n" +
				"    installation_id: 6\n    private_key_path: /etc/billet/app-gadgets.pem\n",
			args:   []string{"--repository", "acme/gadgets", "--target", "gadgets"},
			refuse: "already holds App 5 of its own",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShareFixture(t)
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

				if !strings.Contains(out.String(), tc.says) {
					t.Errorf("the run did not say %q before creating the App:\n%s", tc.says, out)
				}

				return
			}

			if *onboarded != 0 || err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Errorf("onboarded %d times with %v, want %q refused before anything\n%s", *onboarded, err,
					tc.refuse, out)
			}

			if got := inst.askedOf("acme/widgets") + inst.askedOf("acme/gadgets"); got != 0 {
				t.Errorf("a refused run asked GitHub %d times before refusing", got)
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

// THE TWO SPELLINGS NEVER SHARE AN ENTRY: an App of its own written over a sharer
// drops its `app`, and a share written over an entry drops the identity, either
// way readable back as exactly what was written.
func TestAnEntryHoldsAnAppOrNamesOneNeverBoth(t *testing.T) {
	const sharing = "github: {repository: acme/widgets, app_id: 1, installation_id: 2}\n" +
		"targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app: default\n"

	own := GitHubBlock{Target: "gadgets", Repository: "acme/gadgets", AppID: 7, InstallationID: 8,
		PrivateKeyPath: "/etc/billet/app-private-key-gadgets.pem"}

	rendered, err := renderIdentity([]byte(sharing), own)
	if err != nil {
		t.Fatalf("render an App of its own over a sharer: %v", err)
	}

	if strings.Contains(string(rendered), "app: default") {
		t.Errorf("the entry kept its `app` beside an App of its own:\n%s", rendered)
	}

	shared := GitHubBlock{Target: "gadgets", Repository: "acme/gadgets", App: config.DefaultTargetName}

	back, err := renderIdentity(rendered, shared)
	if err != nil {
		t.Fatalf("render a share over an App of its own: %v", err)
	}

	got, keyPath, ok := existingIdentity(back, "gadgets")
	if !ok || got.App != config.DefaultTargetName || got.AppID != 0 || got.InstallationID != 0 || keyPath != "" {
		t.Errorf("the shared entry reads back as %+v (key %q), want the App named and no identity", got, keyPath)
	}
}

// A TIER IS PINNED BY WHAT IT DECODES TO: an empty target names nothing and is
// pinned, and a target or a set of them a merged anchor carries is the tier's own
// and is left alone, so no tier ends up with both.
func TestATierIsPinnedOnlyWhenItNamesNoTarget(t *testing.T) {
	const body = `base: &one {target: other}
many: &many {targets: all}
blank: &empty ""
tiers:
  - label: bare
  - label: &default aliased
    target: *empty
  - label: empty
    target: ""
  - label: merged-target
    <<: *one
  - label: merged-targets
    <<: *many
  - label: own
    target: mine
`

	rendered, err := pinTiersTo([]byte(body), "default")
	if err != nil {
		t.Fatalf("pinTiersTo: %v", err)
	}

	var doc struct {
		Tiers []struct {
			Label   string `yaml:"label"`
			Target  string `yaml:"target"`
			Targets any    `yaml:"targets"`
		} `yaml:"tiers"`
	}
	if err := yaml.Unmarshal(rendered, &doc); err != nil {
		t.Fatalf("the pinned config does not decode: %v\n%s", err, rendered)
	}

	want := map[string]struct {
		target  string
		targets bool
	}{
		"bare": {"default", false}, "aliased": {"default", false}, "empty": {"default", false}, "merged-target": {"other", false},
		"merged-targets": {"", true}, "own": {"mine", false},
	}

	if len(doc.Tiers) != len(want) {
		t.Fatalf("the pinned config has %d tiers, want %d:\n%s", len(doc.Tiers), len(want), rendered)
	}

	for _, tier := range doc.Tiers {
		w := want[tier.Label]
		if tier.Target != w.target || (tier.Targets != nil) != w.targets {
			t.Errorf("tier %s reads as target %q targets %v, want target %q and targets %v", tier.Label,
				tier.Target, tier.Targets, w.target, w.targets)
		}
	}
}

// AN EMPTY TARGET OTHER VALUES MAY ALIAS is not rewritten: replacing it would
// leave them aliasing nothing, and editing it would change them, so the share
// asks the operator instead, with the file untouched.
func TestAnAnchoredEmptyTargetIsLeftToTheOperator(t *testing.T) {
	const body = `tiers:
  - label: first
    target: &empty ""
  - label: second
    <<: {target: *empty}
`

	if _, err := pinTiersTo([]byte(body), "default"); err == nil ||
		!strings.Contains(err.Error(), "carries the anchor &empty") {
		t.Fatalf("pinTiersTo = %v, want the anchored target left to the operator", err)
	}
}
