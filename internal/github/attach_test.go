package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// attachServer answers an installation token, one attempt of run 31 and one account's
// permission on acme/api, each with the body given.
func attachServer(t *testing.T, attempt, permission string, permissionStatus int) (*runnerGroupPolicyClient,
	*atomic.Int32,
) {
	t.Helper()

	key, _ := testKeyPKCS1(t)
	var reads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/actions/runs/31/attempts/2", func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		fmt.Fprint(w, attempt)
	})
	mux.HandleFunc("GET /repos/acme/api/collaborators/{login}/permission", func(w http.ResponseWriter,
		r *http.Request,
	) {
		reads.Add(1)
		if r.PathValue("login") != "Mona" {
			t.Errorf("asked the permission of %q", r.PathValue("login"))
		}
		w.WriteHeader(permissionStatus)
		fmt.Fprint(w, permission)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key), &reads
}

// The second attempt of run 31, as GitHub records one (fields measured 2026-11-30).
const secondAttempt = `{"id":31,"run_attempt":2,"event":"push",
	"head_repository":{"full_name":"acme/api"},"repository":{"full_name":"acme/api"},
	"actor":{"login":"pusher","id":7,"type":"User"},
	"triggering_actor":{"login":"Mona","id":9,"type":"User"}}`

// THE ATTEMPT'S TRIGGERING USER IS READ, never the run's first actor: a re-run is
// somebody else's attempt.
func TestARunAttemptIsReadAsGitHubRecordsIt(t *testing.T) {
	t.Parallel()

	c, _ := attachServer(t, secondAttempt, `{}`, http.StatusOK)

	got, err := c.RunAttempt(t.Context(), "acme", "api", 31, 2)
	if err != nil {
		t.Fatalf("RunAttempt: %v", err)
	}

	want := RunAttemptRecord{RunID: 31, Attempt: 2, Event: "push", Repository: "acme/api",
		HeadRepository: "acme/api", TriggeringActor: Actor{Login: "Mona", ID: 9, Type: "User"}}
	if got != want {
		t.Fatalf("RunAttempt = %+v, want %+v", got, want)
	}
}

// AN INCOMPLETE OR ANOTHER ATTEMPT'S RECORD IS REFUSED: an absent actor read as empty
// would be nobody's, and the wrong attempt would be somebody else's.
func TestAnIncompleteRunAttemptIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no triggering actor": strings.Replace(secondAttempt, `"triggering_actor"`, `"x"`, 1),
		"no actor id":         strings.Replace(secondAttempt, `"id":9,`, "", 1),
		"no actor type":       strings.Replace(secondAttempt, `"login":"Mona","id":9,"type":"User"`, `"login":"Mona","id":9`, 1),
		"no head repository":  strings.Replace(secondAttempt, `"head_repository"`, `"x"`, 1),
		"no event":            strings.Replace(secondAttempt, `"event":"push",`, "", 1),
		"another run":         strings.Replace(secondAttempt, `"id":31`, `"id":32`, 1),
		"another attempt":     strings.Replace(secondAttempt, `"run_attempt":2`, `"run_attempt":1`, 1),
	} {
		c, _ := attachServer(t, body, `{}`, http.StatusOK)

		if _, err := c.RunAttempt(t.Context(), "acme", "api", 31, 2); err == nil {
			t.Errorf("%s: read as a record", name)
		}
	}
}

// A PERMISSION IS ONE OF GITHUB'S FOUR WORDS, and anything else, a 404 among them, is
// could-not-tell: an account with no access is answered 200 with `none` (measured
// 2026-11-30), so a 404 says the repository was not seen.
func TestARepositoryPermissionIsOneOfFourWordsOrNothing(t *testing.T) {
	t.Parallel()

	for _, word := range []string{PermissionAdmin, PermissionWrite, PermissionRead, PermissionNone} {
		c, _ := attachServer(t, secondAttempt, `{"permission":"`+word+`","role_name":"x"}`, http.StatusOK)

		got, err := c.RepositoryPermission(t.Context(), "acme", "api", "Mona")
		if err != nil || got != word {
			t.Errorf("%s: answered %q, %v", word, got, err)
		}
	}

	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"an unknown word":       {`{"permission":"maintain"}`, http.StatusOK},
		"no word":               {`{"role_name":"write"}`, http.StatusOK},
		"the repository unseen": {`{"message":"Not Found"}`, http.StatusNotFound},
	} {
		c, _ := attachServer(t, secondAttempt, tc.body, tc.status)

		if got, err := c.RepositoryPermission(t.Context(), "acme", "api", "Mona"); err == nil {
			t.Errorf("%s: read as %q", name, got)
		}
	}
}

// A LOGIN IS CHECKED BEFORE IT REACHES A PATH, so nothing is asked of GitHub for one
// that could name another resource.
func TestALoginThatCannotBeOneAsksNothing(t *testing.T) {
	t.Parallel()

	c, reads := attachServer(t, secondAttempt, `{"permission":"admin"}`, http.StatusOK)

	for _, login := range []string{"", "-mona", "mona/../x", "mona?x", "m%2e", strings.Repeat("a", 40), "mo na"} {
		if _, err := c.RepositoryPermission(t.Context(), "acme", "api", login); err == nil {
			t.Errorf("%q was asked about", login)
		}
	}

	if reads.Load() != 0 {
		t.Errorf("%d reads were made for logins that cannot be one", reads.Load())
	}

	if err := CheckLogin("Mona-Lisa-1"); err != nil {
		t.Errorf("a login GitHub allows was refused: %v", err)
	}
}

// AN ACCOUNT'S KEYS ARE ITS PAGE'S LINES, an account with none is none, an unknown one is
// ErrNoSuchUser, and a redirect, an oversized page or too many keys are refused.
func TestUserKeysReadsAnAccountsPage(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /mona.keys", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ssh-ed25519 AAAAone\n\nssh-rsa AAAAtwo\n")
	})
	mux.HandleFunc("GET /empty.keys", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /moved.keys", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mona.keys", http.StatusFound)
	})
	mux.HandleFunc("GET /huge.keys", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, strings.Repeat("x", maxUserKeysBody+1))
	})
	mux.HandleFunc("GET /many.keys", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, strings.Repeat("ssh-ed25519 AAAA\n", MaxUserKeys+1))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	keys := NewUserKeys(srv.URL)

	got, err := keys.Keys(t.Context(), "mona")
	if err != nil || len(got) != 2 || got[0] != "ssh-ed25519 AAAAone" || got[1] != "ssh-rsa AAAAtwo" {
		t.Errorf("mona's keys = %q, %v", got, err)
	}

	if got, err := keys.Keys(t.Context(), "empty"); err != nil || len(got) != 0 {
		t.Errorf("an account with no keys = %q, %v", got, err)
	}

	if _, err := keys.Keys(t.Context(), "nobody"); !errors.Is(err, ErrNoSuchUser) {
		t.Errorf("an unknown account = %v, want ErrNoSuchUser", err)
	}

	for _, login := range []string{"moved", "huge", "many"} {
		if got, err := keys.Keys(t.Context(), login); err == nil {
			t.Errorf("%s: read as %d keys", login, len(got))
		}
	}

	if _, err := keys.Keys(t.Context(), "../mona"); err == nil {
		t.Error("a path was read as a login")
	}
}
