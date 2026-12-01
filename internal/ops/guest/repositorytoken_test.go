package guest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
)

const pushToken = "ghs_PUSH-TOKEN-DO-NOT-LEAK"

// tokenMetadata serves a repository token's document for acme/widgets.
func tokenMetadata(t *testing.T, expires time.Time) string {
	t.Helper()

	doc, err := agentauth.RepositoryToken{Repository: "acme/widgets", Token: pushToken, Expiration: expires}.Document()
	if err != nil {
		t.Fatal(err)
	}

	return metadataServing(t, map[string]string{agentauth.MetadataRepositoryToken: doc})
}

func runHelper(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()

	env, stdout, stderr := testEnv()
	env.Stdin = strings.NewReader(stdin)

	err := Run(t.Context(), env, append([]string{"repository-token"}, args...))

	return stdout.String(), stderr.String(), err
}

// GIT GETS THE TOKEN FOR ITS REPOSITORY ON GITHUB, AND NOTHING ELSE ANYWHERE.
func TestGitIsAnsweredWithTheTokenForTheRepository(t *testing.T) {
	t.Parallel()

	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	url := tokenMetadata(t, expires)

	stdout, stderr, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n\n",
		"--metadata-url", url, "get")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	want := "username=x-access-token\npassword=" + pushToken + "\npassword_expiry_utc=" +
		strconv.FormatInt(expires.Unix(), 10) + "\n"
	if stdout != want || stderr != "" {
		t.Errorf("stdout %q, stderr %q; want stdout %q", stdout, stderr, want)
	}

	// WITHOUT A PATH git is asking for every repository on github.com alike, so it
	// gets nothing, and is told how to name the repository (credential.useHttpPath).
	for name, stdin := range map[string]string{
		"no path":       "protocol=https\nhost=github.com\n",
		"an empty path": "protocol=https\nhost=github.com\npath=\n",
	} {
		stdout, _, err = runHelper(t, stdin, "--metadata-url", url, "get")
		if stdout != "" || err == nil || !strings.Contains(err.Error(), "useHttpPath") {
			t.Errorf("%s: answered %q, %v; want nothing and the setting named", name, stdout, err)
		}
	}
}

// ANYWHERE ELSE IS ANSWERED WITH NOTHING, so git asks its next helper.
func TestAnotherHostOrRepositoryIsAnsweredWithNothing(t *testing.T) {
	t.Parallel()

	url := tokenMetadata(t, time.Now().Add(time.Hour))

	for name, stdin := range map[string]string{
		"another host":             "protocol=https\nhost=gitlab.com\n",
		"a lookalike host":         "protocol=https\nhost=github.com.evil.example\n",
		"a port":                   "protocol=https\nhost=github.com:8443\n",
		"plain http":               "protocol=http\nhost=github.com\n",
		"another repository":       "protocol=https\nhost=github.com\npath=acme/gadgets.git\n",
		"another account's name":   "protocol=https\nhost=github.com\nusername=mallory\n",
		"a repository in its path": "protocol=https\nhost=github.com\npath=acme/widgets-fork\n",
		"a whole url beside":       "protocol=https\nhost=github.com\npath=acme/widgets.git\nurl=https://evil.example/x\n",
		"a whole url alone":        "url=https://github.com/acme/widgets.git\n",
	} {
		stdout, _, err := runHelper(t, stdin, "--metadata-url", url, "get")
		if err != nil || stdout != "" {
			t.Errorf("%s: answered %q, %v; want nothing", name, stdout, err)
		}
	}
}

// A REQUEST FOR ANOTHER HOST NEVER ASKS THE METADATA SERVICE AT ALL, and neither
// does a store or an erase.
func TestTheMetadataIsAskedOnlyForGitHub(t *testing.T) {
	t.Parallel()

	var reads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		stdin string
		args  []string
	}{
		{"protocol=https\nhost=gitlab.com\n", []string{"get"}},
		{"protocol=https\nhost=github.com\npassword=x\n", []string{"store"}},
		{"protocol=https\nhost=github.com\n", []string{"erase"}},
	} {
		if _, _, err := runHelper(t, tc.stdin, append([]string{"--metadata-url", srv.URL}, tc.args...)...); err != nil {
			t.Errorf("%v: %v", tc.args, err)
		}
	}

	if n := reads.Load(); n != 0 {
		t.Errorf("the metadata service was asked %d times", n)
	}
}

func TestAnExpiredTokenIsNeverHandedToGit(t *testing.T) {
	t.Parallel()

	url := tokenMetadata(t, time.Now().Add(-time.Minute))

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets\n", "--metadata-url", url,
		"get")
	if err == nil || stdout != "" || !strings.Contains(err.Error(), "has expired") {
		t.Errorf("an expired token: %q, %v", stdout, err)
	}

	stdout, _, err = runHelper(t, "", "--metadata-url", url, "--format", "token")
	if err == nil || stdout != "" {
		t.Errorf("an expired token printed bare: %q, %v", stdout, err)
	}
}

// A GUEST GIVEN NO TOKEN (a workspace before #1001) TELLS GIT TO QUIT, so neither
// another helper nor the terminal answers for the repository, and prints no bare token.
// A metadata service that could not be asked is not "no token": it tells git nothing.
func TestAGuestGivenNoTokenRefusesRatherThanPassesOn(t *testing.T) {
	t.Parallel()

	url := metadataServing(t, map[string]string{})

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n", "--metadata-url",
		url, "get")
	if !errors.Is(err, errNoRepositoryToken) || stdout != "quit=1\n" {
		t.Errorf("get with no token: %q, %v; want quit=1 and errNoRepositoryToken", stdout, err)
	}

	stdout, _, err = runHelper(t, "", "--metadata-url", url, "--format", "token")
	if !errors.Is(err, errNoRepositoryToken) || stdout != "" {
		t.Errorf("a bare token with none: %q, %v; want nothing and errNoRepositoryToken", stdout, err)
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)

	stdout, _, err = runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n", "--metadata-url",
		broken.URL, "get")
	if err == nil || errors.Is(err, errNoRepositoryToken) || stdout != "" {
		t.Errorf("get from a service that could not answer: %q, %v; want an error and nothing", stdout, err)
	}
}

func TestTheBareTokenIsPrintedForAnEnvironment(t *testing.T) {
	t.Parallel()

	url := tokenMetadata(t, time.Now().Add(time.Hour))

	stdout, stderr, err := runHelper(t, "", "--metadata-url", url, "--format", "token")
	if err != nil || stdout != pushToken+"\n" || stderr != "" {
		t.Errorf("stdout %q, stderr %q, %v", stdout, stderr, err)
	}
}

// WHAT GIT SENT IS NEVER QUOTED, and a helper run without its operation, or with
// one git never sends, is refused.
func TestTheHelperRefusesWhatGitNeverSends(t *testing.T) {
	t.Parallel()

	url := tokenMetadata(t, time.Now().Add(time.Hour))

	for name, tc := range map[string]struct {
		stdin string
		args  []string
	}{
		"no operation":             {"", []string{}},
		"an unknown operation":     {"", []string{"fill"}},
		"two operations":           {"", []string{"get", "get"}},
		"an operation for a token": {"", []string{"--format", "token", "get"}},
		"a line without =":         {"protocol=https\nSECRET-LINE\n", []string{"get"}},
		"a carriage return":        {"protocol=https\r\nhost=github.com\r\npath=acme/widgets\r\n", []string{"get"}},
		// THE BOUND IS ON THE BYTES, NOT THE LINES: a description cut short by it is
		// refused whole, never answered as far as it got.
		"a host line past the bound": {"protocol=https\nhost=github.com\npath=acme/widgets\n" +
			strings.Repeat("x=\n", 6<<10) + "host=evil.example\n", []string{"get"}},
		"a description too long": {"protocol=https\nhost=github.com\npath=" + strings.Repeat("a", 20<<10) + "\n",
			[]string{"get"}},
		"an unknown format": {"", []string{"--format", "netrc"}},
	} {
		stdout, _, err := runHelper(t, tc.stdin, append([]string{"--metadata-url", url}, tc.args...)...)
		if err == nil || stdout != "" {
			t.Errorf("%s: %q, %v; want a refusal and no output", name, stdout, err)

			continue
		}

		if strings.Contains(err.Error(), "SECRET-LINE") {
			t.Errorf("%s: the refusal quotes what git sent: %v", name, err)
		}
	}
}

// A REQUEST THAT NAMES NO REPOSITORY IS TOLD HOW TO SET THE CLIENT UP without the
// metadata service being asked, so a guest whose metadata cannot be read hears it.
func TestARequestWithNoPathIsToldWithoutAskingTheMetadata(t *testing.T) {
	t.Parallel()

	var reads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\n", "--metadata-url", srv.URL, "get")
	if stdout != "" || err == nil || !strings.Contains(err.Error(), "useHttpPath") {
		t.Errorf("a request with no path: %q, %v", stdout, err)
	}

	if n := reads.Load(); n != 0 {
		t.Errorf("the metadata service was asked %d times", n)
	}
}
