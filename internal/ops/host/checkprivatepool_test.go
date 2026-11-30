package host

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
)

// privatePoolServer answers as an organization whose default group grants a
// repository, and whose answer about public repositories is the test's: a
// group body, or a status in its place.
func privatePoolServer(t *testing.T, groupStatus int, allowsPublic bool) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"stub","expires_at":%q}`,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))

		case strings.HasSuffix(r.URL.Path, "/actions/runner-groups"):
			_, _ = fmt.Fprint(w, `{"runner_groups":[{"id":3,"name":"Default","default":true}]}`)

		case strings.HasSuffix(r.URL.Path, "/repositories"):
			_, _ = fmt.Fprint(w, `{"total_count":1,"repositories":[]}`)

		case strings.Contains(r.URL.Path, "/actions/runner-groups/"):
			if groupStatus != http.StatusOK {
				w.WriteHeader(groupStatus)
				_, _ = fmt.Fprint(w, `{"message":"unavailable"}`)

				return
			}

			_, _ = fmt.Fprintf(w, `{"name":"Default","default":true,"visibility":"all",`+
				`"restricted_to_workflows":false,"selected_workflows":[],"allows_public_repositories":%t}`,
				allowsPublic)

		default:
			_, _ = fmt.Fprint(w, `{"id": 42, "permissions": {
				"metadata": "read", "organization_self_hosted_runners": "write"}}`)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

// AN UNTRUSTED DOCKER TIER'S POOL IS PROVED PRIVATE BY `billet check` AS BY THE
// SERVER (ADR-034): a group that allows public repositories fails the check, and
// so does a GitHub that cannot answer, because the server refuses to start on
// either; only a group GitHub says keeps them out passes.
func TestCheckRefusesAContainerPoolNotProvedPrivate(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")

	for name, tc := range map[string]struct {
		status       int
		allowsPublic bool
		fail         string
	}{
		"kept private":            {http.StatusOK, false, ""},
		"allows public":           {http.StatusOK, true, "allows public repositories"},
		"GitHub could not answer": {http.StatusServiceUnavailable, false, "could not be asked"},
	} {
		t.Run(name, func(t *testing.T) {
			cfgPath := writeUntrustedCheckConfig(t)
			srv := privatePoolServer(t, tc.status, tc.allowsPublic)

			prev := app.GitHubAPIBase
			app.GitHubAPIBase = srv.URL
			t.Cleanup(func() { app.GitHubAPIBase = prev })

			var err error
			out := capture(t, func() { err = Check(t.Context(), processEnv(), []string{"--config", cfgPath}) })

			switch {
			case tc.fail == "" && err != nil:
				t.Fatalf("a pool GitHub keeps private failed the check: %v\n%s", err, out)
			case tc.fail != "" && err == nil:
				t.Fatalf("a pool not proved private passed the check:\n%s", out)
			case tc.fail != "" && !strings.Contains(err.Error()+out, tc.fail):
				t.Errorf("the failure does not say %q: %v\n%s", tc.fail, err, out)
			}
		})
	}
}
