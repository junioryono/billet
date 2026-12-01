package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// stepClock is a clock a test moves.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *stepClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func secretsAPIAt(t *testing.T, s api.Secrets, c *stepClock) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, nil, s, c.Now)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// ONE PERSON'S REQUESTS ARE BOUNDED A MINUTE, and the refusals they record an hour:
// past either the request is refused unasked, or the refusal answered unrecorded;
// another person is not held by the first's; and the next minute serves again.
func TestOnePersonsRequestsAndRecordedRefusalsAreBounded(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	c := &stepClock{t: now}
	a := secretsAPIAt(t, f, c)
	g := seesAcme(t)
	mine := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})
	get := func(g *webauth.Grant) int {
		code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+mine, "")

		return code
	}

	for range 31 {
		if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			`{"scope":"repository","repository":"acme/api","env":"API_KEY"}`); code != http.StatusForbidden {
			t.Fatalf("a refused declaration: %d %s", code, resp)
		}
	}

	if len(f.refusals) != 30 {
		t.Errorf("31 refusals recorded %d, want the hour's 30", len(f.refusals))
	}

	for i := range 29 {
		if code := get(g); code != http.StatusOK {
			t.Fatalf("request %d of the minute: %d", 32+i, code)
		}
	}

	asked := len(f.saw(""))

	if code := get(g); code != http.StatusTooManyRequests || len(f.saw("")) != asked {
		t.Errorf("the sixty-first request: %d, asked the backend %d times", code, len(f.saw(""))-asked)
	}

	other := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "hubot", SubjectID: "2002", SessionID: lease(996)}, webauth.NewScope([]string{"acme"}, nil),
		now.Add(time.Hour))
	t.Cleanup(other.End)

	if code, _ := send(t, a, other, http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api",
		""); code != http.StatusOK {
		t.Errorf("another person: %d, want 200", code)
	}

	c.add(time.Minute)

	if code := get(g); code != http.StatusOK {
		t.Errorf("the next minute: %d, want 200", code)
	}

	// THE HOUR'S REFUSALS ARE STILL SPENT a minute later.
	send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"repository","repository":"acme/api","env":"API_KEY"}`)

	if len(f.refusals) != 30 {
		t.Errorf("a refusal past the hour's budget was recorded: %d", len(f.refusals))
	}
}

// ONE PERSON'S READS OF GITHUB ARE BOUNDED A MINUTE, however few requests carry them:
// two declarations of 16 repositories each spend the minute's 64, and a third is
// refused before GitHub is asked.
func TestOnePersonsReadsOfGitHubAreBounded(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	c := &stepClock{t: now}
	a := secretsAPIAt(t, f, c)
	g := seesAcme(t)

	repos := make([]string, 0, 16)
	f.writers[me] = map[int64]bool{}

	for i := range 16 {
		f.writers[me][int64(5000+i)] = true
		repos = append(repos, fmt.Sprintf(`"acme/r%d"`, i))
	}

	declare := func(name string) int {
		code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			`{"scope":"owner","env":"`+name+`","repositories":[`+strings.Join(repos, ",")+`]}`)

		return code
	}

	for _, name := range []string{"ONE", "TWO"} {
		if code := declare(name); code != http.StatusCreated {
			t.Fatalf("declaration %s: %d", name, code)
		}
	}

	asked := len(f.saw("resolve")) + len(f.saw("writer"))

	if code := declare("THREE"); code != http.StatusTooManyRequests {
		t.Errorf("a third declaration in the minute: %d, want 429", code)
	}

	if after := len(f.saw("resolve")) + len(f.saw("writer")); after != asked {
		t.Errorf("a refused declaration asked GitHub %d times", after-asked)
	}

	c.add(time.Minute)

	if code := declare("FOUR"); code != http.StatusCreated {
		t.Errorf("the next minute: %d, want 201", code)
	}
}

// countingBody counts what is read of it.
type countingBody struct {
	r    io.Reader
	mu   sync.Mutex
	read int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)

	b.mu.Lock()
	b.read += n
	b.mu.Unlock()

	return n, err
}

// AN EXHAUSTED PERSON'S BODY IS NEVER READ: the request is refused at the door.
func TestAnExhaustedPersonsBodyIsNeverRead(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPIAt(t, f, &stepClock{t: now})
	g := seesAcme(t)
	mine := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})

	for range 60 {
		send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+mine, "")
	}

	body := &countingBody{r: strings.NewReader(`{"value":"` + strings.Repeat("x", 1<<16) + `"}`)}
	req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodPut,
		"/api/v1/secrets/"+mine+"/value", body)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests || body.read != 0 {
		t.Errorf("an exhausted person's value: %d, %d bytes read", rec.Code, body.read)
	}
}

// AN ISSUER'S SESSION TOUCHES NO SECRET, even linked to the GitHub account whose
// secret it names: what it sees is its issuer's grant, not what that account sees.
func TestAnIssuersSessionTouchesNoSecret(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	mine := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})

	linked := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp",
		Subject: "u-1", SessionID: lease(995), LinkedID: "1001", LinkedLogin: "octocat"},
		webauth.NewScope([]string{"acme"}, nil), now.Add(time.Hour))
	t.Cleanup(linked.End)

	for _, r := range secretRoutes(mine) {
		code, body := send(t, a, linked, r.method, r.pattern, r.target, r.body)
		if code != http.StatusForbidden || !strings.Contains(errorBody(t, body).Message, "signed in with GitHub") {
			t.Errorf("%s %s with an issuer's session: %d %s", r.method, r.target, code, body)
		}
	}

	if got := f.saw(""); len(got) != 0 {
		t.Errorf("an issuer's session reached the backend: %v", got)
	}
}

// A BODY IS READ AS ITS MEMBERS ARE SPELLED, ONCE EACH: a member named again, or in
// another case, would let a later one replace the first, and writes nothing.
func TestABodyIsReadAsItsMembersAreSpelled(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)
	mine := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"})

	for _, b := range []string{
		`{"value":"kept","VALUE":""}`, `{"value":"kept","value":""}`, `{"Value":"x"}`, `{"value":"x","encoding":"text","encoding":"base64"}`,
		`[]`, `"value"`,
	} {
		if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+mine+"/value",
			b); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", b, code, resp)
		}
	}

	if got := f.saw("value"); len(got) != 0 {
		t.Errorf("an ambiguous body wrote %v", got)
	}

	if code, _ := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+mine+"/value",
		`{"value":"ok","encoding":"text"}`); code != http.StatusOK {
		t.Errorf("a body as spelled: %d, want 200", code)
	}
}

// A REMOVED REPOSITORY'S SECRET TAKES NO WRITE, refused before GitHub is asked, so a
// GitHub that cannot answer, or says no, neither delays the answer nor fills the
// audit.
func TestARemovedRepositorysSecretTakesNoWriteBeforeGitHub(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.proofErr = fmt.Errorf("GitHub did not answer")
	a := secretsAPI(t, f)
	g := seesAcme(t)
	gone := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Acme/API",
		Target: "env", Name: "GONE", RemovedAt: "2026-12-01T00:00:00Z"})

	for _, r := range []struct{ method, pattern, suffix, body string }{
		{http.MethodDelete, "/api/v1/secrets/{id}", "", ""},
		{http.MethodPut, "/api/v1/secrets/{id}/value", "/value", `{"value":"v"}`},
		{http.MethodPut, "/api/v1/secrets/{id}/repositories", "/repositories", `{"keep":[]}`},
	} {
		if code, resp := send(t, a, g, r.method, r.pattern, "/api/v1/secrets/"+gone+r.suffix, r.body); code !=
			http.StatusNotFound {
			t.Errorf("%s on a removed repository's secret: %d %s, want 404", r.method, code, resp)
		}
	}

	if got := len(f.saw("resolve")) + len(f.saw("admin")); got != 0 || len(f.refusals) != 0 {
		t.Errorf("GitHub was asked %d times and %d refusals recorded", got, len(f.refusals))
	}
}

// WHAT A REQUEST MUST GIVE IS NEVER NULL in the document, so a client generated from
// it never sends a body the route refuses.
func TestARequestsRequiredMembersAreNeverNullInTheDocument(t *testing.T) {
	t.Parallel()

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}

	for schema, member := range map[string]string{"api.SecretValueBody": "value", "api.SecretRepositoriesBody": "keep"} {
		s, ok := doc.Components.Schemas[schema]
		if !ok {
			t.Errorf("the document has no %s", schema)

			continue
		}

		if p := string(s.Properties[member]); p == "" || strings.Contains(p, "null") {
			t.Errorf("%s.%s is %s, want it present and never null", schema, member, p)
		}

		if !strings.Contains(strings.Join(s.Required, ","), member) {
			t.Errorf("%s.%s is not required: %v", schema, member, s.Required)
		}
	}
}
