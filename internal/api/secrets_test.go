package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspacesecret"
)

const (
	acmeOrg  = 345660645
	otherOrg = 99
	apiRepo  = 1477659253
	webRepo  = 1477659254
	elseRepo = 1477659255
	me       = 1001
)

// fakeSecrets is the backend as the API reads it: GitHub's canonical names and the
// proofs it answers, and a ledger, recording every call. It judges nothing: List
// answers every row, whoever's, so what the API keeps is the API's own decision.
type fakeSecrets struct {
	mu sync.Mutex
	// repos is every repository GitHub knows, by the lowercase name asked.
	repos map[string]api.SecretRepository
	// admins and writers are the repository ids each user is proved for; proofErr,
	// when set, is every proof's answer; actErr every action's.
	admins, writers map[int64]map[int64]bool
	proofErr        error
	actErr          error
	rows            map[string]alloc.WorkspaceSecret
	reach           map[string][]alloc.SecretRepository
	// asked records every call, in order; values every value set.
	asked    []string
	values   map[string][]byte
	refusals []string
	next     int
	// priors is the prior reach every reach change was proved against, whole.
	priors [][]alloc.SecretRepository
}

func newFakeSecrets() *fakeSecrets {
	f := &fakeSecrets{
		repos: map[string]api.SecretRepository{
			"acme/api":   {ID: apiRepo, OwnerID: acmeOrg, Name: "Acme/API"},
			"acme/web":   {ID: webRepo, OwnerID: acmeOrg, Name: "Acme/web"},
			"acme/else":  {ID: elseRepo, OwnerID: acmeOrg, Name: "Acme/else"},
			"other/repo": {ID: 7, OwnerID: otherOrg, Name: "other/repo"},
		},
		admins:  map[int64]map[int64]bool{},
		writers: map[int64]map[int64]bool{},
		rows:    map[string]alloc.WorkspaceSecret{},
		reach:   map[string][]alloc.SecretRepository{},
		values:  map[string][]byte{},
	}

	for i := range 20 {
		f.repos[fmt.Sprintf("acme/r%d", i)] = api.SecretRepository{ID: int64(5000 + i), OwnerID: acmeOrg,
			Name: fmt.Sprintf("Acme/r%d", i)}
	}

	return f
}

func (f *fakeSecrets) note(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, s)
}

func (f *fakeSecrets) saw(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string
	for _, a := range f.asked {
		if strings.HasPrefix(a, prefix) {
			out = append(out, a)
		}
	}

	return out
}

func (f *fakeSecrets) Resolve(_ context.Context, repository string) (api.SecretRepository, error) {
	f.note("resolve " + repository)
	r, ok := f.repos[strings.ToLower(repository)]
	if !ok {
		return api.SecretRepository{}, api.ErrNoRepository
	}

	return r, nil
}

func (f *fakeSecrets) prove(kind string, set map[int64]map[int64]bool, r api.SecretRepository, user int64) error {
	f.note(fmt.Sprintf("%s %d %d", kind, r.ID, user))
	if f.proofErr != nil {
		return f.proofErr
	}

	if !set[user][r.ID] {
		return api.ErrNotProved
	}

	return nil
}

func (f *fakeSecrets) ProveAdmin(_ context.Context, r api.SecretRepository, user int64) error {
	return f.prove("admin", f.admins, r, user)
}

func (f *fakeSecrets) ProveWriter(_ context.Context, r api.SecretRepository, user int64) error {
	return f.prove("writer", f.writers, r, user)
}

func (f *fakeSecrets) Declare(_ context.Context, req alloc.DeclareSecretRequest) (alloc.WorkspaceSecret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "declare "+req.Scope.String()+" "+req.ScopeName+" "+req.Name+" by "+req.By)
	if f.actErr != nil {
		return alloc.WorkspaceSecret{}, f.actErr
	}
	f.next++
	id := fmt.Sprintf("%032x", f.next)
	s := alloc.WorkspaceSecret{ID: id, Scope: req.Scope, ScopeName: req.ScopeName, Target: req.Target, Name: req.Name,
		Confirmed: req.Confirmed, Source: alloc.SecretFromBillet, ValueState: alloc.SecretUnset, DeclaredBy: req.By,
		DeclaredAt: "2026-12-01T00:00:00Z"}
	f.rows[id] = s
	f.reach[id] = req.Repositories

	return s, nil
}

func (f *fakeSecrets) Get(_ context.Context, id string) (alloc.WorkspaceSecret, []alloc.SecretRepository, error) {
	f.note("get " + id)
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.rows[id]
	if !ok {
		return alloc.WorkspaceSecret{}, nil, api.ErrNoSecret
	}

	return s, slices.Clone(f.reach[id]), nil
}

func (f *fakeSecrets) List(_ context.Context, scope workspacesecret.Scope, _ int) ([]alloc.WorkspaceSecret, error) {
	f.note("list " + scope.String())
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []alloc.WorkspaceSecret
	for id := range f.rows {
		out = append(out, f.rows[id])
	}

	return out, nil
}

func (f *fakeSecrets) SetValue(_ context.Context, id string, v workspacesecret.Value, by string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "value "+id+" by "+by)
	if f.actErr != nil {
		return 0, f.actErr
	}
	f.values[id] = v.Reveal()
	s := f.rows[id]
	s.Version++
	s.ValueState = alloc.SecretCurrent
	f.rows[id] = s

	// A LATER WRITER'S VERSION, as a read after this one would show: the answer must
	// be this write's.
	later := f.rows[id]
	later.Version += 10
	f.rows[id] = later

	return s.Version, nil
}

func (f *fakeSecrets) Remove(_ context.Context, id, by string) (alloc.WorkspaceSecret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "remove "+id+" by "+by)
	if f.actErr != nil {
		return alloc.WorkspaceSecret{}, f.actErr
	}
	s := f.rows[id]
	s.RemovedAt, s.RemovedBy, s.ValueState = "2026-12-01T01:00:00Z", by, alloc.SecretUnset
	f.rows[id] = s

	return s, nil
}

func ids(repos []alloc.SecretRepository) []int64 {
	out := make([]int64, 0, len(repos))
	for _, r := range repos {
		out = append(out, r.ID)
	}

	return out
}

func (f *fakeSecrets) SetRepositories(_ context.Context, id string, prior, repos []alloc.SecretRepository,
	by string,
) (alloc.WorkspaceSecret, []alloc.SecretRepository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, fmt.Sprintf("access %s from %v by %s", id, ids(prior), by))
	f.priors = append(f.priors, slices.Clone(prior))
	if f.actErr != nil {
		return alloc.WorkspaceSecret{}, nil, f.actErr
	}
	f.reach[id] = repos

	// THE ROW AND REACH AS THE LEDGER LEFT THEM, which a request's own copy cannot
	// know: another version, and the reach in the ledger's order, not the request's.
	row := f.rows[id]
	row.Version = 77
	left := slices.Clone(repos)
	slices.Reverse(left)

	return row, left, nil
}

// names is a declaration's reach by name.
func names(d api.SecretDeclaration) []string {
	out := make([]string, 0, len(d.Repositories))
	for _, r := range d.Repositories {
		out = append(out, r.Name)
	}

	return out
}

func (f *fakeSecrets) RecordRefusal(_ context.Context, scope workspacesecret.Scope, target workspacesecret.TargetKind,
	name, by, why string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusals = append(f.refusals, scope.String()+" "+string(target)+" "+name+" by "+by+": "+why)

	return nil
}

func secretsAPI(t *testing.T, s api.Secrets) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, nil, s, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// octocat is a session of GitHub user 1001 that sees what owners and repos name.
func octocat(t *testing.T, owners, repos []string) *webauth.Grant {
	t.Helper()

	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat", SubjectID: "1001",
		SessionID: lease(998)}
	g := webauth.NewGrant(t.Context(), p, webauth.NewScope(owners, repos), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// seesAcme is octocat seeing every repository of acme and of other.
func seesAcme(t *testing.T) *webauth.Grant {
	t.Helper()

	return octocat(t, []string{"acme", "other"}, nil)
}

// declared decodes a declaration's answer.
func declared(t *testing.T, body []byte) api.SecretDeclaration {
	t.Helper()

	var d api.SecretDeclaration
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}

	return d
}

// seed records a declaration in the fake as the ledger holds it.
func seed(f *fakeSecrets, s alloc.WorkspaceSecret, reach ...alloc.SecretRepository) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	s.ID = fmt.Sprintf("%032x", f.next)
	if s.ValueState == "" {
		s.ValueState = alloc.SecretUnset
	}
	f.rows[s.ID] = s
	f.reach[s.ID] = reach

	return s.ID
}

func errorBody(t *testing.T, body []byte) api.ErrorBody {
	t.Helper()

	var e api.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}

	return e.Error
}

// secretRoutes is every secret route, for one id.
func secretRoutes(id string) []struct{ method, pattern, target, body string } {
	return []struct{ method, pattern, target, body string }{
		{http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", ""},
		{http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", `{"scope":"repository","repository":"acme/api","env":"A"}`},
		{http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/" + id, ""},
		{http.MethodDelete, "/api/v1/secrets/{id}", "/api/v1/secrets/" + id, ""},
		{http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/" + id + "/value", `{"value":"v"}`},
		{http.MethodPut, "/api/v1/secrets/{id}/repositories", "/api/v1/secrets/" + id + "/repositories",
			`{"keep":[],"add":["acme/api"]}`},
	}
}

// A TOKEN BILLET MINTED, AND A PERSON WITH NO GITHUB ACCOUNT, TOUCH NO SECRET: every
// route refuses before the backend is asked anything; and an edge with no secrets
// offers none.
func TestOnlyAGitHubPersonsSessionTouchesASecret(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})

	tok := person(t, lease(7), webauth.ScopeWorkspaces)

	unlinked := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp",
		Subject: "u-1", SessionID: lease(997)}, webauth.NewScope([]string{"acme"}, nil), now.Add(time.Hour))
	t.Cleanup(unlinked.End)

	for _, c := range []struct {
		g    *webauth.Grant
		want string
	}{{tok, "session"}, {unlinked, "sign in with GitHub"}} {
		for _, r := range secretRoutes(id) {
			code, body := send(t, a, c.g, r.method, r.pattern, r.target, r.body)
			if code != http.StatusForbidden || !strings.Contains(errorBody(t, body).Message, c.want) {
				t.Errorf("%s %s: %d %s, want 403 saying %q", r.method, r.target, code, body, c.want)
			}
		}
	}

	// ITS BODY IS NEVER READ: one that is no JSON at all is refused for the grant.
	for _, r := range secretRoutes(id) {
		if r.body == "" {
			continue
		}

		if code, body := send(t, a, tok, r.method, r.pattern, r.target, "{"); code != http.StatusForbidden {
			t.Errorf("%s %s with a token and a broken body: %d %s, want 403", r.method, r.target, code, body)
		}
	}

	if got := f.saw(""); len(got) != 0 {
		t.Errorf("a refused grant's requests reached the backend: %v", got)
	}

	code, _ := send(t, secretsAPI(t, nil), seesAcme(t), http.MethodGet, "/api/v1/secrets",
		"/api/v1/secrets?repository=acme/api", "")
	if code != http.StatusNotImplemented {
		t.Errorf("an edge with no secrets answered %d, want 501", code)
	}
}

// A REPOSITORY THE PERSON'S GRANT DOES NOT SEE IS NONE, before GitHub is asked about
// it: the workspaces App reaches private repositories the person may not know of.
func TestARepositoryThePersonDoesNotSeeIsNone(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true, webRepo: true}
	f.writers[me] = map[int64]bool{apiRepo: true, webRepo: true}
	a := secretsAPI(t, f)
	g := octocat(t, nil, []string{"acme/api"})
	theirs := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(webRepo), ScopeName: "Acme/web",
		Target: "env", Name: "W"})

	for _, r := range []struct{ method, pattern, target, body string }{
		{http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/web", ""},
		{http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", `{"scope":"repository","repository":"acme/web","env":"A"}`},
		{http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			`{"scope":"owner","repositories":["acme/api","acme/web"],"env":"A"}`},
		{http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/" + theirs, ""},
	} {
		code, body := send(t, a, g, r.method, r.pattern, r.target, r.body)
		if code != http.StatusNotFound {
			t.Errorf("%s %s %s: %d %s, want 404", r.method, r.target, r.body, code, body)
		}
	}

	for _, unasked := range []string{"resolve acme/web", "resolve Acme/web", fmt.Sprintf("admin %d", webRepo),
		fmt.Sprintf("writer %d", webRepo)} {
		if got := f.saw(unasked); len(got) != 0 {
			t.Errorf("GitHub was asked about a repository the person does not see: %v", got)
		}
	}

	if got := f.saw("declare"); len(got) != 0 {
		t.Errorf("declared %v", got)
	}
}

// A REPOSITORY'S SECRET IS DECLARED ONLY BY AN ADMIN GITHUB PROVES, under GitHub's
// ids and canonical name, never the request's spelling; a refusal is recorded and
// could-not-tell is neither recorded nor declared.
func TestARepositorysSecretIsDeclaredOnlyByAProvedAdmin(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)
	body := `{"scope":"repository","repository":"acme/API","env":"API_KEY"}`

	code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body)
	if code != http.StatusForbidden || len(f.saw("declare")) != 0 {
		t.Fatalf("a writer who is no admin: %d %s, declared %v", code, resp, f.saw("declare"))
	}

	if want := fmt.Sprintf("repository %d env API_KEY by github octocat (1001): GitHub does not say you are an "+
		"admin of Acme/API", apiRepo); len(f.refusals) != 1 || f.refusals[0] != want {
		t.Errorf("the refusal recorded %v, want %q", f.refusals, want)
	}

	f.proofErr = errors.New("GitHub did not answer")

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body); code !=
		http.StatusServiceUnavailable || len(f.refusals) != 1 || len(f.saw("declare")) != 0 {
		t.Errorf("could-not-tell answered %d, recorded %v, declared %v", code, f.refusals, f.saw("declare"))
	}

	f.proofErr = nil
	f.admins[me] = map[int64]bool{apiRepo: true}

	code, resp = send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body)
	if code != http.StatusCreated {
		t.Fatalf("an admin: %d %s", code, resp)
	}

	d := declared(t, resp)
	if d.Scope != "repository" || d.Repository != "Acme/API" || d.Name != "API_KEY" || d.ValueState != "unset" ||
		d.Confirmed {
		t.Errorf("the declaration answered %+v", d)
	}

	want := fmt.Sprintf("declare repository %d Acme/API API_KEY by github octocat (1001)", apiRepo)
	if got := f.saw("declare"); len(got) != 1 || got[0] != want {
		t.Errorf("declared %v, want %q", got, want)
	}

	code, resp = send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"repository","repository":"acme/api","file":".envrc","confirm":true}`)
	if code != http.StatusCreated || !declared(t, resp).Confirmed {
		t.Errorf("a confirmed .envrc: %d %s, want it declared confirmed", code, resp)
	}

	for name, c := range map[string]struct {
		body string
		code int
	}{
		"nothing reaches it": {`{"scope":"repository","repository":"acme/nobody","env":"A"}`, http.StatusNotFound},
		"an organisation's":  {`{"scope":"organisation","repository":"acme/api","env":"A"}`, http.StatusForbidden},
		"naming others": {`{"scope":"repository","repository":"acme/api","repositories":["acme/web"],"env":"A"}`,
			http.StatusBadRequest},
		"no scope": {`{"repository":"acme/api","env":"A"}`, http.StatusBadRequest},
		"a stray bracket after the object": {`{"scope":"repository","repository":"acme/api","env":"B"}}`,
			http.StatusBadRequest},
		"two objects": {`{"scope":"repository","repository":"acme/api","env":"B"}{}`, http.StatusBadRequest},
	} {
		code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", c.body)
		if code != c.code {
			t.Errorf("%s: %d %s, want %d", name, code, resp, c.code)
		}

		if strings.Contains(string(resp), "nobody") {
			t.Errorf("%s: the refusal quotes the request: %s", name, resp)
		}
	}

	if got := f.saw("declare"); len(got) != 2 {
		t.Errorf("refused requests declared: %v", got)
	}
}

// AN OWNER'S SECRET IS THE PERSON'S OWN, by GitHub's id for them, and reaches only
// repositories of one organisation that GitHub says they may write to, recorded by
// GitHub's ids.
func TestAnOwnersSecretReachesOnlyWhatTheyMayWriteTo(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)
	body := `{"scope":"owner","repositories":["acme/api","acme/web"],"file":"api/.env"}`

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body); code !=
		http.StatusForbidden || len(f.saw("declare")) != 0 {
		t.Fatalf("a repository they may not write to answered %d, declared %v", code, f.saw("declare"))
	}

	if want := fmt.Sprintf("owner %d:%d file api/.env", acmeOrg, me); len(f.refusals) != 1 ||
		!strings.HasPrefix(f.refusals[0], want) {
		t.Errorf("the refusal recorded %v, want one beginning %q", f.refusals, want)
	}

	f.writers[me][webRepo] = true

	code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body)
	if code != http.StatusCreated {
		t.Fatalf("a writer of both: %d %s", code, resp)
	}

	d := declared(t, resp)
	if d.Scope != "owner" || !slices.Equal(names(d), []string{"Acme/API", "Acme/web"}) ||
		d.Repositories[0].ID != apiRepo {
		t.Errorf("the declaration answered %+v", d)
	}

	if got := ids(f.reach[d.ID]); !slices.Equal(got, []int64{apiRepo, webRepo}) {
		t.Errorf("the reach recorded ids %v, want GitHub's %v", got, []int64{apiRepo, webRepo})
	}

	if got := f.saw("declare"); len(got) != 1 || got[0] != fmt.Sprintf("declare owner %d:%d octocat api/.env by "+
		"github octocat (1001)", acmeOrg, me) {
		t.Errorf("declared %v", got)
	}

	// ONE REPOSITORY NAMED TWICE is reached once and proved once.
	before := len(f.saw("writer"))

	code, resp = send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"owner","repositories":["acme/api","Acme/API"],"env":"TWICE"}`)
	if code != http.StatusCreated || len(f.reach[declared(t, resp).ID]) != 1 || len(f.saw("writer"))-before != 1 {
		t.Errorf("a repository named twice: %d %s, reach %v, %d proofs", code, resp, f.reach[declared(t, resp).ID],
			len(f.saw("writer"))-before)
	}

	// SIXTEEN REPOSITORIES ARE THE BOUND, and seventeen past it.
	names := make([]string, 0, 17)
	for i := range 17 {
		f.writers[me][int64(5000+i)] = true
		names = append(names, fmt.Sprintf(`"acme/r%d"`, i))
	}

	if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"owner","env":"SIXTEEN","repositories":[`+strings.Join(names[:16], ",")+`]}`); code !=
		http.StatusCreated {
		t.Errorf("sixteen repositories: %d %s", code, resp)
	}

	for name, b := range map[string]string{
		"seventeen":         `{"scope":"owner","env":"A","repositories":[` + strings.Join(names, ",") + `]}`,
		"two organisations": `{"scope":"owner","repositories":["acme/api","other/repo"],"env":"A"}`,
		"no repositories":   `{"scope":"owner","repositories":[],"env":"A"}`,
		"one repository named": `{"scope":"owner","repository":"acme/api","repositories":["acme/api"],` +
			`"env":"A"}`,
	} {
		if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", b); code !=
			http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}
}

// A NAME THE RULES REFUSE is refused before GitHub is asked, in billet's words for
// the rule, quoting nothing the request wrote.
func TestANameTheRulesRefuseIsRefusedBeforeGitHubIsAsked(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)

	for b, words := range map[string]string{
		`{"scope":"repository","repository":"acme/api","env":"LD_PRELOAD"}`:             "reserved",
		`{"scope":"repository","repository":"acme/api","file":".git/hooks/pre-commit"}`: "never in .git",
		`{"scope":"repository","repository":"acme/api","file":".envrc"}`:                "declare it with confirm",
		`{"scope":"repository","repository":"acme/api","env":"A","file":"b"}`:           "exactly one of env and file",
		`{"scope":"repository","repository":"acme/api"}`:                                "exactly one of env and file",
	} {
		code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", b)
		if code != http.StatusBadRequest || !strings.Contains(errorBody(t, resp).Message, words) {
			t.Errorf("%s: %d %s, want 400 saying %q", b, code, resp, words)
		}

		for _, quoted := range []string{"LD_PRELOAD", ".git/hooks", ".envrc"} {
			if strings.Contains(string(resp), quoted) {
				t.Errorf("%s: the refusal quotes %q: %s", b, quoted, resp)
			}
		}
	}

	if got := f.saw(""); len(got) != 0 {
		t.Errorf("GitHub or the ledger was asked: %v", got)
	}
}

// ANOTHER PERSON'S SECRET, A REPOSITORY'S WHOSE ADMIN GITHUB DOES NOT SAY THEY ARE, ONE
// WHOSE REPOSITORY NOTHING REACHES NOW, AND ONE OF A SCOPE NO PERSON HOLDS, DO NOT
// EXIST; GitHub not answering is could-not-tell, never that. A write GitHub refused
// on a repository's is recorded against it.
func TestAnotherPersonsSecretDoesNotExist(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)

	theirs := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, 2002), Target: "env", Name: "A"})
	repo := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Acme/API",
		Target: "env", Name: "B"})
	gone := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(42), ScopeName: "acme/gone",
		Target: "env", Name: "C"})
	org := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Organisation(acmeOrg), Target: "env", Name: "D"})
	renamed := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(elseRepo + 100),
		ScopeName: "Acme/else", Target: "env", Name: "E"})

	for _, id := range []string{theirs, repo, gone, org, strings.Repeat("f", 32)} {
		for _, r := range []struct{ method, pattern, suffix, body string }{
			{http.MethodGet, "/api/v1/secrets/{id}", "", ""},
			{http.MethodDelete, "/api/v1/secrets/{id}", "", ""},
			{http.MethodPut, "/api/v1/secrets/{id}/value", "/value", `{"value":"v"}`},
			{http.MethodPut, "/api/v1/secrets/{id}/repositories", "/repositories", `{"keep":[]}`},
		} {
			code, resp := send(t, a, g, r.method, r.pattern, "/api/v1/secrets/"+id+r.suffix, r.body)
			if code != http.StatusNotFound || errorBody(t, resp).Message != "no such workspace secret" {
				t.Errorf("%s %s: %d %s, want 404", r.method, id, code, resp)
			}
		}
	}

	if got := append(append(f.saw("value"), f.saw("remove")...), f.saw("access")...); len(got) != 0 {
		t.Errorf("another's secret was acted on: %v", got)
	}

	// THE THREE WRITES ON THE REPOSITORY'S GITHUB REFUSED are recorded against it;
	// the read is not.
	want := fmt.Sprintf("repository %d env B by github octocat (1001): GitHub does not say you are an admin of "+
		"Acme/API", apiRepo)
	if len(f.refusals) != 3 || f.refusals[0] != want {
		t.Errorf("recorded %v, want three of %q", f.refusals, want)
	}

	// AN ID THAT IS NO SECRET'S is never looked up.
	before := len(f.saw("get"))
	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/NOT-AN-ID", ""); code !=
		http.StatusNotFound || len(f.saw("get")) != before {
		t.Errorf("an id that is no secret's: %d, looked up %d times", code, len(f.saw("get"))-before)
	}

	// A REPOSITORY GITHUB NOW ANSWERS UNDER ANOTHER ID is not the one declared for.
	f.admins[me] = map[int64]bool{elseRepo: true, elseRepo + 100: true}
	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+renamed, ""); code !=
		http.StatusServiceUnavailable {
		t.Errorf("a repository answered under another id: %d, want 503", code)
	}

	f.proofErr = errors.New("GitHub did not answer")
	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+repo, ""); code !=
		http.StatusServiceUnavailable {
		t.Errorf("a repository's secret GitHub could not be asked about: %d, want 503", code)
	}
}

// ONE'S OWN SECRET IS READ WITH ITS REACH, AND REMOVED: the removal reaches the
// backend in the person's name, and a removed secret takes no further write.
func TestAnOwnSecretIsReadAndRemoved(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)
	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), ScopeName: "octocat",
		Target: "env", Name: "MINE"}, alloc.SecretRepository{ID: apiRepo, Name: "Acme/API"})

	code, resp := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+id, "")
	if d := declared(t, resp); code != http.StatusOK || d.Name != "MINE" ||
		!slices.Equal(names(d), []string{"Acme/API"}) || d.Repositories[0].ID != apiRepo {
		t.Errorf("read one's own: %d %s", code, resp)
	}

	code, resp = send(t, a, g, http.MethodDelete, "/api/v1/secrets/{id}", "/api/v1/secrets/"+id, "")
	if d := declared(t, resp); code != http.StatusOK || d.RemovedAt != "2026-12-01T01:00:00Z" || d.ValueState != "unset" {
		t.Errorf("remove one's own: %d %s, want it answered as the removal left it", code, resp)
	}

	if got := f.saw("remove"); !slices.Equal(got, []string{"remove " + id + " by github octocat (1001)"}) {
		t.Errorf("removed %v", got)
	}

	if got := len(f.saw("admin")) + len(f.saw("writer")) + len(f.saw("resolve")); got != 0 {
		t.Errorf("reading and removing one's own asked GitHub %d times", got)
	}

	for _, r := range []struct{ method, pattern, suffix, body string }{
		{http.MethodDelete, "/api/v1/secrets/{id}", "", ""},
		{http.MethodPut, "/api/v1/secrets/{id}/value", "/value", `{"value":"v"}`},
		{http.MethodPut, "/api/v1/secrets/{id}/repositories", "/repositories", `{"keep":[]}`},
	} {
		if code, _ := send(t, a, g, r.method, r.pattern, "/api/v1/secrets/"+id+r.suffix, r.body); code !=
			http.StatusNotFound {
			t.Errorf("%s on a removed secret: %d, want 404", r.method, code)
		}
	}

	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+id, ""); code !=
		http.StatusOK {
		t.Errorf("reading a removed secret: %d, want it answered", code)
	}
}

// A VALUE IS SET AS ITS BYTES, text or base64, never answered, and answered at the
// version this request recorded; one past its target's bound, not one encoding, or
// absent, never reaches the backend.
func TestAValueIsSetAndNeverAnswered(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)

	env := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Acme/API",
		Target: workspacesecret.TargetEnv, Name: "API_KEY"})
	file := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: workspacesecret.TargetFile,
		Name: "creds.bin"})

	code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+env+"/value",
		`{"value":"s3cret-value"}`)
	if code != http.StatusOK || strings.Contains(string(resp), "s3cret") {
		t.Fatalf("a text value: %d %s", code, resp)
	}

	if d := declared(t, resp); d.Version != 1 || d.ValueState != "current" {
		t.Errorf("the answer is %+v, want version 1, the one recorded, current", d)
	}

	bin := []byte{0, 1, 2, 0xff, '\n'}
	if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+file+"/value",
		`{"value":"`+base64.StdEncoding.EncodeToString(bin)+`","encoding":"base64"}`); code != http.StatusOK {
		t.Fatalf("a base64 value: %d %s", code, resp)
	}

	f.mu.Lock()
	gotEnv, gotFile := string(f.values[env]), f.values[file]
	f.mu.Unlock()

	if gotEnv != "s3cret-value" || !slices.Equal(gotFile, bin) {
		t.Errorf("the backend was given %q and %v", gotEnv, gotFile)
	}

	if got := f.saw("value " + env); len(got) != 1 || got[0] != "value "+env+" by github octocat (1001)" {
		t.Errorf("the value was recorded as %v", got)
	}

	for name, b := range map[string]string{
		"past an env bound": `{"value":"` + strings.Repeat("x", workspacesecret.MaxEnvValue+1) + `"}`,
		"bad base64":        `{"value":"@@@","encoding":"base64"}`,
		"another encoding":  `{"value":"x","encoding":"hex"}`,
		"another member":    `{"value":"x","name":"y"}`,
		"no value":          `{}`,
		"a null value":      `{"value":null}`,
		"a null body":       `null`,
	} {
		if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+env+"/value",
			b); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}

	if got := f.saw("value " + env); len(got) != 1 {
		t.Errorf("a refused value reached the backend: %v", got)
	}

	// BASE64 WITH BITS PAST ITS BYTES, OR LINE BREAKS, decodes leniently to a value
	// nobody wrote.
	for _, v := range []string{"AAF=", `AA\nE=`, `AA\r\nE=`} {
		if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+file+"/value",
			`{"value":"`+v+`","encoding":"base64"}`); code != http.StatusBadRequest {
			t.Errorf("base64 %q: %d %s, want 400", v, code, resp)
		}
	}

	if got := f.saw("value " + file); len(got) != 1 {
		t.Errorf("a refused file value reached the backend: %v", got)
	}

	// AN EMPTY VALUE IS ONE SOMEBODY CHOSE.
	if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+file+"/value",
		`{"value":""}`); code != http.StatusOK {
		t.Errorf("an empty value: %d %s", code, resp)
	}

	f.mu.Lock()
	empty, ok := f.values[file]
	f.mu.Unlock()

	if !ok || len(empty) != 0 {
		t.Errorf("the empty value reached the backend as %v (%v)", empty, ok)
	}
}

// AN OWNER'S REACH CHANGES ONLY AGAINST WHAT WAS PROVED: what it keeps is kept by
// GitHub's id without asking GitHub, an addition is proved and its refusal recorded,
// keeping none reaches none, and the backend is told the reach the change was
// proved against.
func TestAnOwnersReachProvesOnlyWhatItAdds(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{webRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)

	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "MINE"}, alloc.SecretRepository{ID: apiRepo, Name: "Acme/API"})
	reach := "/api/v1/secrets/" + id + "/repositories"
	const pattern = "/api/v1/secrets/{id}/repositories"

	code, resp := send(t, a, g, http.MethodPut, pattern, reach, fmt.Sprintf(`{"keep":[%d],"add":["acme/web"]}`, apiRepo))
	if code != http.StatusOK {
		t.Fatalf("widen: %d %s", code, resp)
	}

	if got := f.saw("writer"); !slices.Equal(got, []string{fmt.Sprintf("writer %d %d", webRepo, me)}) {
		t.Errorf("widening proved %v, want only the added repository", got)
	}

	if got := f.saw("resolve"); !slices.Equal(got, []string{"resolve acme/web"}) {
		t.Errorf("widening resolved %v, want only the added repository", got)
	}

	if d := declared(t, resp); !slices.Equal(names(d), []string{"Acme/web", "Acme/API"}) || d.Version != 77 {
		t.Errorf("the reach answered %v at version %d, want the ledger's", d.Repositories, d.Version)
	}

	if got := ids(f.reach[id]); !slices.Equal(got, []int64{apiRepo, webRepo}) {
		t.Errorf("the reach recorded %v", got)
	}

	if got := f.saw("access"); !slices.Equal(got, []string{fmt.Sprintf("access %s from [%d] by github octocat (1001)",
		id, apiRepo)}) {
		t.Errorf("the change was recorded as %v, want it against the reach it was proved from", got)
	}

	if code, resp := send(t, a, g, http.MethodPut, pattern, reach, `{"keep":[],"add":["acme/else"]}`); code !=
		http.StatusForbidden {
		t.Errorf("a repository they may not write to: %d %s, want 403", code, resp)
	}

	if want := fmt.Sprintf("owner %d:%d env MINE by github octocat (1001): ", acmeOrg, me); len(f.refusals) != 1 ||
		!strings.HasPrefix(f.refusals[0], want) {
		t.Errorf("the refusal recorded %v, want one beginning %q", f.refusals, want)
	}

	if code, _ := send(t, a, g, http.MethodPut, pattern, reach, `{"keep":[],"add":["other/repo"]}`); code !=
		http.StatusBadRequest {
		t.Errorf("a repository of another organisation: %d, want 400", code)
	}

	// AN ID IT DOES NOT REACH IS KEPT AS NOTHING, answered as any other.
	if code, _ := send(t, a, g, http.MethodPut, pattern, reach, fmt.Sprintf(`{"keep":[%d,%d,42]}`, apiRepo,
		webRepo)); code != http.StatusOK || !slices.Equal(ids(f.reach[id]), []int64{apiRepo, webRepo}) {
		t.Errorf("keeping an id it does not reach: %d, reach %v, want it ignored", code, ids(f.reach[id]))
	}

	// A NAME TAKEN SINCE BY ANOTHER REPOSITORY is that other repository: named, it
	// is proved as an addition, never kept as the one the name used to be.
	f.repos["acme/api"] = api.SecretRepository{ID: apiRepo + 1000, OwnerID: acmeOrg, Name: "Acme/API"}

	if code, _ := send(t, a, g, http.MethodPut, pattern, reach, fmt.Sprintf(`{"keep":[%d,%d],"add":["acme/api"]}`,
		apiRepo, webRepo)); code != http.StatusForbidden || slices.Contains(ids(f.reach[id]), apiRepo+1000) {
		t.Errorf("a reused name: %d, reach %v, want it proved and refused", code, ids(f.reach[id]))
	}

	// A REPOSITORY KEPT AND ADDED BY NAME IS PROVED all the same: an answer that
	// skipped the proof for what the reach holds would tell which ids it holds.
	delete(f.writers[me], webRepo)

	if code, _ := send(t, a, g, http.MethodPut, pattern, reach, fmt.Sprintf(`{"keep":[%d,%d],"add":["acme/web"]}`,
		apiRepo, webRepo)); code != http.StatusForbidden {
		t.Errorf("a kept repository added by name, which they may not write to: %d, want 403", code)
	}

	f.writers[me][webRepo] = true

	// NARROWING asks GitHub nothing, and a missing keep is no list.
	before := len(f.saw("resolve")) + len(f.saw("writer"))

	if code, resp := send(t, a, g, http.MethodPut, pattern, reach, fmt.Sprintf(`{"keep":[%d]}`, webRepo)); code !=
		http.StatusOK || !slices.Equal(ids(f.reach[id]), []int64{webRepo}) {
		t.Errorf("narrow: %d %s, reach %v", code, resp, ids(f.reach[id]))
	}

	if code, resp := send(t, a, g, http.MethodPut, pattern, reach, `{"keep":[]}`); code != http.StatusOK ||
		len(f.reach[id]) != 0 {
		t.Errorf("narrow to none: %d %s, reach %v", code, resp, f.reach[id])
	}

	if after := len(f.saw("resolve")) + len(f.saw("writer")); after != before {
		t.Errorf("narrowing asked GitHub %d times", after-before)
	}

	for _, b := range []string{`{}`, `{"keep":null}`, `{"add":["acme/web"]}`} {
		if code, _ := send(t, a, g, http.MethodPut, pattern, reach, b); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", b, code)
		}
	}

	// A REPOSITORY'S SECRET HAS NO REACH TO CHANGE.
	f.admins[me] = map[int64]bool{apiRepo + 1000: true}
	repo := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo + 1000), ScopeName: "Acme/API",
		Target: "env", Name: "R"})

	if code, _ := send(t, a, g, http.MethodPut, pattern, "/api/v1/secrets/"+repo+"/repositories",
		`{"keep":[]}`); code != http.StatusBadRequest {
		t.Errorf("a repository's secret's reach: %d, want 400", code)
	}
}

// THE BACKEND'S OWN REFUSALS ARE ANSWERED AS IT WORDED THEM, and anything else it
// says is could-not-tell.
func TestTheBackendsRefusalsAreAnsweredAsWorded(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)
	body := `{"scope":"repository","repository":"acme/api","env":"API_KEY"}`

	f.actErr = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "API_KEY is declared"}

	if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body); code !=
		http.StatusConflict || errorBody(t, resp).Message != "API_KEY is declared" {
		t.Errorf("a worded refusal: %d %s", code, resp)
	}

	f.actErr = errors.New("the ledger did not answer")

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body); code !=
		http.StatusServiceUnavailable {
		t.Errorf("anything else: %d, want 503", code)
	}
}

// A LISTING SHOWS THE PERSON'S OWN, and a repository's only to its proved admin,
// whatever the backend answered, asking for exactly those two scopes.
func TestAListingShowsOnlyWhatThePersonMaySee(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)

	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})
	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(otherOrg, me), Target: "env", Name: "ELSEWHERE"})
	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, 2002), Target: "env", Name: "THEIRS"})
	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Acme/API", Target: "env",
		Name: "REPOS"})
	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(webRepo), ScopeName: "Acme/web", Target: "env",
		Name: "WEBS"})

	names := func() ([]string, bool) {
		t.Helper()

		code, resp := send(t, a, g, http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", "")
		if code != http.StatusOK {
			t.Fatalf("list: %d %s", code, resp)
		}

		var list api.SecretList
		if err := json.Unmarshal(resp, &list); err != nil {
			t.Fatal(err)
		}

		var out []string
		for _, s := range list.Secrets {
			out = append(out, s.Name)
		}
		slices.Sort(out)

		return out, list.RepositoryAdmin
	}

	if got, admin := names(); !slices.Equal(got, []string{"MINE"}) || admin {
		t.Errorf("a writer sees %v (admin %v), want only their own", got, admin)
	}

	f.admins[me] = map[int64]bool{apiRepo: true}

	if got, admin := names(); !slices.Equal(got, []string{"MINE", "REPOS"}) || !admin {
		t.Errorf("an admin sees %v (admin %v), want their own and the repository's", got, admin)
	}

	if got := f.saw("list"); !slices.Equal(got, []string{
		fmt.Sprintf("list owner %d:%d", acmeOrg, me),
		fmt.Sprintf("list owner %d:%d", acmeOrg, me), fmt.Sprintf("list repository %d", apiRepo),
	}) {
		t.Errorf("listed %v", got)
	}

	f.proofErr = errors.New("GitHub did not answer")
	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", ""); code !=
		http.StatusServiceUnavailable {
		t.Errorf("could-not-tell answered %d, want 503", code)
	}

	for _, q := range []string{"", "?repository=a/b&repository=c/d"} {
		if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets", "/api/v1/secrets"+q, ""); code !=
			http.StatusBadRequest {
			t.Errorf("list %q answered %d, want 400", q, code)
		}
	}
}

// THE VALUE ROUTE ALONE READS PAST THE EDGE'S DEFAULT, for a secret's id, and far
// enough for the largest file value, base64'd.
func TestOnlyTheValueRouteReadsALargeBody(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("a", 32)

	if got := api.BodyLimit(http.MethodPut, "/api/v1/secrets/"+id+"/value"); got != api.MaxSecretValueBody {
		t.Errorf("the value route reads %d", got)
	}

	if need := int64(base64.StdEncoding.EncodedLen(workspacesecret.MaxFileValue)) + 64; api.MaxSecretValueBody < need {
		t.Errorf("the value route reads %d, and the largest file value needs %d", api.MaxSecretValueBody, need)
	}

	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/secrets/" + id + "/value"},
		{http.MethodPut, "/api/v1/secrets/" + id + "/repositories"},
		{http.MethodPut, "/api/v1/secrets//value"},
		{http.MethodPut, "/api/v1/secrets/not-a-secret-id/value"},
		{http.MethodPut, "/api/v1/secrets/" + strings.Repeat("A", 32) + "/value"},
		{http.MethodPut, "/api/v1/secrets/" + id + "/value/x"},
		{http.MethodPut, "x/api/v1/secrets/" + id + "/value"},
		{http.MethodPut, "/api/v1/workspaces/" + id + "/value"},
		{http.MethodPut, "/api/v1/secrets%2F" + id + "/value"},
		{http.MethodPut, "/api/v1/secrets/" + id + "%2Fvalue"},
	} {
		if got := api.BodyLimit(c.method, c.path); got != 0 {
			t.Errorf("%s %s reads %d, want the edge's default", c.method, c.path, got)
		}
	}
}
