package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// AN OWNER'S SECRET IS ANSWERED WITH ONLY THE REACH THEIR GRANT SEES: an operator may
// give it a reach into a repository its owner never saw, and no answer names it.
func TestAnOwnerSeesOnlyTheReachTheirGrantSees(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{webRepo: true}
	a := secretsAPI(t, f)
	g := octocat(t, nil, []string{"acme/api", "acme/web"})

	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), ScopeName: "octocat",
		Target: "env", Name: "MINE"}, alloc.SecretRepository{ID: apiRepo, Name: "Acme/API"},
		alloc.SecretRepository{ID: 999, Name: "acme/private-thing"})

	code, resp := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+id, "")
	if code != http.StatusOK || strings.Contains(string(resp), "private-thing") || strings.Contains(string(resp), "999") {
		t.Errorf("a read: %d %s, want the unseen repository unnamed", code, resp)
	}

	code, resp = send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/repositories", "/api/v1/secrets/"+id+"/repositories",
		fmt.Sprintf(`{"keep":[%d, 999],"add":["acme/web"]}`, apiRepo))
	if code != http.StatusOK || strings.Contains(string(resp), "private-thing") {
		t.Errorf("a reach change: %d %s, want the unseen repository unnamed", code, resp)
	}

	// IT IS KEPT nonetheless, when its id is named: the owner narrows only what they ask.
	if got := ids(f.reach[id]); !slices.Contains(got, 999) {
		t.Errorf("the reach recorded %v, want the unseen one kept", got)
	}
}

// A REACH CHANGE PAST THE BOUND IS REFUSED BEFORE THE LEDGER IS READ, however many of
// its ids repeat one another.
func TestAReachChangePastTheBoundIsRefusedFirst(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPI(t, f)
	g := seesAcme(t)
	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "env", Name: "MINE"},
		alloc.SecretRepository{ID: apiRepo, Name: "Acme/API"})

	keep := strings.TrimSuffix(strings.Repeat(fmt.Sprintf("%d,", apiRepo), 17), ",")

	if code, resp := send(t, a, g, http.MethodPut, "/api/v1/secrets/{id}/repositories",
		"/api/v1/secrets/"+id+"/repositories", `{"keep":[`+keep+`]}`); code != http.StatusBadRequest {
		t.Errorf("seventeen ids: %d %s, want 400", code, resp)
	}

	if got := append(f.saw("get"), f.saw("access")...); len(got) != 0 {
		t.Errorf("the ledger was asked: %v", got)
	}
}

// A MEMBER GIVEN AS NULL IS REFUSED where its field cannot say so: encoding/json reads
// a null string as an empty one, and an empty encoding as text.
func TestANullMemberIsRefusedUnlessItsFieldCanSaySo(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)
	id := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Owner(acmeOrg, me), Target: "file", Name: "f.bin"})

	for path, b := range map[string]string{
		"/value":                      `{"value":"AAE=","encoding":null}`,
		"/repositories":               `{"keep":[],"add":null}`,
		"":                            `{"scope":"repository","repository":"acme/api","env":null,"file":"x"}`,
		"/value?the-pointer-is-a-nil": `{"value":null}`,
	} {
		pattern, target, method := "/api/v1/secrets/{id}"+path, "/api/v1/secrets/"+id+path, http.MethodPut
		if path == "" {
			pattern, target, method = "/api/v1/secrets", "/api/v1/secrets", http.MethodPost
		}

		if strings.Contains(path, "?") {
			pattern, target = "/api/v1/secrets/{id}/value", "/api/v1/secrets/"+id+"/value"
		}

		if code, resp := send(t, a, g, method, pattern, target, b); code != http.StatusBadRequest {
			t.Errorf("%s %s: %d %s, want 400", target, b, code, resp)
		}
	}

	if got := append(append(f.saw("value"), f.saw("access")...), f.saw("declare")...); len(got) != 0 {
		t.Errorf("a null member wrote %v", got)
	}
}

// A VALUE ROUTE SPELLED WITH ESCAPES THE ROUTER READS AS THE ROUTE reads as large a
// body as the route; one whose escape is a separator is no route.
func TestAnEscapedValueRouteReadsAsTheRouterDoes(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("a", 32)

	for _, path := range []string{
		"/api/v1/secrets/%61" + id[1:] + "/value",
		"/api/v1/secrets/" + id + "/%76alue",
		"/api/%76" + "1/secrets/" + id + "/value",
	} {
		if got := api.BodyLimit(http.MethodPut, path); got != api.MaxSecretValueBody {
			t.Errorf("%s reads %d, want the value route's", path, got)
		}
	}

	for _, path := range []string{
		"/api/v1/secrets%2F" + id + "/value",
		"/api/v1/secrets/" + id + "%2Fvalue",
		"/api/v1/secrets/%zz" + id + "/value",
	} {
		if got := api.BodyLimit(http.MethodPut, path); got != 0 {
			t.Errorf("%s reads %d, want the default", path, got)
		}
	}
}
