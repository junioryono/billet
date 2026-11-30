package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// tokenRequests is a fake token endpoint that records every request body and
// answers each with the next status, 201 once they run out.
type tokenRequests struct {
	mu       sync.Mutex
	bodies   []string
	statuses []int
	// retryAfter is the Retry-After every refusal carries, when set.
	retryAfter string
	// truncate cuts every refusal's body short of the length it declares.
	truncate bool
}

func (r *tokenRequests) serve(t *testing.T, readPath string) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read the token request: %v", err)
		}

		r.mu.Lock()
		r.bodies = append(r.bodies, string(body))

		status := http.StatusCreated
		if len(r.statuses) > 0 {
			status, r.statuses = r.statuses[0], r.statuses[1:]
		}
		r.mu.Unlock()

		if status != http.StatusCreated && r.retryAfter != "" {
			w.Header().Set("Retry-After", r.retryAfter)
		}

		// A DECLARED LENGTH THE BODY NEVER REACHES: the server closes the
		// connection, and the client's read of the body breaks off.
		if status != http.StatusCreated && r.truncate {
			w.Header().Set("Content-Length", "4096")
		}

		w.WriteHeader(status)

		if status == http.StatusCreated {
			fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		} else {
			fmt.Fprint(w, `{"message":"no"}`)
		}
	})
	mux.HandleFunc("GET "+readPath, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"private":true,"visibility":"private","id":1,"allows_public_repositories":false}`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv.URL
}

func (r *tokenRequests) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.bodies)
}

// THE ONE REPOSITORY, WHATEVER ELSE THE APP IS INSTALLED ON. A repository
// target's token names its repository and asks for no narrower permissions; an
// organization target's names nothing, as before.
func TestAKeysTokenReachesOnlyItsRepositoryTargetsRepository(t *testing.T) {
	for name, tc := range map[string]struct {
		target Target
		path   string
		want   string
	}{
		"a repository": {RepositoryTarget("someone", "gadgets"), "/repos/someone/gadgets",
			`{"repositories":["gadgets"]}`},
		"an organization": {OrganizationTarget("acme"), "/orgs/acme/actions/runner-groups/1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			requests := &tokenRequests{}
			key, _ := testKeyPKCS1(t)
			c := newRunnerGroupPolicyClient(defaultPolicyBounds, requests.serve(t, tc.path), tc.target, 11, 22, key)

			if err := c.ValidatePrivatePool(t.Context(), 1); err != nil {
				t.Fatalf("ValidatePrivatePool: %v", err)
			}

			got := requests.seen()
			if len(got) != 1 {
				t.Fatalf("the token endpoint was asked %d times, want once", len(got))
			}

			if tc.want == "" {
				if got[0] != "" {
					t.Errorf("an organization's token asked for %s, want no narrowing", got[0])
				}

				return
			}

			var sent, want map[string]any
			if err := json.Unmarshal([]byte(got[0]), &sent); err != nil {
				t.Fatalf("the token request %q is not JSON: %v", got[0], err)
			}

			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}

			if fmt.Sprint(sent) != fmt.Sprint(want) {
				t.Errorf("the token request asked for %s, want %s", got[0], tc.want)
			}
		})
	}
}

func TestRepositoryScopeNamesOnlyARepository(t *testing.T) {
	if got := RepositoryScope(RepositoryTarget("someone", "gadgets")); !slices.Equal(got.Repositories,
		[]string{"gadgets"}) || got.Permissions != nil {
		t.Errorf("a repository's scope is %+v", got)
	}

	if got := RepositoryScope(OrganizationTarget("acme")); got.Repositories != nil || got.Permissions != nil {
		t.Errorf("an organization's scope is %+v, want none", got)
	}
}

// A MINT GITHUB COULD NOT ANSWER IS ASKED AGAIN, as retryablehttp asked again for
// the vendored client, after the wait GitHub names when it names one; a refusal is
// not, because GitHub has answered.
func TestADeploymentsOwnTokenSourceRetriesOnlyWhatGitHubCouldNotAnswer(t *testing.T) {
	var (
		waitsMu sync.Mutex
		waits   []time.Duration
	)

	prev := tokenRetryWait
	tokenRetryWait = func(_ context.Context, d time.Duration) error {
		waitsMu.Lock()
		defer waitsMu.Unlock()

		waits = append(waits, d)

		return nil
	}

	t.Cleanup(func() { tokenRetryWait = prev })

	for name, tc := range map[string]struct {
		statuses   []int
		retryAfter string
		truncate   bool
		asked      int
		minted     bool
		waited     []time.Duration
	}{
		"two 502s, then a token": {statuses: []int{http.StatusBadGateway, http.StatusBadGateway}, asked: 3,
			minted: true, waited: []time.Duration{time.Second, 2 * time.Second}},
		"a 401 is an answer": {statuses: []int{http.StatusUnauthorized}, asked: 1},
		"502s past the retry bound": {statuses: slices.Repeat([]int{http.StatusBadGateway}, tokenMintRetries+1),
			asked:  tokenMintRetries + 1,
			waited: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}},
		"a 429 naming its wait": {statuses: []int{http.StatusTooManyRequests}, retryAfter: "7", asked: 2,
			minted: true, waited: []time.Duration{7 * time.Second}},
		"a 502 naming a wait keeps its own schedule": {statuses: []int{http.StatusBadGateway}, retryAfter: "7",
			asked: 2, minted: true, waited: []time.Duration{time.Second}},
		"a 429 whose body broke off still names its wait": {statuses: []int{http.StatusTooManyRequests},
			retryAfter: "9", truncate: true, asked: 2, minted: true, waited: []time.Duration{9 * time.Second}},
		"a 503 naming a wait past the bound": {statuses: []int{http.StatusServiceUnavailable}, retryAfter: "3600",
			asked: 2, minted: true, waited: []time.Duration{tokenRetryAfterMost}},
	} {
		t.Run(name, func(t *testing.T) {
			waitsMu.Lock()
			waits = nil
			waitsMu.Unlock()

			requests := &tokenRequests{statuses: tc.statuses, retryAfter: tc.retryAfter, truncate: tc.truncate}
			key, _ := testKeyPKCS1(t)
			source := NewAppKeyTokens(requests.serve(t, "/unused"), 11, 22, AppKey(key),
				RepositoryScope(RepositoryTarget("someone", "gadgets")))

			token, err := source.InstallationToken(t.Context())

			if tc.minted && (err != nil || token.Bearer() != "installation-secret") {
				t.Errorf("no token after GitHub answered: %v", err)
			}

			if !tc.minted && err == nil {
				t.Error("a token was handed out though GitHub never minted one")
			}

			if got := len(requests.seen()); got != tc.asked {
				t.Errorf("GitHub was asked %d times, want %d", got, tc.asked)
			}

			waitsMu.Lock()
			got := slices.Clone(waits)
			waitsMu.Unlock()

			if !slices.Equal(got, tc.waited) {
				t.Errorf("waited %v between attempts, want %v", got, tc.waited)
			}
		})
	}
}
