package github

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestThePermissionSetIsChosenByScopeAndOnlyThere parses this package and holds
// that permissionsFor is the ONLY reader of the two permission maps, so no code
// path can request both sets or the wrong one — and that the two sets share
// exactly metadata, which is the read GitHub requires of every App.
func TestThePermissionSetIsChosenByScopeAndOnlyThere(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}

	readers := map[string][]string{}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}

				if id.Name == "organizationPermissions" || id.Name == "repositoryPermissions" ||
					id.Name == "workspacesPermissions" {
					readers[id.Name] = append(readers[id.Name], fn.Name.Name)
				}

				return true
			})
		}
	}

	for _, name := range []string{"organizationPermissions", "repositoryPermissions"} {
		got := readers[name]
		if len(got) != 1 || got[0] != "permissionsFor" {
			t.Errorf("%s is read by %v; the only reader may be permissionsFor, so the set is chosen "+
				"by scope in one place", name, got)
		}
	}

	// THE WORKSPACES SET HAS ONE READER OF ITS OWN, so no runner path can reach it.
	if got := slices.Compact(readers["workspacesPermissions"]); len(got) != 1 || got[0] != "workspacesPermissionSet" {
		t.Errorf("workspacesPermissions is read by %v; the only reader may be workspacesPermissionSet", got)
	}

	org, repo := Permissions(ScopeOrganization, ActionsNone), Permissions(ScopeRepository, ActionsNone)

	var shared []string

	for name := range org {
		if _, both := repo[name]; both {
			shared = append(shared, name)
		}
	}

	if !slices.Equal(shared, []string{"metadata"}) {
		t.Errorf("the two sets share %v, want exactly [metadata]", shared)
	}

	if repo["administration"] != "write" || len(repo) != 2 {
		t.Errorf("the repository set is %v, want metadata:read and administration:write", repo)
	}

	if _, leaked := org["administration"]; leaked {
		t.Error("the organization set requests administration, the repository permission")
	}
}

func TestRepositoryPermissionsAreValidatedAgainstTheRepositorySet(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		granted map[string]string
		want    []string
	}{
		"exact": {
			granted: map[string]string{"metadata": "read", "administration": "write"},
		},
		"the organization set on a repository": {
			granted: map[string]string{"metadata": "read", "organization_self_hosted_runners": "write"},
			want: []string{
				"administration: want write, not granted",
				"organization_self_hosted_runners: granted write, but billet never requested it",
			},
		},
		"administration read only": {
			granted: map[string]string{"metadata": "read", "administration": "read"},
			want:    []string{"administration: want write, granted read"},
		},
		"contents added": {
			granted: map[string]string{"metadata": "read", "administration": "write", "contents": "read"},
			want:    []string{"contents: granted read, but billet never requested it"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inst := &Installation{Permissions: tc.granted}

			if got := inst.PermissionMismatches(ScopeRepository, ActionsNone); !slices.Equal(got, tc.want) {
				t.Errorf("PermissionMismatches(repository, ActionsNone) = %v, want %v", got, tc.want)
			}
		})
	}

	// AND THE ORGANIZATION SET REFUSES ADMINISTRATION, the direction that
	// falsifies "billet cannot change your repositories".
	inst := &Installation{Permissions: map[string]string{"metadata": "read",
		"organization_self_hosted_runners": "write", "administration": "write"}}
	if got := inst.PermissionMismatches(ScopeOrganization, ActionsNone); len(got) != 1 ||
		!strings.Contains(got[0], "administration: granted write, but billet never requested it") {
		t.Errorf("an organization installation holding administration was not refused: %v", got)
	}
}

func TestVerifyAsksTheTargetsOwnInstallationEndpoint(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		target Target
		path   string
		body   string
	}{
		"an organization": {
			target: OrganizationTarget("acme"),
			path:   "/orgs/acme/installation",
			body:   `{"id": 42, "account": {"login": "acme", "type": "Organization"}, "permissions": {"metadata": "read", "organization_self_hosted_runners": "write"}}`,
		},
		"a repository": {
			target: RepositoryTarget("some one", "wid gets"),
			path:   "/repos/some%20one/wid%20gets/installation",
			body:   `{"id": 42, "account": {"login": "some one", "type": "User"}, "permissions": {"metadata": "read", "administration": "write"}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = r.URL.EscapedPath()
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			if _, err := verifyAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), tc.target, 42, ActionsNone); err != nil {
				t.Fatalf("verifyAppAt: %v", err)
			}

			if asked != tc.path {
				t.Errorf("GitHub was asked %q, want %q", asked, tc.path)
			}
		})
	}
}

func TestARepositoryInstallationIsHeldToTheRepositorySet(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusOK, `{"id": 42, "account": {"login": "someone", "type": "User"},
		"permissions": {"metadata": "read", "organization_self_hosted_runners": "write"}}`)

	_, err := verifyAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		RepositoryTarget("someone", "widgets"), 42, ActionsNone)
	if err == nil {
		t.Fatal("a repository installation holding the organization set was accepted")
	}

	// The review page follows the account's kind: a user's installations live
	// under /settings, with no owner in the path.
	if !strings.Contains(err.Error(), "administration: want write, not granted") ||
		!strings.Contains(err.Error(), webBase+"/settings/installations") {
		t.Errorf("the refusal does not name the mismatch and the user's settings page: %v", err)
	}
}

func TestANotInstalledRepositoryNamesTheRepository(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusNotFound, `{"message":"Not Found"}`)

	_, err := verifyAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		RepositoryTarget("someone", "widgets"), 42, ActionsNone)
	if err == nil || !strings.Contains(err.Error(), `not installed on repository "someone/widgets"`) {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRegistrationURLFollowsTheOwnerKind(t *testing.T) {
	t.Parallel()

	if got, want := RegistrationURL("someone", OwnerUser, "st"), webBase+"/settings/apps/new?state=st"; got != want {
		t.Errorf("a user's form is %q, want %q", got, want)
	}

	if got, want := RegistrationURL("acme", OwnerOrganization, "st"),
		webBase+"/organizations/acme/settings/apps/new?state=st"; got != want {
		t.Errorf("an organization's form is %q, want %q", got, want)
	}

	if got, want := SettingsURL("someone", OwnerUser), webBase+"/settings/installations"; got != want {
		t.Errorf("a user's settings page is %q, want %q", got, want)
	}

	if got, want := SettingsURL("acme", OwnerOrganization), webBase+"/organizations/acme/settings/installations"; got != want {
		t.Errorf("an organization's settings page is %q, want %q", got, want)
	}
}

func TestResolveOwnerTypeReadsGitHubsAnswer(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		body   string
		want   OwnerType
		refuse string
	}{
		"a user":          {status: http.StatusOK, body: `{"login":"someone","type":"User"}`, want: OwnerUser},
		"an organization": {status: http.StatusOK, body: `{"login":"acme","type":"Organization"}`, want: OwnerOrganization},
		"nobody":          {status: http.StatusNotFound, body: `{"message":"Not Found"}`, refuse: "no account named"},
		"something else":  {status: http.StatusOK, body: `{"type":"Bot"}`, refuse: "neither a user nor an organization"},
		"an outage":       {status: http.StatusBadGateway, body: `bad`, refuse: "HTTP 502"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = r.URL.EscapedPath()
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			got, err := resolveOwnerTypeAt(t.Context(), srv.Client(), srv.URL, "some one")

			if asked != "/users/some%20one" {
				t.Errorf("asked %q, want the public users endpoint", asked)
			}

			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
					t.Fatalf("got %q, %v; want a refusal carrying %q", got, err, tc.refuse)
				}

				return
			}

			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// accountTokens is a token source handing out one token, or failing.
type accountTokens struct{ err error }

func (s accountTokens) InstallationToken(context.Context) (Token, error) {
	if s.err != nil {
		return Token{}, s.err
	}

	return NewToken("ghs_account", time.Now().Add(time.Hour), nil), nil
}

// AN ACCOUNT IS NAMED BY GITHUB'S ID FOR IT, read by its login with the
// installation's token, never through a redirect, and only when it is the account
// the installation serves, told by the owner of a repository the installation
// reaches; an answer for another account or without an id is could-not-tell, a
// login GitHub does not know is a refusal of its own, and nothing GitHub wrote is
// quoted but its error's message, with the token taken out of it.
func TestAnAccountIsReadByItsLoginWithTheInstallationsToken(t *testing.T) {
	t.Parallel()

	const repos42 = `{"total_count":1,"repositories":[{"id":5,"owner":{"id":42,"login":"Acme"}}]}`
	for name, tc := range map[string]struct {
		status   int
		body     string
		location string
		// repos is the installation's repositories, answered 200; none is a read that
		// must stop at the account and ask nothing of them.
		repos      string
		want       Account
		noAnswer   bool
		missing    bool
		elsewhere  bool
		outageSays string
	}{
		"an organisation": {status: http.StatusOK, body: `{"id":42,"login":"Acme","type":"Organization"}`,
			repos: repos42, want: Account{ID: 42, Login: "Acme", Type: OwnerOrganization}},
		"a user": {status: http.StatusOK, body: `{"id":42,"login":"acme","type":"User"}`, repos: repos42,
			want: Account{ID: 42, Login: "acme", Type: OwnerUser}},
		"a login renamed and taken": {status: http.StatusOK, body: `{"id":7,"login":"acme","type":"Organization"}`,
			repos: repos42, elsewhere: true},
		"an installation reaching nothing": {status: http.StatusOK,
			body: `{"id":42,"login":"acme","type":"Organization"}`, repos: `{"total_count":0,"repositories":[]}`,
			noAnswer: true},
		"no list of repositories": {status: http.StatusOK, body: `{"id":42,"login":"acme","type":"Organization"}`,
			repos: `{"message":"odd"}`, noAnswer: true},
		"nobody":        {status: http.StatusNotFound, body: `{"message":"Not Found"}`, missing: true},
		"another login": {status: http.StatusOK, body: `{"id":9,"login":"evil","type":"User"}`, noAnswer: true},
		"no id":         {status: http.StatusOK, body: `{"login":"acme","type":"User"}`, noAnswer: true},
		"a bot":         {status: http.StatusOK, body: `{"id":9,"login":"acme","type":"Bot"}`, noAnswer: true},
		"not json":      {status: http.StatusOK, body: `<html>`, noAnswer: true},
		"an id named twice": {status: http.StatusOK,
			body: `{"id":42,"login":"acme","type":"Organization","ID":7}`, noAnswer: true},
		"an answer past its bound": {status: http.StatusOK,
			body: `{"id":42,"login":"acme","type":"Organization"}` + strings.Repeat(" ", 1<<20), noAnswer: true},
		"a repository's owner named twice": {status: http.StatusOK,
			body:  `{"id":42,"login":"acme","type":"Organization"}`,
			repos: `{"repositories":[{"owner":{"id":7,"id":42}}]}`, noAnswer: true},
		"a redirect": {status: http.StatusFound, location: "/elsewhere", noAnswer: true},
		"an outage":  {status: http.StatusBadGateway, body: `secret-ish body`, outageSays: "502"},
		"an error repeating the token": {status: http.StatusForbidden,
			body: `{"message":"token ghs_account may not read this"}`, outageSays: "[redacted] may not read this"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu         sync.Mutex
				asked      []string
				authorised []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				asked = append(asked, r.URL.EscapedPath())
				authorised = append(authorised, r.Header.Get("Authorization"))
				mu.Unlock()
				if r.URL.Path == "/installation/repositories" {
					fmt.Fprint(w, tc.repos)

					return
				}
				if tc.location != "" && r.URL.Path == "/users/acme" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			got, err := readAccount(t.Context(), srv.Client(), srv.URL, accountTokens{}, "acme")

			mu.Lock()
			defer mu.Unlock()
			want := []string{"/users/acme"}
			if tc.repos != "" {
				want = append(want, "/installation/repositories")
			}
			if !slices.Equal(asked, want) {
				t.Errorf("asked %v; want %v", asked, want)
			}
			for _, a := range authorised {
				if a != "Bearer ghs_account" {
					t.Errorf("a read carried %q; want the installation's token", a)
				}
			}

			switch {
			case tc.missing:
				if !errors.Is(err, ErrNoAccount) {
					t.Errorf("got %+v, %v; want ErrNoAccount", got, err)
				}
			case tc.elsewhere:
				if !errors.Is(err, ErrNotInstallationAccount) || errors.Is(err, errNoAnswer) {
					t.Errorf("got %+v, %v; want ErrNotInstallationAccount", got, err)
				}
			case tc.noAnswer:
				if !errors.Is(err, errNoAnswer) || errors.Is(err, ErrNoAccount) {
					t.Errorf("got %+v, %v; want could-not-tell", got, err)
				}
			case tc.outageSays != "":
				if err == nil || strings.Contains(err.Error(), "secret-ish") ||
					strings.Contains(err.Error(), "ghs_account") || !strings.Contains(err.Error(), tc.outageSays) {
					t.Errorf("GitHub's refusal read as %v; want %q and no token or body", err, tc.outageSays)
				}
			default:
				if err != nil || got != tc.want {
					t.Errorf("got %+v, %v; want %+v", got, err, tc.want)
				}
			}
		})
	}

	if _, err := readAccount(t.Context(), nil, "http://127.0.0.1:1", accountTokens{err: ErrTokenUnavailable},
		"acme"); !errors.Is(err, ErrTokenUnavailable) {
		t.Errorf("no token: %v", err)
	}

	// A LOGIN THAT IS NO LOGIN ASKS NOTHING OF ANYONE.
	var askedFor atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { askedFor.Add(1) }))
	t.Cleanup(srv.Close)
	for _, login := range []string{"a/b", "a?b", "", "a%2f"} {
		if _, err := readAccount(t.Context(), srv.Client(), srv.URL, accountTokens{}, login); err == nil ||
			!strings.Contains(err.Error(), "is not a GitHub login") {
			t.Errorf("login %q: %v", login, err)
		}
	}
	if n := askedFor.Load(); n != 0 {
		t.Errorf("logins that are none were asked about %d times", n)
	}

	// NO BASE IS GITHUB'S OWN, as the command line passes it (app.GitHubAPIBase is
	// empty outside a test): a first version asked "/users/<login>" of no host.
	if got := orAPIBase(""); got != "https://api.github.com" {
		t.Errorf("no base reads %q", got)
	}
	if got := orAPIBase("http://ghe.test/api/v3"); got != "http://ghe.test/api/v3" {
		t.Errorf("a base reads %q", got)
	}
}

// TestOnboardingARepositoryFollowsItsOwner drives the whole flow for a
// repository target twice — owned by a user, then by an organization — and the
// browser asserts the form each posts to and the permission set each manifest
// carries, while the fake answers the installation only at the repository's own
// endpoint.
func TestOnboardingARepositoryFollowsItsOwner(t *testing.T) {
	for _, kind := range []OwnerType{OwnerUser, OwnerOrganization} {
		t.Run(string(kind), func(t *testing.T) {
			fake := newFakeRepository(t, kind)

			srv := httptest.NewServer(fake.handler())
			defer srv.Close()

			b := &browser{t: t, fake: fake, client: srv.Client()}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			result, err := Onboard(ctx, OnboardOptions{
				Target:       fake.target,
				Name:         "billet",
				OpenBrowser:  b.open,
				Log:          func(string, ...any) {},
				Client:       srv.Client(),
				InstallPoll:  20 * time.Millisecond,
				apiBase:      srv.URL,
				OnAppCreated: func(*App) error { return nil },
			})

			b.pending.Wait()

			if err != nil {
				t.Fatalf("Onboard: %v", err)
			}

			if result.Installation.ID != fake.installationID {
				t.Errorf("installation %d, want %d", result.Installation.ID, fake.installationID)
			}

			if got := result.Installation.Account.Type; got != string(kind) {
				t.Errorf("the installation is on a %q, want %q", got, kind)
			}
		})
	}
}

func TestOnboardingARepositoryRefusesWhenTheOwnerCannotBeResolved(t *testing.T) {
	// The fake knows one owner; the flow is pointed at another, so the lookup
	// answers 404 the way GitHub does for an account that does not exist.
	fake := newFakeRepository(t, OwnerUser)

	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	opened := false

	_, err := Onboard(t.Context(), OnboardOptions{
		Target:       RepositoryTarget("nobody", "widgets"),
		Log:          func(string, ...any) {},
		Client:       srv.Client(),
		apiBase:      srv.URL,
		OnAppCreated: func(*App) error { return nil },
		OpenBrowser: func(context.Context, string) error {
			opened = true

			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "no account named") {
		t.Fatalf("expected the owner lookup's refusal, got %v", err)
	}

	// Refused BEFORE the browser, where refusing is free: nothing has been
	// registered and no key has been issued.
	if opened || fake.conversions.Load() != 0 {
		t.Error("the browser was opened, or a code exchanged, for an owner that does not exist")
	}
}

func TestRunnerGroupQuestionsAreRefusedForARepository(t *testing.T) {
	t.Parallel()

	key, _ := testKeyPKCS1(t)

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a repository target reached GitHub for a runner-group question: %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, RepositoryTarget("acme", "widgets"), 11, 22, key)
	seedToken(t, c, "cached-token")

	if err := c.ValidateTrustedRunnerGroup(t.Context(), 7, nil); !errors.Is(err, ErrNoRunnerGroups) {
		t.Errorf("ValidateTrustedRunnerGroup: %v, want ErrNoRunnerGroups", err)
	}

	if err := c.ValidateRunnerGroupReach(t.Context(), 7); !errors.Is(err, ErrNoRunnerGroups) {
		t.Errorf("ValidateRunnerGroupReach: %v, want ErrNoRunnerGroups", err)
	}

	if _, _, err := c.FindRunnerGroupID(t.Context(), "billet"); !errors.Is(err, ErrNoRunnerGroups) {
		t.Errorf("FindRunnerGroupID: %v, want ErrNoRunnerGroups", err)
	}
}

func TestRunnerRecoveryListsTheRepositorysRunners(t *testing.T) {
	t.Parallel()

	key, _ := testKeyPKCS1(t)

	var asked string

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/widgets/actions/runners", func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		fmt.Fprint(w, `{"total_count":1,"runners":[{"id":71,"name":"billet-l1","status":"online","busy":true,"ephemeral":true}]}`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, RepositoryTarget("acme", "widgets"), 11, 22, key)
	seedToken(t, c, "cached-token")

	got, err := c.InspectScaleSetRunner(t.Context(), "billet-l1", 71)
	if err != nil {
		t.Fatalf("InspectScaleSetRunner: %v", err)
	}

	if asked != "/repos/acme/widgets/actions/runners" || !got.Present || !got.Busy {
		t.Errorf("asked %q and recovered %+v", asked, got)
	}

	if !strings.Contains(c.String(), `target:"acme/widgets"`) || strings.Contains(c.String(), "PRIVATE") {
		t.Errorf("the client renders as %s", c.String())
	}
}

func TestTargetPathsAndEndpoints(t *testing.T) {
	t.Parallel()

	org := OrganizationTarget("acme")
	repo := RepositoryTarget("some one", "wid/gets")

	if org.Path() != "acme" || org.Scope() != ScopeOrganization || org.IsZero() {
		t.Errorf("organization target: %+v", org)
	}

	if repo.Path() != "some one/wid/gets" || repo.Scope() != ScopeRepository {
		t.Errorf("repository target: %+v", repo)
	}

	if got := repo.installationEndpoint("https://api"); got != "https://api/repos/some%20one/wid%2Fgets/installation" {
		t.Errorf("repository installation endpoint: %s", got)
	}

	if got := org.runnerGroupsEndpoint("https://api"); got != "https://api/orgs/acme/actions/runner-groups" {
		t.Errorf("organization runner-group endpoint: %s", got)
	}

	if !(Target{}).IsZero() {
		t.Error("the zero target is not zero")
	}
}
