package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A CONTAINER POOL IS PRIVATE ONLY ON GITHUB'S WORD, and the absence of the
// word is could-not-tell, which refuses (ADR-034). An organization's group says
// it with allows_public_repositories; a repository with private.
func TestAPrivatePoolIsProvedByGitHubsOwnSetting(t *testing.T) {
	serve := func(t *testing.T, path, body string) string {
		t.Helper()

		mux := http.NewServeMux()
		mux.HandleFunc("POST /app/installations/22/access_tokens",
			func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			})
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		})

		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		return srv.URL
	}

	for name, tc := range map[string]struct {
		target Target
		path   string
		body   string
		refuse string
	}{
		"a group keeping public repositories out": {
			OrganizationTarget("acme"), "/orgs/acme/actions/runner-groups/1",
			`{"id":1,"allows_public_repositories":false}`, ""},
		"a group allowing public repositories": {
			OrganizationTarget("acme"), "/orgs/acme/actions/runner-groups/1",
			`{"id":1,"allows_public_repositories":true}`, "allows public repositories"},
		"a group that does not say": {
			OrganizationTarget("acme"), "/orgs/acme/actions/runner-groups/1",
			`{"id":1}`, "did not say"},
		"a private repository": {
			RepositoryTarget("someone", "app"), "/repos/someone/app",
			`{"private":true,"visibility":"private"}`, ""},
		"a public repository": {
			RepositoryTarget("someone", "app"), "/repos/someone/app",
			`{"private":false,"visibility":"public"}`, "is public"},
		"a repository that does not say": {
			RepositoryTarget("someone", "app"), "/repos/someone/app",
			`{"visibility":"private"}`, "did not say"},
	} {
		t.Run(name, func(t *testing.T) {
			key, _ := testKeyPKCS1(t)
			base := serve(t, tc.path, tc.body)
			c := newRunnerGroupPolicyClient(defaultPolicyBounds, base, tc.target, 11, 22, key)

			err := c.ValidatePrivatePool(t.Context(), 1)

			switch {
			case tc.refuse == "" && err != nil:
				t.Errorf("a private pool was refused: %v", err)
			case tc.refuse != "" && err == nil:
				t.Error("a pool not proved private was accepted")
			case tc.refuse != "" && !strings.Contains(err.Error(), tc.refuse):
				t.Errorf("the refusal does not say %q: %v", tc.refuse, err)
			}
		})
	}
}
