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
// proofs it answers, and a ledger, counting what was asked.
type fakeSecrets struct {
	mu sync.Mutex
	// repos is every repository GitHub knows, by the lowercase name asked.
	repos map[string]api.SecretRepository
	// admins and writers are the repository ids each user is proved for; proofErr,
	// when set, is every proof's answer.
	admins, writers map[int64]map[int64]bool
	proofErr        error
	rows            map[string]alloc.WorkspaceSecret
	reach           map[string][]alloc.SecretRepository
	// asked records every proof and act, in order; values every value set.
	asked    []string
	values   map[string][]byte
	refusals []string
	next     int
}

func newFakeSecrets() *fakeSecrets {
	return &fakeSecrets{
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
	f.next++
	id := fmt.Sprintf("%032x", f.next)
	s := alloc.WorkspaceSecret{ID: id, Scope: req.Scope, ScopeName: req.ScopeName, Target: req.Target, Name: req.Name,
		Confirmed: req.Confirmed, Source: alloc.SecretFromBillet, ValueState: alloc.SecretUnset, DeclaredBy: req.By,
		DeclaredAt: "2026-12-01T00:00:00Z"}
	f.rows[id] = s
	f.reach[id] = req.Repositories
	f.asked = append(f.asked, "declare "+req.Scope.String()+" "+req.ScopeName+" "+req.Name+" by "+req.By)

	return s, nil
}

func (f *fakeSecrets) Get(_ context.Context, id string) (alloc.WorkspaceSecret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.rows[id]
	if !ok {
		return alloc.WorkspaceSecret{}, api.ErrNoSecret
	}

	return s, nil
}

func (f *fakeSecrets) Repositories(_ context.Context, id string) ([]alloc.SecretRepository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.reach[id]), nil
}

// List answers EVERY row, whoever's: the API must keep what the person may see.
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
	f.values[id] = v.Reveal()
	s := f.rows[id]
	s.Version++
	s.ValueState = alloc.SecretCurrent
	f.rows[id] = s

	return s.Version, nil
}

func (f *fakeSecrets) Remove(_ context.Context, id, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "remove "+id+" by "+by)
	s := f.rows[id]
	s.RemovedAt = "2026-12-01T01:00:00Z"
	f.rows[id] = s

	return nil
}

func (f *fakeSecrets) SetRepositories(_ context.Context, id string, repos []alloc.SecretRepository, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "access "+id+" by "+by)
	f.reach[id] = repos

	return nil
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

	a, err := api.New(&fakeJobs{}, nil, s, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	return a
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

// A TOKEN BILLET MINTED TOUCHES NO SECRET, and an edge with no secrets offers none.
func TestATokenGrantTouchesNoSecret(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	tok := person(t, lease(7), webauth.ScopeWorkspaces)

	for _, r := range []struct{ method, pattern, target, body string }{
		{http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", ""},
		{http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", `{"scope":"repository","repository":"acme/api","env":"A"}`},
		{http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/" + strings.Repeat("a", 32), ""},
		{http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/" + strings.Repeat("a", 32) + "/value",
			`{"value":"v"}`},
	} {
		code, body := send(t, a, tok, r.method, r.pattern, r.target, r.body)
		if code != http.StatusForbidden || !strings.Contains(string(body), "session") {
			t.Errorf("%s %s with a token: %d %s, want 403", r.method, r.target, code, body)
		}
	}

	if got := f.saw(""); len(got) != 0 {
		t.Errorf("a token's requests reached the backend: %v", got)
	}

	code, _ := send(t, secretsAPI(t, nil), person(t, ""), http.MethodGet, "/api/v1/secrets",
		"/api/v1/secrets?repository=acme/api", "")
	if code != http.StatusNotImplemented {
		t.Errorf("an edge with no secrets answered %d, want 501", code)
	}
}

// A REPOSITORY'S SECRET IS DECLARED ONLY BY AN ADMIN GITHUB PROVES, under GitHub's
// ids and canonical name, never the request's spelling; a refusal is recorded and
// could-not-tell is neither recorded nor declared.
func TestARepositorysSecretIsDeclaredOnlyByAProvedAdmin(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := person(t, "")
	body := `{"scope":"repository","repository":"acme/API","env":"API_KEY"}`

	code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", body)
	if code != http.StatusForbidden || len(f.saw("declare")) != 0 {
		t.Fatalf("a writer who is no admin: %d %s, declared %v", code, resp, f.saw("declare"))
	}

	if want := fmt.Sprintf("repository %d env API_KEY by github octocat (1001): ", apiRepo); len(f.refusals) != 1 ||
		!strings.HasPrefix(f.refusals[0], want) {
		t.Errorf("the refusal recorded %v, want one beginning %q", f.refusals, want)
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
	if d.Scope != "repository" || d.Repository != "Acme/API" || d.Name != "API_KEY" || d.ValueState != "unset" {
		t.Errorf("the declaration answered %+v", d)
	}

	want := fmt.Sprintf("declare repository %d Acme/API API_KEY by github octocat (1001)", apiRepo)
	if got := f.saw("declare"); len(got) != 1 || got[0] != want {
		t.Errorf("declared %v, want %q", got, want)
	}

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"repository","repository":"nobody/here","env":"A"}`); code != http.StatusNotFound {
		t.Errorf("a repository nothing reaches answered %d, want 404", code)
	}

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"organisation","repository":"acme/api","env":"A"}`); code != http.StatusForbidden {
		t.Errorf("an organisation's secret answered %d, want 403", code)
	}
}

// AN OWNER'S SECRET IS THE PERSON'S OWN, by GitHub's id for them, and reaches only
// repositories of one organisation that GitHub says they may write to.
func TestAnOwnersSecretReachesOnlyWhatTheyMayWriteTo(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := person(t, "")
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

	if d := declared(t, resp); d.Scope != "owner" || !slices.Equal(d.Repositories, []string{"Acme/API", "Acme/web"}) {
		t.Errorf("the declaration answered %+v", d)
	}

	if got := f.saw("declare"); len(got) != 1 || !strings.HasPrefix(got[0],
		fmt.Sprintf("declare owner %d:%d octocat ", acmeOrg, me)) {
		t.Errorf("declared %v", got)
	}

	for name, b := range map[string]string{
		"two organisations": `{"scope":"owner","repositories":["acme/api","other/repo"],"env":"A"}`,
		"no repositories":   `{"scope":"owner","repositories":[],"env":"A"}`,
		"too many": `{"scope":"owner","env":"A","repositories":["` +
			strings.Repeat(`acme/api","`, 16) + `acme/api"]}`,
		"one repository named": `{"scope":"owner","repository":"acme/api","repositories":["acme/api"],"env":"A"}`,
	} {
		if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", b); code !=
			http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}
}

// A NAME THE RULES REFUSE is refused before GitHub is asked, in words that quote
// nothing the request wrote.
func TestANameTheRulesRefuseIsRefusedBeforeGitHubIsAsked(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := person(t, "")

	for _, b := range []string{
		`{"scope":"repository","repository":"acme/api","env":"LD_PRELOAD"}`,
		`{"scope":"repository","repository":"acme/api","file":".git/hooks/pre-commit"}`,
		`{"scope":"repository","repository":"acme/api","file":".envrc"}`,
		`{"scope":"repository","repository":"acme/api","env":"A","file":"b"}`,
		`{"scope":"repository","repository":"acme/api"}`,
	} {
		code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", b)
		if code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", b, code, resp)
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

	if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"repository","repository":"acme/api","file":".envrc","confirm":true}`); code != http.StatusCreated {
		t.Errorf("a confirmed .envrc: %d %s", code, resp)
	}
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

// ANOTHER PERSON'S SECRET, AND A REPOSITORY'S WHOSE ADMIN GITHUB DOES NOT SAY THEY
// ARE, DO NOT EXIST; GitHub not answering is could-not-tell, never that.
func TestAnotherPersonsSecretDoesNotExist(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := person(t, "")

	theirs := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, 2002), Target: "env", Name: "A"})
	repo := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Acme/API",
		Target: "env", Name: "B"})
	renamed := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(elseRepo + 100),
		ScopeName: "Acme/else", Target: "env", Name: "C"})

	for _, id := range []string{theirs, repo, strings.Repeat("f", 32), "not-an-id"} {
		for _, r := range []struct{ method, pattern, suffix, body string }{
			{http.MethodGet, "/api/v1/secrets/{id}", "", ""},
			{http.MethodDelete, "/api/v1/secrets/{id}", "", ""},
			{http.MethodPut, "/api/v1/secrets/{id}/value", "/value", `{"value":"v"}`},
		} {
			code, resp := send(t, a, g, r.method, r.pattern, "/api/v1/secrets/"+id+r.suffix, r.body)
			if code != http.StatusNotFound || !strings.Contains(string(resp), "no such workspace secret") {
				t.Errorf("%s %s: %d %s, want 404", r.method, id, code, resp)
			}
		}
	}

	if got := append(f.saw("value"), f.saw("remove")...); len(got) != 0 {
		t.Errorf("another's secret was acted on: %v", got)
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

// A VALUE IS SET AS ITS BYTES, text or base64, and never answered; one past its
// target's bound, or not one encoding, never reaches the backend.
func TestAValueIsSetAndNeverAnswered(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := person(t, "")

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
		t.Errorf("the answer is %+v, want version 1 current", d)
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
	} {
		if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+env+"/value",
			b); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}

	if got := f.saw("value " + env); len(got) != 1 {
		t.Errorf("a refused value reached the backend: %v", got)
	}

	// BASE64 WITH BITS PAST ITS BYTES decodes leniently to a value nobody wrote.
	if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+file+"/value",
		`{"value":"AAF=","encoding":"base64"}`); code != http.StatusBadRequest {
		t.Errorf("non-canonical base64: %d %s, want 400", code, resp)
	}

	if got := f.saw("value " + file); len(got) != 1 {
		t.Errorf("a refused file value reached the backend: %v", got)
	}
}

// NARROWING OR WIDENING AN OWNER'S REACH proves only the repositories it adds, and a
// removal of one's own asks GitHub nothing.
func TestAnOwnersReachProvesOnlyWhatItAdds(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{webRepo: true}
	a := secretsAPI(t, f)
	g := person(t, "")

	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "MINE"}, alloc.SecretRepository{ID: apiRepo, Name: "Acme/API"})

	code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/repositories",
		"/api/v1/secrets/"+id+"/repositories", `{"repositories":["acme/api","acme/web"]}`)
	if code != http.StatusOK {
		t.Fatalf("widen: %d %s", code, resp)
	}

	if got := f.saw("writer"); !slices.Equal(got, []string{fmt.Sprintf("writer %d %d", webRepo, me)}) {
		t.Errorf("widening proved %v, want only the added repository", got)
	}

	if d := declared(t, resp); !slices.Equal(d.Repositories, []string{"Acme/API", "Acme/web"}) {
		t.Errorf("the reach answered %v", d.Repositories)
	}

	if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/repositories",
		"/api/v1/secrets/"+id+"/repositories", `{"repositories":["acme/else"]}`); code != http.StatusForbidden {
		t.Errorf("a repository they may not write to: %d %s, want 403", code, resp)
	}

	if code, _ := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/repositories",
		"/api/v1/secrets/"+id+"/repositories", `{"repositories":["other/repo"]}`); code != http.StatusBadRequest {
		t.Errorf("a repository of another organisation: %d, want 400", code)
	}

	before := len(f.saw("admin")) + len(f.saw("writer"))

	if code, _ := send(t, a, g, http.MethodDelete, "/api/v1/secrets/{id}", "/api/v1/secrets/"+id, ""); code !=
		http.StatusOK {
		t.Errorf("remove one's own: %d", code)
	}

	if after := len(f.saw("admin")) + len(f.saw("writer")); after != before {
		t.Errorf("removing one's own asked GitHub %d times", after-before)
	}
}

// A LISTING SHOWS THE PERSON'S OWN, and a repository's only to its proved admin,
// whatever the backend answered.
func TestAListingShowsOnlyWhatThePersonMaySee(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := person(t, "")

	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})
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

// THE VALUE ROUTE ALONE READS PAST THE EDGE'S DEFAULT, and far enough for the
// largest file value, base64'd.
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
		{http.MethodPut, "/api/v1/secrets/" + id + "/value/x"},
		{http.MethodPut, "/api/v1/workspaces/" + id + "/value"},
	} {
		if got := api.BodyLimit(c.method, c.path); got != 0 {
			t.Errorf("%s %s reads %d, want the edge's default", c.method, c.path, got)
		}
	}
}
