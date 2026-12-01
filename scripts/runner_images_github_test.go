package scripts_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// githubAPI stands in for api.github.com and for one other host at once: it records
// every request's host, path and Authorization header, answers /rate_limit as its
// test says, redirects /redirect to the other host, and answers anything else 200.
type githubAPI struct {
	*httptest.Server

	mu       sync.Mutex
	requests []apiRequest
}

type apiRequest struct{ host, path, auth string }

// newGitHubAPI starts the stand-in, answering /rate_limit with RATELIMIT, or with
// an authenticated caller's limit when it is nil. Fixed before the server starts, so
// the handler reads nothing a test writes.
func newGitHubAPI(t *testing.T, rateLimit func(http.ResponseWriter)) *githubAPI {
	t.Helper()

	if rateLimit == nil {
		rateLimit = func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"resources":{"core":{"limit":1000,"remaining":997,"reset":1764500000}}}`)
		}
	}
	api := &githubAPI{}
	api.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.requests = append(api.requests, apiRequest{r.Host, r.URL.Path, r.Header.Get("Authorization")})
		api.mu.Unlock()
		switch r.URL.Path {
		case "/rate_limit":
			rateLimit(w)
		case "/redirect":
			http.Redirect(w, r, "http://localhost:"+r.Host[strings.LastIndex(r.Host, ":")+1:]+"/landed", http.StatusFound)
		default:
			fmt.Fprint(w, "[]")
		}
	}))
	t.Cleanup(api.Close)

	return api
}

func (api *githubAPI) seen() []apiRequest {
	api.mu.Lock()
	defer api.mu.Unlock()

	return append([]apiRequest(nil), api.requests...)
}

// aToken is shaped as an installation token was on 2026-11-30: 383 characters of
// letters, digits, `_`, `.` and `-`.
var aToken = "ghs_" + strings.Repeat("Ab3_x.Yz9-", 37) + "Qq0R9"

// githubFixture is a runner fixture whose first root step asks the stand-in API for
// releases, asks another host, and follows a redirect from the API to it, as the
// template's helpers and scripts do with curl; then a step run as runner and a root
// step after it, each saying what it was handed. The credential is prepared on the
// first, and the token is in a file of its own directory, which the fixture returns.
func githubFixture(t *testing.T, api *githubAPI, token string) (runnerFixture, string) {
	t.Helper()

	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	fx := newRunnerFixture(t)
	build := filepath.Join(fx.dir, "upstream", "images", "ubuntu", "scripts", "build")
	writeExecutable(t, filepath.Join(build, "lookup.sh"), "#!/bin/sh\nset -e\n"+
		"echo \"LOOKUP CURL_HOME=${CURL_HOME-unset}\" >>\"$BILLET_TEST_LOG\"\n"+
		"curl -fsS \"$BILLET_GITHUB_API/repos/SeleniumHQ/selenium/releases?per_page=100\" >/dev/null\n"+
		"curl -fsS \"$BILLET_TEST_OTHER/other\" >/dev/null\n"+
		"curl -fsSL \"$BILLET_GITHUB_API/redirect\" >/dev/null\n")
	writeExecutable(t, filepath.Join(build, "asuser.sh"), "#!/bin/sh\n"+
		"netrc=absent\nfor f in \"$BILLET_RI_GITHUB_DIR\"/github.*/netrc; do [ ! -e \"$f\" ] || netrc=present; done\n"+
		"echo \"USER CURL_HOME=${CURL_HOME-unset} NETRC=$netrc\" >>\"$BILLET_TEST_LOG\"\n")
	writeExecutable(t, filepath.Join(build, "after.sh"), "#!/bin/sh\n"+
		"echo \"AFTER CURL_HOME=${CURL_HOME-unset}\" >>\"$BILLET_TEST_LOG\"\n")
	fx.plan = append(fx.plan[:1:1], append([]planStep{
		{ID: "lookup.sh", Kind: "shell", Execute: "root", Script: "images/ubuntu/scripts/build/lookup.sh"},
		{ID: "asuser.sh", Kind: "shell", Execute: "user", Script: "images/ubuntu/scripts/build/asuser.sh"},
		{ID: "after.sh", Kind: "shell", Execute: "root", Script: "images/ubuntu/scripts/build/after.sh"},
	}, fx.plan[1:]...)...)
	fx.differences = "prepare:github-api-credentials\tlookup.sh\tguest-x64\tthe template asks GitHub's API\n"

	tokenDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tokenDir, "token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := api.URL[strings.LastIndex(api.URL, ":")+1:]
	// CURL_HOME A DIRECTORY WITH AN EMPTY .curlrc, so a step told of no credential
	// reads none: curl reads the first configuration it finds, and with none there
	// would go on to the machine's own.
	isolated := t.TempDir()
	writeTreeFile(t, isolated, ".curlrc", "")
	fx.env = append(fx.env, "BILLET_RI_GITHUB_TOKEN_FILE="+filepath.Join(tokenDir, "token"),
		"BILLET_RI_GITHUB_DIR="+filepath.Join(fx.root, "run", "billet-ri"), "CURL_HOME="+isolated,
		"BILLET_GITHUB_API=http://127.0.0.1:"+port, "BILLET_TEST_OTHER=http://localhost:"+port)

	return fx, tokenDir
}

// credentialsLeft are the credential directories under the fixture's target parent.
func credentialsLeft(t *testing.T, fx runnerFixture) []string {
	t.Helper()

	left, err := filepath.Glob(filepath.Join(fx.root, "run", "billet-ri", "github.*"))
	if err != nil {
		t.Fatal(err)
	}

	return left
}

// onlyTheToken fails unless DIR holds the token file alone: the runner stages the
// curl configuration beside it and removes what it staged.
func onlyTheToken(t *testing.T, name, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "token" {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("%s: the token's directory holds %v (%v), want the token alone", name, names, err)
	}
}

// THE TEMPLATE'S GITHUB LOOKUPS CARRY THE TOKEN, AND ONLY TO THE API (#993): with
// a token given, the prepare stages the credential in the target and asks the API
// whether it is accepted; a root step's curl then sends it to the API's host,
// through the CURL_HOME the runner tells the wrapper of and nothing the step names,
// and to no other host, a redirect from the API included; the credential leaves the
// target before the first step run as runner, which is handed nothing and finds
// nothing, and root's steps after it are handed nothing either; the token is in no
// argv the target was handed and nowhere in the build's output; and nothing staged
// is left beside the token.
func TestTheTemplatesGitHubLookupsCarryTheTokenToTheAPIAlone(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t, nil)
	fx, tokenDir := githubFixture(t, api, aToken)
	// WHAT WAS THERE BEFORE IS NEVER IN SCOPE: the credential's directory is a fresh
	// one, and only it is removed.
	writeTreeFile(t, fx.root, "run/billet-ri/keep", "kept\n")
	writeTreeFile(t, fx.root, "run/billet-ri/github.before/keep", "kept\n")
	output, calls, err := runRunner(t, fx)
	if err != nil {
		t.Fatalf("run-runner-images.sh: %v\n%s", err, output)
	}
	for _, kept := range []string{"run/billet-ri/keep", "run/billet-ri/github.before/keep"} {
		if _, err := os.Stat(filepath.Join(fx.root, kept)); err != nil {
			t.Errorf("%s, there before the run, is gone: %v", kept, err)
		}
	}

	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+aToken))
	want := map[string]string{
		"/rate_limit":                         basic,
		"/repos/SeleniumHQ/selenium/releases": basic,
		"/redirect":                           basic,
		"/other":                              "",
		"/landed":                             "",
	}
	got := map[string]string{}
	paths := []string{}
	for _, r := range api.seen() {
		// EVERY REQUEST, NOT THE LAST TO EACH PATH: a credential goes to the API's own
		// host and the API's own paths, and is the token's whenever it goes.
		if r.auth != "" && (r.auth != basic || !strings.HasPrefix(r.host, "127.0.0.1:") || want[r.path] == "") {
			t.Errorf("%s on %s carried credentials, the token's: %v", r.path, r.host, r.auth == basic)
		}
		got[r.path] = r.auth
		paths = append(paths, r.path)
	}
	// NO AUTHORIZATION IS EVER PRINTED: a Basic one is the token, reversibly.
	for path, auth := range want {
		seen, asked := got[path]
		if !asked {
			t.Errorf("nothing asked for %s; asked for %v", path, paths)

			continue
		}
		if seen != auth {
			t.Errorf("%s carried credentials: %v, the token's: %v; want the token's: %v",
				path, seen != "", seen == basic, auth != "")
		}
	}

	if !strings.Contains(output, "1000 an hour, 997 left, resetting at 1764500000") {
		t.Errorf("the preflight did not say what GitHub answered:\n%s", output)
	}
	steps := readSteps(t, fx)
	// THE CREDENTIAL'S DIRECTORY IS A FRESH ONE UNDER THE PARENT, the one stat was
	// asked about, and the one the step was told of.
	m := regexp.MustCompile(`LOOKUP CURL_HOME=(` + regexp.QuoteMeta(filepath.Join(fx.root, "run", "billet-ri")) + `/github\.[^/\n]+)\n`).
		FindStringSubmatch(steps)
	if m == nil {
		t.Fatalf("the step was not told of a fresh credential directory:\n%s", steps)
	}
	dir := m[1]
	if asked, err := os.ReadFile(filepath.Join(fx.root, "stat.args")); err != nil || strings.TrimSpace(string(asked)) != dir {
		t.Errorf("stat was asked about %q (%v), want the credential's directory %s", asked, err, dir)
	}
	// WHAT THE RUNNER TOLD THEM OF IS NOTHING: they keep the CURL_HOME the test runs
	// with, an empty directory.
	isolated := ""
	for _, kv := range fx.env {
		if v, ok := strings.CutPrefix(kv, "CURL_HOME="); ok {
			isolated = v
		}
	}
	for _, line := range []string{"USER CURL_HOME=" + isolated + " NETRC=absent", "AFTER CURL_HOME=" + isolated} {
		if !strings.Contains(steps, line+"\n") {
			t.Errorf("the steps did not say %q:\n%s", line, steps)
		}
	}
	// STAGED BESIDE THE TOKEN, on the tmpfs its giver keeps it on, never in /tmp.
	staged := regexp.MustCompile(`^copy-in\|` + regexp.QuoteMeta(tokenDir) + `/runner\.[^/|]+/netrc\|` + regexp.QuoteMeta(dir) + `/netrc$`)
	if !slices.ContainsFunc(calls, staged.MatchString) {
		t.Errorf("the netrc was not copied in from beside the token:\n%s", strings.Join(calls, "\n"))
	}
	removed := slices.Index(calls, "exec|rm|-rf|--|"+dir)
	asUser := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "exec|runuser|") })
	if removed < 0 || asUser < 0 || removed > asUser {
		t.Errorf("the credential was removed at call %d and the first step as runner ran at %d, want the removal first",
			removed, asUser)
	}
	for _, place := range []struct{ name, text string }{
		{"the target's argv", strings.Join(calls, "\n")}, {"the build's output", output},
	} {
		if strings.Contains(place.text, aToken) || strings.Contains(place.text, aToken[:40]) ||
			strings.Contains(place.text, strings.TrimPrefix(basic, "Basic ")) {
			t.Errorf("the token, or the Authorization made of it, is in %s", place.name)
		}
	}
	if left := credentialsLeft(t, fx); len(left) != 1 || filepath.Base(left[0]) != "github.before" {
		t.Errorf("the credential is still in the target after the template: %v", left)
	}
	onlyTheToken(t, "after the template", tokenDir)
}

// A BUILD GIVEN NO TOKEN ASKS ANONYMOUSLY, AND SAYS SO: no credential is staged
// and no step is handed a CURL_HOME.
func TestAMissingTokenLeavesTheBuildAnonymous(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t, nil)
	fx, _ := githubFixture(t, api, aToken)
	// SAID EMPTY, NOT LEFT OUT, so a token named in the environment running the test
	// does not stand in for none.
	fx.env = append(fx.env, "BILLET_RI_GITHUB_TOKEN_FILE=")
	output, _, err := runRunner(t, fx)
	if err != nil {
		t.Fatalf("run-runner-images.sh: %v\n%s", err, output)
	}
	if !strings.Contains(output, "asks GitHub's API anonymously") {
		t.Errorf("an anonymous build did not say so:\n%s", output)
	}
	if steps := readSteps(t, fx); strings.Contains(steps, "/github.") {
		t.Errorf("a step was handed the credential's CURL_HOME with no token given:\n%s", steps)
	}
	asked := map[string]bool{}
	for _, r := range api.seen() {
		asked[r.path] = true
		if r.auth != "" || r.path == "/rate_limit" {
			t.Errorf("an anonymous build asked for %s with credentials: %v", r.path, r.auth != "")
		}
	}
	for _, path := range []string{"/repos/SeleniumHQ/selenium/releases", "/other", "/redirect", "/landed"} {
		if !asked[path] {
			t.Errorf("the anonymous build never asked for %s, so its lookups proved nothing", path)
		}
	}
}

// A TOKEN FILE NAMED AND NOT THERE STOPS THE BUILD BEFORE THE TARGET IS TOUCHED.
func TestANamedTokenThatCannotBeReadStopsTheBuild(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t, nil)
	fx, tokenDir := githubFixture(t, api, aToken)
	fx.env = append(fx.env, "BILLET_RI_GITHUB_TOKEN_FILE="+filepath.Join(tokenDir, "absent"))
	output, calls, err := runRunner(t, fx)
	if err == nil || !strings.Contains(output, "which cannot be read") || len(calls) != 0 {
		t.Errorf("answered %v after %d target calls, want a refusal before any:\n%s", err, len(calls), output)
	}
}

// THE CREDENTIAL IS WRITTEN ONLY WHERE IT IS PROVED TO LEAVE NO TRACE, AND ONLY IF
// GITHUB SAYS IT WAS SENT AND ACCEPTED: a target directory not shown to be a
// tmpfs, or one whose filesystem cannot be read, is refused before anything is
// copied in; an answer of 401, an anonymous caller's limit, a limit too large for
// the shell's arithmetic and below none of it, or anything but 200 is refused by the
// first step; a token that is not a token's characters is refused without being
// quoted; and whatever was refused, nothing is left in the target or beside the
// token.
func TestTheCredentialPrepareRefusesWhatItCannotProve(t *testing.T) {
	t.Parallel()

	answer := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}
	}
	for name, tc := range map[string]struct {
		fs, token string
		rateLimit func(http.ResponseWriter)
		clause    string
		copied    bool
	}{
		"a disk":               {fs: "ext2/ext3", clause: "not a tmpfs, and the token would be written into the image"},
		"an unreadable answer": {fs: "fail", clause: "and tell what filesystem it is on, so the token is not written there"},
		"refused": {
			rateLimit: answer(401, `{"message":"Bad credentials"}`), clause: "refused the token given (HTTP 401)", copied: true,
		},
		"not sent": {
			rateLimit: answer(200, `{"resources":{"core":{"limit":60,"remaining":59}}}`), clause: "the token was not sent", copied: true,
		},
		"a negative limit past the shell's arithmetic": {
			rateLimit: answer(200, `{"resources":{"core":{"limit":-99999999999999999999999}}}`),
			clause:    "the token was not sent", copied: true,
		},
		"an error": {rateLimit: answer(503, `{}`), clause: "answered HTTP 503", copied: true},
		"no limit": {rateLimit: answer(200, `{}`), clause: "answered without a limit", copied: true},
		"no JSON":  {rateLimit: answer(200, `<html>`), clause: "answered without a limit", copied: true},
		"two answers": {
			rateLimit: answer(200, `{"resources":{"core":{"limit":1000}}}{"resources":{"core":{"limit":60}}}`),
			clause:    "answered without a limit", copied: true,
		},
		"a fractional limit": {
			rateLimit: answer(200, `{"resources":{"core":{"limit":1000.5}}}`), clause: "answered without a limit", copied: true,
		},
		"not a token": {token: "ghs_has a space!", clause: "holds a character a GitHub token does not"},
	} {
		api := newGitHubAPI(t, tc.rateLimit)
		token := aToken
		if tc.token != "" {
			token = tc.token
		}
		fx, tokenDir := githubFixture(t, api, token)
		if tc.fs != "" {
			fx.env = append(fx.env, "BILLET_TEST_RUN_FS="+tc.fs)
		}
		output, calls, err := runRunner(t, fx)
		if err == nil || !strings.Contains(output, tc.clause) ||
			!strings.Contains(output, "prepare github-api-credentials failed") {
			t.Errorf("%s: answered %v, want the prepare refused saying %q:\n%s", name, err, tc.clause, output)
		}
		if strings.Contains(output, token) {
			t.Errorf("%s: the output quotes the token", name)
		}
		if strings.Contains(readSteps(t, fx), "CURL_HOME") {
			t.Errorf("%s: the step a refused prepare was for ran", name)
		}
		copied := slices.ContainsFunc(calls, func(c string) bool {
			return strings.HasPrefix(c, "copy-in|") && strings.HasSuffix(c, "/netrc") && strings.Contains(c, "/github.")
		})
		if copied != tc.copied {
			t.Errorf("%s: the credential was copied in: %v, want %v:\n%s", name, copied, tc.copied, strings.Join(calls, "\n"))
		}
		if left := credentialsLeft(t, fx); len(left) != 0 {
			t.Errorf("%s: the refused credential's directory is still in the target: %v", name, left)
		}
		onlyTheToken(t, name, tokenDir)
	}
}

// A NAME THE TARGET'S ANSWER CUT SHORT IS NO NAME: what the runner did not hear
// whole it does not take for this run's, so its exit removes nothing on the
// strength of it, and the prepare refuses before the token goes anywhere.
func TestACredentialDirectoryNamedInPartIsNotTaken(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t, nil)
	fx, tokenDir := githubFixture(t, api, aToken)
	parent := filepath.Join(fx.root, "run", "billet-ri")
	fx.env = append(fx.env, "BILLET_TEST_CUT_NAME="+strconv.Itoa(len(parent+"/github.")+3))
	output, calls, err := runRunner(t, fx)
	if err == nil || !strings.Contains(output, "something other than a new one under") {
		t.Errorf("a name cut short answered %v:\n%s", err, output)
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "exec|rm|") }) {
		t.Errorf("the runner removed something on the strength of a name it did not hear whole:\n%s", strings.Join(calls, "\n"))
	}
	if slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "copy-in|") && strings.HasSuffix(c, "/netrc") }) {
		t.Errorf("the token was copied in under a name heard in part")
	}
	onlyTheToken(t, "after a name cut short", tokenDir)
}

// THE CREDENTIAL IS PREPARED ONCE, EVER: a second prepare would make a second
// directory, of which only one is ever removed, or, after a step run as runner,
// put the token back; it is refused.
func TestASecondCredentialPrepareIsRefused(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t, nil)
	fx, tokenDir := githubFixture(t, api, aToken)
	// THE SECOND AFTER A STEP RUN AS RUNNER, which removed the first: it would put the
	// token back.
	fx.differences = "prepare:github-api-credentials\tlookup.sh\tguest-x64\tthe first\n" +
		"prepare:github-api-credentials\tafter.sh\tguest-x64\tthe second\n"
	output, _, err := runRunner(t, fx)
	if err == nil || !strings.Contains(output, "is already staged; it is prepared once") {
		t.Errorf("a second prepare answered %v:\n%s", err, output)
	}
	if left := credentialsLeft(t, fx); len(left) != 0 {
		t.Errorf("the first prepare's directory is still in the target: %v", left)
	}
	onlyTheToken(t, "after a second prepare", tokenDir)
}

// retryFixture is a runner fixture whose second step is NAME, a script with BODY,
// retried when RETRIED says so, with the target's /etc/environment in place.
func retryFixture(t *testing.T, name, body string, retried bool) runnerFixture {
	t.Helper()

	fx := newRunnerFixture(t)
	build := filepath.Join(fx.dir, "upstream", "images", "ubuntu", "scripts", "build")
	writeExecutable(t, filepath.Join(build, name), "#!/bin/sh\necho attempt >>\"$BILLET_TEST_ROOT/"+name+".attempts\"\n"+body)
	fx.plan = append(fx.plan[:1:1], append([]planStep{
		{ID: name, Kind: "shell", Execute: "root", Script: "images/ubuntu/scripts/build/" + name},
	}, fx.plan[1:]...)...)
	if retried {
		fx.differences = "retry\t" + name + "\t*\tits downloads fail now and then\n"
	}
	writeTreeFile(t, fx.root, "etc/environment", "PATH=/usr/bin:/bin\n")

	return fx
}

func attempts(t *testing.T, fx runnerFixture, name string) int {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(fx.root, name+".attempts"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return strings.Count(string(raw), "attempt")
}

// A RETRIED STEP RUNS AGAIN ONLY FROM WHERE IT STARTED: one that fails once and
// then passes is run twice when its difference retries it and stops the build
// when none does; one that changed /etc/environment before failing is not run
// again, because its second attempt would append what its first already did; one
// whose /etc/environment cannot be read is not run at all; and one that never
// passes stops after its three attempts, by name.
func TestARetriedStepRunsAgainOnlyFromWhereItStarted(t *testing.T) {
	t.Parallel()

	flaky := "n=$(cat \"$BILLET_TEST_ROOT/flaky.sh.attempts\" | wc -l)\n[ \"$n\" -ge 2 ] || exit 5\n"

	fx := retryFixture(t, "flaky.sh", flaky, true)
	output, _, err := runRunner(t, fx)
	if err != nil || attempts(t, fx, "flaky.sh") != 2 ||
		!strings.Contains(output, "flaky.sh failed with status 5 on attempt 1 of 3; retrying") {
		t.Errorf("a retried step that fails once: %v after %d attempts:\n%s", err, attempts(t, fx, "flaky.sh"), output)
	}

	fx = retryFixture(t, "flaky.sh", flaky, false)
	output, _, err = runRunner(t, fx)
	if err == nil || attempts(t, fx, "flaky.sh") != 1 || !strings.Contains(output, "step 2 flaky.sh failed with status 5\n") {
		t.Errorf("a step no difference retries: %v after %d attempts:\n%s", err, attempts(t, fx, "flaky.sh"), output)
	}

	fx = retryFixture(t, "appends.sh", "echo PSModulePath=/usr/share/az >>\"$BILLET_TEST_ROOT/etc/environment\"\nexit 5\n", true)
	output, _, err = runRunner(t, fx)
	if err == nil || attempts(t, fx, "appends.sh") != 1 ||
		!strings.Contains(output, "after changing /etc/environment, so a retry would not start where this attempt did") {
		t.Errorf("a step that changed /etc/environment and failed: %v after %d attempts:\n%s",
			err, attempts(t, fx, "appends.sh"), output)
	}

	fx = retryFixture(t, "never.sh", "exit 4\n", true)
	output, _, err = runRunner(t, fx)
	if err == nil || attempts(t, fx, "never.sh") != 3 ||
		!strings.Contains(output, "step 2 never.sh failed with status 4 on each of its 3 attempts") {
		t.Errorf("a step that never passes: %v after %d attempts:\n%s", err, attempts(t, fx, "never.sh"), output)
	}

	// AN ANSWER OF NOTHING, OR ONE CUT SHORT, IS NO DIGEST: two of them would compare
	// equal.
	for _, answer := range []string{"empty", "cut", "twice"} {
		fx = retryFixture(t, "flaky.sh", flaky, true)
		fx.env = append(fx.env, "BILLET_TEST_CKSUM="+answer)
		output, _, err = runRunner(t, fx)
		if err == nil || attempts(t, fx, "flaky.sh") != 0 ||
			!strings.Contains(output, "could not read /etc/environment before an attempt it may retry") {
			t.Errorf("a retry whose digest came back %s: %v after %d attempts:\n%s",
				answer, err, attempts(t, fx, "flaky.sh"), output)
		}
	}

	fx = retryFixture(t, "flaky.sh", flaky, true)
	if err := os.Remove(filepath.Join(fx.root, "etc", "environment")); err != nil {
		t.Fatal(err)
	}
	output, _, err = runRunner(t, fx)
	if err == nil || attempts(t, fx, "flaky.sh") != 0 ||
		!strings.Contains(output, "could not read /etc/environment before an attempt it may retry") {
		t.Errorf("a retry that cannot read /etc/environment: %v after %d attempts:\n%s",
			err, attempts(t, fx, "flaky.sh"), output)
	}
}

// A RETRY WAITS, AND LOOKS AGAIN BEFORE IT RUNS: an attempt that failed with
// /etc/environment as it found it, which then changed while the retry waited, as an
// attempt its driver lost may still be running and change it, is not run again.
// The wait is a stand-in that makes the change itself, so nothing here races.
func TestARetryLooksAgainBeforeItRuns(t *testing.T) {
	t.Parallel()

	fx := retryFixture(t, "lingers.sh", "exit 5\n", true)
	fakes := t.TempDir()
	writeExecutable(t, filepath.Join(fakes, "sleep"),
		"#!/bin/sh\necho \"slept $1\" >>\"$BILLET_TEST_ROOT/slept\"\necho LATE=1 >>\"$BILLET_TEST_ROOT/etc/environment\"\n")
	fx.env = append(fx.env, "BILLET_RI_RETRY_WAIT=7", "PATH="+fakes+":"+os.Getenv("PATH"))
	output, _, err := runRunner(t, fx)
	if err == nil || attempts(t, fx, "lingers.sh") != 1 ||
		!strings.Contains(output, "changed while its retry waited, so an attempt may still be running") {
		t.Errorf("a step whose /etc/environment changed during the wait: %v after %d attempts:\n%s",
			err, attempts(t, fx, "lingers.sh"), output)
	}
	if slept, err := os.ReadFile(filepath.Join(fx.root, "slept")); err != nil || string(slept) != "slept 7\n" {
		t.Errorf("the retry waited %q (%v), want once for its seven seconds", slept, err)
	}
}

// ONLY A SCRIPT IS RETRIED: a retry naming a file step or the reboot stops the
// build before anything runs.
func TestARetryOfAStepThatIsNotAScriptStopsTheBuild(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"file:/imagegeneration/asset.txt", "inline:reboot"} {
		fx := newRunnerFixture(t)
		fx.differences = "retry\t" + id + "\t*\tnot a script\n"
		output, calls, err := runRunner(t, fx)
		if err == nil || !strings.Contains(output, "which is not a script step of plan.json") || len(calls) != 0 {
			t.Errorf("%s: answered %v after %d target calls, want a refusal before any:\n%s", id, err, len(calls), output)
		}
	}
}

// THE REAL DIFFERENCE LIST RETRIES BOTH STEPS THAT DOWNLOAD FROM THE POWERSHELL
// GALLERY, FOR EVERY TARGET (#993): the Az modules' download was answered truncated
// on 2026-11-16, and the modules step reads the same gallery.
func TestTheRealDifferenceListRetriesThePowerShellGallerySteps(t *testing.T) {
	t.Parallel()

	differences, err := os.ReadFile(filepath.Join(runnerImagesDir, "differences.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range runnerImagesScopes {
		retried := map[string]bool{}
		for _, line := range strings.Split(string(differences), "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) != 4 || fields[0] != "retry" {
				continue
			}
			if fields[2] == "*" || slices.Contains(strings.Split(fields[2], ","), sc.name) {
				retried[fields[1]] = true
			}
		}
		for _, id := range []string{"Install-PowerShellModules.ps1", "Install-PowerShellAzModules.ps1"} {
			if !retried[id] {
				t.Errorf("%s: %s is not retried", sc.name, id)
			}
		}
	}
}

// runCredentials runs github-api-credentials.sh with TOKEN in a file, into a new
// directory, and returns the directory, the output, and the exit error. PREFIX
// runs before the script (`bash -x`, say).
func runCredentials(t *testing.T, token string, prefix []string, env ...string) (string, string, error) {
	t.Helper()

	dir := t.TempDir()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := append(append([]string{}, prefix...), "./github-api-credentials.sh", tokenFile, dir, "/run/billet-ri/github")
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()

	return dir, string(output), err
}

// THE CREDENTIAL IS TWO FILES, EACH ITS OWNER'S ALONE: a netrc naming the API's host
// and nothing else, and a .curlrc naming that netrc where its reader sees it. A
// token that is not a token's characters, an empty one, and an API that is neither
// GitHub's nor a local stand-in are refused, and the token is never quoted.
func TestTheGitHubCredentialIsANetrcForTheAPIAlone(t *testing.T) {
	t.Parallel()

	dir, output, err := runCredentials(t, aToken+"\n", nil)
	if err != nil {
		t.Fatalf("github-api-credentials.sh: %v\n%s", err, output)
	}
	for name, want := range map[string]string{
		"netrc":   "machine api.github.com login x-access-token password " + aToken + "\n",
		".curlrc": "netrc-file = \"/run/billet-ri/github/netrc\"\n",
	} {
		path := filepath.Join(dir, name)
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s is not its owner's alone (%v)", name, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Errorf("the directory holds %d entries (%v), want the two files", len(entries), err)
	}

	for name, tc := range map[string]struct {
		token  string
		env    []string
		clause string
	}{
		"a space":        {"ghs_abc def", nil, "holds a character a GitHub token does not, or is more than one line (11 bytes read)"},
		"a newline":      {"ghs_abc\nmachine evil.test", nil, "holds a character a GitHub token does not"},
		"a NUL":          {"ghs_abc\x00def\n", nil, "holds a character a GitHub token does not"},
		"a second line":  {"ghs_abc\nghs_def\n", nil, "is more than one line"},
		"trailing lines": {"ghs_abcdef\n\n\n", nil, "is more than one line"},
		"empty":          {"\n", nil, "the token file is empty"},
		"another host":   {aToken, []string{"BILLET_GITHUB_API=https://api.github.com.evil.test"}, "neither GitHub's API nor a local stand-in"},
		"plain http":     {aToken, []string{"BILLET_GITHUB_API=http://api.github.com"}, "neither GitHub's API nor a local stand-in"},
		"no local port":  {aToken, []string{"BILLET_GITHUB_API=http://127.0.0.1:"}, "neither GitHub's API nor a local stand-in"},
		"a local path":   {aToken, []string{"BILLET_GITHUB_API=http://127.0.0.1:80/x"}, "neither GitHub's API nor a local stand-in"},
	} {
		dir, output, err := runCredentials(t, tc.token, nil, tc.env...)
		if err == nil || !strings.Contains(output, tc.clause) {
			t.Errorf("%s: answered %v, want a refusal saying %q:\n%s", name, err, tc.clause, output)
		}
		if strings.Contains(output, "abc") || strings.Contains(output, aToken[:20]) {
			t.Errorf("%s: the refusal quotes the token: %s", name, output)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("%s: a refused token left %d files (%v)", name, len(entries), err)
		}
	}
}

// THE TOKEN IS IN NO TRACE AND NO CHILD'S ENVIRONMENT: run under `bash -x`, the
// writer prints no expansion of it; and a caller that exported a variable named as
// the writer's own does not hand the token to the commands the writer runs.
func TestTheGitHubCredentialWriterLeaksTheTokenNowhere(t *testing.T) {
	t.Parallel()

	_, output, err := runCredentials(t, aToken, []string{"bash", "-x"})
	if err != nil || strings.Contains(output, aToken[:20]) {
		t.Errorf("under bash -x: %v, and the trace holds the token: %v", err, strings.Contains(output, aToken[:20]))
	}

	fakes := t.TempDir()
	seen := filepath.Join(fakes, "seen")
	writeExecutable(t, filepath.Join(fakes, "chmod"), "#!/bin/sh\nprintf '%s\\n' \"${token-}\" >>"+seen+"\nexec /bin/chmod \"$@\"\n")
	writeExecutable(t, filepath.Join(fakes, "rm"), "#!/bin/sh\nprintf '%s\\n' \"${token-}\" >>"+seen+"\nexec /bin/rm \"$@\"\n")
	// AN EXPORTED NAME, AND THEN ALLEXPORT: each would export what is assigned.
	for name, prefix := range map[string][]string{"an exported token": nil, "allexport": {"bash", "-a"}} {
		if err := os.Remove(seen); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_, output, err = runCredentials(t, aToken, prefix, "PATH="+fakes+":"+os.Getenv("PATH"), "token=sentinel")
		if err != nil {
			t.Fatalf("%s: github-api-credentials.sh: %v\n%s", name, err, output)
		}
		children, err := os.ReadFile(seen)
		if err != nil {
			t.Fatalf("%s: no child of the writer was run through the stand-ins: %v", name, err)
		}
		if strings.Contains(string(children), aToken[:20]) {
			t.Errorf("%s: a child of the writer was handed the token in its environment", name)
		}
	}

	// A FIFO IS REFUSED BEFORE IT IS READ, which would hold the writer for ever.
	fifo := filepath.Join(t.TempDir(), "token")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// BOUNDED, AND IN A GROUP OF ITS OWN, so a writer that opened the FIFO fails here
	// rather than at the suite's timeout, and leaves no reader of it behind.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "./github-api-credentials.sh", fifo, t.TempDir(), "/run/billet-ri/github")
	inGroup(cmd)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the writer was still reading the FIFO when its bound ran out")
	}
	if err == nil || !strings.Contains(string(out), "not a regular file of a token's size") {
		t.Errorf("a FIFO was answered %v:\n%s", err, out)
	}
}

// THE BUILD COPIES THE TOKEN BESIDE IT, ON THE tmpfs ITS GIVER KEEPS IT ON (#993):
// given a token file on a tmpfs, a fresh directory beside it holds a copy and the
// curl configuration, each its owner's alone; a token directory not shown to be a
// tmpfs, or one whose filesystem cannot be read, a token file that cannot be read,
// and one larger than a token are refused with nothing written; no token file is an
// anonymous build, said so; and forgetting removes the copy and leaves the token
// its giver owns. What is beside the token is read before the forget whatever the
// outcome, so a write before a refusal shows.
func TestTheGuestBuildKeepsItsTokenOnATmpfs(t *testing.T) {
	t.Parallel()

	scriptsDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		fs, clause                               string
		file, unreadable, large, link, linkedDir bool
		refused, written                         bool
	}{
		"a tmpfs": {fs: "tmpfs", file: true, written: true},
		// THE DIRECTORY AS IT IS: stat is asked about it, and the copy made in it,
		// never through the link.
		"through a linked directory": {fs: "tmpfs", file: true, linkedDir: true, written: true},
		"a disk":                     {fs: "ext2/ext3", file: true, clause: "not a tmpfs; refusing to write copies of it to a disk", refused: true},
		"no answer":                  {fs: "fail", file: true, clause: "could not tell what filesystem", refused: true},
		"no file":                    {fs: "tmpfs", file: true, unreadable: true, clause: "which cannot be read", refused: true},
		// THE BUILD'S OWN REFUSAL, before anything is copied: the writer would refuse
		// the copy too, once it was on the tmpfs.
		"too large": {fs: "tmpfs", file: true, large: true, clause: "which is not a regular file of a token's size", refused: true},
		"no token":  {fs: "tmpfs", clause: "ask GitHub's API anonymously"},
		"a link":    {fs: "tmpfs", file: true, link: true, clause: "which is a symbolic link", refused: true},
	} {
		given, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		fakes, kept := t.TempDir(), t.TempDir()
		writeExecutable(t, filepath.Join(fakes, "stat"), "#!/bin/sh\nfor last; do :; done\n"+
			"[ \"$last\" = \""+given+"\" ] || { echo \"stat asked about $last\" >&2; exit 1; }\n"+
			"[ \"$BILLET_TEST_FS\" != fail ] || exit 1\necho \"$BILLET_TEST_FS\"\n")
		tokenFile := ""
		if tc.file {
			tokenFile = filepath.Join(given, "token")
			body := aToken + "\n"
			if tc.large {
				body = strings.Repeat("a", 5000)
			}
			switch {
			case tc.link:
				elsewhere := filepath.Join(t.TempDir(), "token")
				if err := os.WriteFile(elsewhere, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, tokenFile); err != nil {
					t.Fatal(err)
				}
			case !tc.unreadable:
				if err := os.WriteFile(tokenFile, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.linkedDir {
				linked := filepath.Join(t.TempDir(), "linked")
				if err := os.Symlink(given, linked); err != nil {
					t.Fatal(err)
				}
				tokenFile = filepath.Join(linked, "token")
			}
		}
		script := "set -euo pipefail\nSCRIPT_DIR=" + scriptsDir + "\nGITHUB_CREDENTIALS=''\n" +
			"TRIAL_GITHUB_DIR=/var/lib/billet-github-api\nGITHUB_API_TOKEN_FILE=$BILLET_TEST_TOKEN_FILE\n" +
			guestImageFunction(t, "prepare_github_credentials") + "\n" + guestImageFunction(t, "forget_github_credentials") + "\n" +
			"status=0\nprepare_github_credentials || status=$?\necho \"status=$status\"\necho \"credentials=$GITHUB_CREDENTIALS\"\n" +
			"for f in \"" + given + "\"/build.*/* \"" + given + "\"/build.*/.curlrc; do [ ! -e \"$f\" ] || cp -p \"$f\" " + kept + "/; done\n" +
			"forget_github_credentials\n"
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+fakes+":"+os.Getenv("PATH"), "BILLET_TEST_FS="+tc.fs, "BILLET_TEST_TOKEN_FILE="+tokenFile)
		out, err := cmd.CombinedOutput()
		output := string(out)
		if err != nil {
			t.Fatalf("%s: the harness failed: %v\n%s", name, err, output)
		}

		wantStatus := "status=0"
		if tc.refused {
			wantStatus = "status=1"
		}
		if tc.written && !strings.Contains(output, "credentials="+given+"/build.") {
			t.Errorf("%s: the copy was not made in %s itself:\n%s", name, given, output)
		}
		if !strings.Contains(output, wantStatus) || !strings.Contains(output, tc.clause) {
			t.Errorf("%s: answered %q, want %s saying %q", name, output, wantStatus, tc.clause)
		}
		if strings.Contains(output, aToken[:20]) {
			t.Errorf("%s: the output quotes the token", name)
		}
		_, statErr := os.Stat(filepath.Join(kept, "netrc"))
		if written := statErr == nil; written != tc.written {
			t.Errorf("%s: the credential was written: %v, want %v", name, written, tc.written)
		}
		if tc.written {
			for file, want := range map[string]string{
				"token": aToken + "\n", "netrc": "machine api.github.com login x-access-token password " + aToken + "\n",
				// FOR WHERE THE TRIAL'S COPY SEES IT, never the host's own path.
				".curlrc": "netrc-file = \"/var/lib/billet-github-api/netrc\"\n",
			} {
				got, err := os.ReadFile(filepath.Join(kept, file))
				if err != nil || string(got) != want {
					t.Errorf("%s: %s holds %d bytes (%v), not what was given", name, file, len(got), err)
				}
				if info, err := os.Stat(filepath.Join(kept, file)); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s: %s is not its owner's alone (%v)", name, file, err)
				}
			}
		}
		left, err := os.ReadDir(given)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range left {
			if e.Name() != "token" {
				t.Errorf("%s: forgetting left %s beside the token", name, e.Name())
			}
		}
	}
}

// A TOKEN UNDER THE WORKSPACE IS REFUSED BEFORE THE WORKSPACE IS CLEARED: the build
// unmounts and deletes what is under WORK as it starts, the caller's token with it;
// a token beside the workspace, or one whose name merely begins with it, is not
// under it, and main asks before anything is cleared.
func TestATokenUnderTheWorkspaceIsRefused(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for name, tc := range map[string]struct {
		credentials string
		refused     bool
	}{
		"under it":        {credentials: "work/tok/build.abc123", refused: true},
		"the workspace":   {credentials: "work", refused: true},
		"beside it":       {credentials: "tok/build.abc123"},
		"a longer name":   {credentials: "work2/build.abc123"},
		"no token":        {},
		"through a link":  {credentials: "link/build.abc123", refused: true},
		"that is not one": {credentials: "gone/build.abc123", refused: true},
	} {
		dir := filepath.Join(root, strings.ReplaceAll(name, " ", "-"))
		for _, d := range []string{"work/tok/build.abc123", "tok/build.abc123", "work2/build.abc123"} {
			if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join(dir, "work"), filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		credentials := ""
		if tc.credentials != "" {
			credentials = filepath.Join(dir, tc.credentials)
		}
		work, err := filepath.EvalSymlinks(filepath.Join(dir, "work"))
		if err != nil {
			t.Fatal(err)
		}
		script := "set -euo pipefail\nGITHUB_CREDENTIALS=$BILLET_TEST_CREDENTIALS\nWORK=$BILLET_TEST_WORK\n" +
			guestImageFunction(t, "credentials_outside_work") + "\nstatus=0\ncredentials_outside_work || status=$?\necho \"status=$status\"\n"
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
		cmd.Env = append(os.Environ(), "BILLET_TEST_CREDENTIALS="+credentials, "BILLET_TEST_WORK="+work)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: the harness failed: %v\n%s", name, err, out)
		}
		if refused := !strings.Contains(string(out), "status=0"); refused != tc.refused {
			t.Errorf("%s: refused %v, want %v:\n%s", name, refused, tc.refused, out)
		}
	}

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}
	build := string(raw)
	start := strings.Index(build, "\nmain() {")
	if start < 0 {
		t.Fatal("build-guest-image.sh has no main")
	}
	main := build[start:]
	asked, resolved := strings.Index(main, "credentials_outside_work || exit 1"), strings.Index(main, `WORK=$(realpath -m -- "$WORK")`)
	cleared := strings.Index(main, `clear_stale_mount "$rootfs"`)
	if asked < 0 || resolved < 0 || cleared < 0 || asked < resolved || asked > cleared {
		t.Errorf("main asks where the token is at %d, after WORK is resolved at %d and before it is cleared at %d: want all three in that order",
			asked, resolved, cleared)
	}
}

// THE BUILD HANDS THE RUNNER THE TOKEN IT HOLDS, AND NOTHING WITHOUT ONE: the
// production call names the credential directory's token file to
// run-runner-images.sh, and an empty name when the build holds no token.
func TestTheGuestBuildHandsTheRunnerItsTokenFile(t *testing.T) {
	t.Parallel()

	for _, credentials := range []string{"/run/billet-guest-github.abc123", ""} {
		dir, rootfs, work := t.TempDir(), t.TempDir(), t.TempDir()
		seen := filepath.Join(dir, "seen")
		writeExecutable(t, filepath.Join(dir, "runner-images-nspawn.sh"), "#!/bin/sh\nexit 0\n")
		writeExecutable(t, filepath.Join(dir, "run-runner-images.sh"),
			"#!/bin/sh\nprintf 'file=%s\\n' \"${BILLET_RI_GITHUB_TOKEN_FILE-unset}\" >"+seen+"\n")
		writeTreeFile(t, dir, "runner-images/source-manifest.py", "")
		writeTreeFile(t, rootfs, "etc/resolv.conf", "nameserver 127.0.0.53\n")
		writeTreeFile(t, rootfs, "var/tmp/.keep", "")
		script := "set -euo pipefail\nSCRIPT_DIR=" + dir + "\nWORK=" + work + "\nSCOPE=guest-x64\n" +
			"RUNNER_IMAGES_BOOTED=''\nRUNNER_IMAGES_STUCK=''\nGITHUB_CREDENTIALS='" + credentials + "'\n" +
			guestImageFunction(t, "stop_runner_images") + "\n" + guestImageFunction(t, "run_runner_images_build") + "\n" +
			"run_runner_images_build " + rootfs + "\n"
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run_runner_images_build: %v\n%s", err, out)
		}
		got, err := os.ReadFile(seen)
		if err != nil {
			t.Fatalf("the runner was never run: %v", err)
		}
		want := "file=\n"
		if credentials != "" {
			want = "file=" + credentials + "/token\n"
		}
		if string(got) != want {
			t.Errorf("with credentials %q, the runner was handed %q, want %q", credentials, got, want)
		}
	}
}

// THE BUILD PREPARES ITS CREDENTIAL BEFORE THE TEMPLATE AND FORGETS IT AFTER THE
// TRIAL, which is everything that asks GitHub's API: main calls them in that order,
// held here because the units above stand GITHUB_CREDENTIALS up themselves.
func TestTheGuestBuildHoldsItsCredentialFromBeforeTheTemplateToAfterTheTrial(t *testing.T) {
	t.Parallel()

	// FROM ITS DEFINITION TO ITS CALL: main holds the agent's own functions in a
	// heredoc, so its first closing brace is not its own.
	source := readScriptFile(t, "build-guest-image.sh")
	start := strings.Index(source, "\nmain() {\n")
	end := strings.LastIndex(source, "\nmain \"$@\"")
	if start < 0 || end < start {
		t.Fatal("build-guest-image.sh has no main")
	}
	main := source[start:end]
	at := func(call string) int {
		i := strings.Index(main, call)
		if i < 0 {
			t.Fatalf("main never calls %q", call)
		}

		return i
	}
	prepare, template := at("\tprepare_github_credentials\n"), at("run_runner_images_build \"$rootfs\"")
	trial, forget := at("trial_completion \"$img\""), at("\tforget_github_credentials || exit 1\n")
	if prepare >= template || template >= trial || trial >= forget {
		t.Errorf("main prepares at %d, runs the template at %d, the trial at %d and forgets at %d; want them in that order",
			prepare, template, trial, forget)
	}
}

// guestBuildStep is one step of the guest build's job, as the tests read it.
type guestBuildStep struct {
	ID      string            `yaml:"id"`
	Name    string            `yaml:"name"`
	If      string            `yaml:"if"`
	Run     string            `yaml:"run"`
	Env     map[string]string `yaml:"env"`
	Timeout int               `yaml:"timeout-minutes"`
}

// guestBuildSteps are the build job's steps in order.
func guestBuildSteps(t *testing.T) []guestBuildStep {
	t.Helper()

	var workflow struct {
		Jobs map[string]struct {
			Steps []guestBuildStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "guest-image-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}

	return workflow.Jobs["build"].Steps
}

// THE WORKFLOW ON MAIN HANDS THE BUILD ITS TOKEN AS A FILE, AND THE SOURCE FETCH A
// DEADLINE (#993): the token's step comes just before the build, which holds no
// credential in its own environment and keeps the file's path across sudo by name;
// a removal that always runs comes after it; and the fetch step is cut off at 120
// minutes, past the fetcher's own deadline, so the fetcher names what it was still
// fetching before the runner ends it.
func TestTheGuestBuildIsGivenItsTokenAndTheFetchADeadline(t *testing.T) {
	t.Parallel()

	fetcher, err := os.ReadFile("fetch-image-sources.py")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`"BILLET_SOURCES_DEADLINE", "(\d+)"`).FindSubmatch(fetcher)
	if m == nil {
		t.Fatal("fetch-image-sources.py names no default deadline")
	}
	deadline, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}

	steps, order := map[string]guestBuildStep{}, map[string]int{}
	for i, s := range guestBuildSteps(t) {
		steps[s.Name] = s
		order[s.Name] = i + 1
	}
	if h, b, r := order["Hand the build GitHub's API token"], order["Build the root filesystem"],
		order["Remove the GitHub API token"]; h == 0 || b != h+1 || r != b+1 {
		t.Errorf("the token is handed at step %d, the build is step %d and the removal step %d; want them in a row",
			h, b, r)
	}
	hand, build, remove, fetch := steps["Hand the build GitHub's API token"], steps["Build the root filesystem"],
		steps["Remove the GitHub API token"], steps["Fetch the corresponding source"]
	if hand.ID != "token" || hand.Env["API_TOKEN"] != "${{ github.token }}" || strings.Contains(hand.Run, "${{") {
		t.Errorf("the token is not the job's own, handed to its step's shell alone: %+v", hand.Env)
	}
	// THE FILE AND THE DIRECTORY BY THE TOKEN STEP'S OWN OUTPUTS, which nothing the
	// job inherits stands in for; no credential itself.
	if build.Env["BILLET_GITHUB_API_TOKEN_FILE"] != "${{ steps.token.outputs.file }}" ||
		remove.Env["TOKEN_DIR"] != "${{ steps.token.outputs.dir }}" {
		t.Errorf("the build is told %q and the removal %q, want the token step's outputs",
			build.Env["BILLET_GITHUB_API_TOKEN_FILE"], remove.Env["TOKEN_DIR"])
	}
	for k, v := range build.Env {
		if strings.Contains(v, "github.token") || strings.Contains(v, "secrets.") {
			t.Errorf("the build's own environment holds a credential in %s", k)
		}
	}
	preserved := regexp.MustCompile(`sudo --preserve-env=([A-Z_,]+) `).FindStringSubmatch(build.Run)
	if len(preserved) < 2 || !slices.Contains(strings.Split(preserved[1], ","), "BILLET_GITHUB_API_TOKEN_FILE") {
		t.Errorf("sudo does not keep BILLET_GITHUB_API_TOKEN_FILE for the build: %q", build.Run)
	}
	if remove.If != "always()" {
		t.Errorf("the token's removal does not always run: %q", remove.If)
	}
	if fetch.Timeout != 120 || fetch.Timeout*60 <= deadline {
		t.Errorf("the fetch step is cut off at %d minutes, want 120, past the fetcher's own deadline of %d seconds",
			fetch.Timeout, deadline)
	}
}

// tokenOptions say how the stand-ins answer: mktemp and mount (ok or fail), stat
// (the filesystem it names), umount (ok or busy), mountpoint (error, or anything
// else to answer from the table); stray leaves a trial's bind of the
// build's copy mounted, as a build killed before its traps does; handed false runs
// the removal as a job whose token step never ran.
type tokenOptions struct {
	mktemp, mount, fs, umount, mountpoint, findmnt, sort string
	stray, handed                                        bool
	// strayAt is where the stray bind is, under the job's root: work/trial/merged
	// when empty.
	strayAt string
	// covered mounts another's filesystem over the token's directory, on top of the
	// job's tmpfs, before the removal runs.
	covered bool
	// told is the directory the removal is told, in place of the token step's
	// output, when it is not empty.
	told string
}

// tokenRun is what the two steps answered and left.
type tokenRun struct {
	root, dir, src, bind, env, mounts, hand, remove, argv string
	handErr, removeErr                                    error
	// outputs is what the token step said in $GITHUB_OUTPUT; tokenBefore whether
	// the token file existed once the token step was done, before the removal ran.
	outputs     map[string]string
	tokenBefore bool
	// temp is the removal's RUNNER_TEMP, for what it leaves there; ran what the removal
	// ran of the stand-ins, a line each.
	temp, ran string
}

// othersMounts are mounts the token's steps did not make, in the stand-ins' table.
const othersMounts = "/srv/other\tother-source\n/srv/prefixed\tbillet-guest-api-token-x1y2z3extra\n" +
	"/srv/bracketed\tbillet-guest-api-token-x1y2z3[x\n/srv/sourceless\t\n"

// tokenSteps runs the workflow's token step, and then its removal, as GitHub's
// runner runs a step (bash -eo pipefail), against stand-ins for sudo, mktemp,
// mount, umount, mountpoint, findmnt and stat that keep a mount table of target
// and source in a file, answer as util-linux was measured to (mountpoint 32 for a
// directory that is not one, findmnt -S listing a bind of the tmpfs's directory
// under its source), and log every argv and whether each saw API_TOKEN.
func tokenSteps(t *testing.T, o tokenOptions) tokenRun {
	t.Helper()

	steps := map[string]guestBuildStep{}
	for _, s := range guestBuildSteps(t) {
		steps[s.Name] = s
	}
	root, fakes := t.TempDir(), t.TempDir()
	r := tokenRun{root: root, dir: filepath.Join(root, "var", "lib", "billet-guest-api-token.x1y2z3"),
		src: "billet-guest-api-token-x1y2z3", env: filepath.Join(root, "github_env"),
		mounts: filepath.Join(root, "mounts"), argv: filepath.Join(root, "argv")}
	merged := o.strayAt
	if merged == "" {
		merged = filepath.Join("work", "trial", "merged")
	}
	r.bind = filepath.Join(root, merged) + r.dir + "/build.abc123"
	if err := os.MkdirAll(filepath.Dir(r.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.env, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log := "echo \"$(basename \"$0\") $* API_TOKEN=${API_TOKEN-unset}\" >>" + r.argv + "\n"
	for name, body := range map[string]string{
		"sudo": "#!/bin/sh\n" + log + "exec \"$@\"\n",
		// THE TEMPLATE ASKED FOR, or nothing, for a directory (a file is the real
		// mktemp's): a stand-in that ignored it would pass a step that asked for
		// something else.
		"mktemp": "#!/bin/sh\n" + log + "[ \"$1\" = -d ] || exec /usr/bin/mktemp \"$@\"\n[ \"$BILLET_TEST_MKTEMP\" = ok ] || exit 1\n" +
			"[ \"$#\" -eq 2 ] && [ \"$1\" = -d ] && [ \"$2\" = /var/lib/billet-guest-api-token.XXXXXX ] || { echo \"mktemp $*\" >&2; exit 1; }\n" +
			"mkdir -m 0700 " + r.dir + " && echo " + r.dir + "\n",
		// THE TABLE IS A TARGET AND A SOURCE A LINE, TAB-SEPARATED, each path whole.
		"mount": "#!/bin/sh\n" + log + `[ "$BILLET_TEST_MOUNT" = ok ] || exit 32
[ "$#" -eq 6 ] && [ "$1" = -t ] && [ "$2" = tmpfs ] && [ "$3" = -o ] && [ "$4" = size=1m,mode=0700 ] ||
	{ echo "mount $*" >&2; exit 1; }
printf '%s\t%s\n' "$6" "$5" >>` + r.mounts + "\n",
		// THE LAST MOUNT ON A TARGET GOES; THE tmpfs, AND WHAT WAS ON IT, ONLY WITH ITS
		// LAST MOUNT. The path is matched whole, through ENVIRON, never awk -v, which
		// would decode it.
		// AND SAYS WHAT THE tmpfs STILL HELD when it was asked: a bind detached
		// lazily would go on reaching it.
		"umount": "#!/bin/sh\n" + log + "echo \"held $(find " + r.dir + " -mindepth 1 | wc -l | tr -d ' ')\" >>" + r.argv + "\n" +
			`[ "$#" -eq 2 ] && [ "$1" = -- ] || { echo "umount $*" >&2; exit 1; }
shift
[ "$BILLET_TEST_UMOUNT" = ok ] || { echo "umount: $1: target is busy" >&2; exit 32; }
d=$1 awk -F '\t' '{ line[NR] = $0; if ($1 == ENVIRON["d"]) last = NR } END { for (i = 1; i <= NR; i++) if (i != last) print line[i]; exit last ? 0 : 1 }' ` +
			r.mounts + " >" + r.mounts + ".new || { rm -f " + r.mounts + ".new; exit 32; }\nmv " + r.mounts + ".new " + r.mounts + "\n" +
			// GONE WITH THE LAST MOUNT OF ITS OWN SOURCE, judged by the source whole: a
			// name the job's opens is another tmpfs.
			"s=" + r.src + " awk -F '\\t' '$2 == ENVIRON[\"s\"] { f = 1 } END { exit f ? 0 : 1 }' " +
			r.mounts + " || find " + r.dir + " -mindepth 1 -delete\n",
		"mountpoint": "#!/bin/sh\n" + log + `[ "$BILLET_TEST_MOUNTPOINT" != error ] || exit 1
[ "$#" -eq 2 ] && [ "$1" = -q ] || { echo "mountpoint $*" >&2; exit 1; }
d=$2 awk -F '\t' '$1 == ENVIRON["d"] { f = 1 } END { exit f ? 0 : 32 }' ` + r.mounts + "\n",
		// THE WHOLE TABLE, as findmnt -J -l writes it, a mount with no source as null,
		// as the removal reads it; or a failure: fail fails every read, second the read
		// after the sweep alone, and empty answers that read with nothing, and success.
		"findmnt": "#!/bin/sh\n" + log + `[ "$BILLET_TEST_FINDMNT" != fail ] || exit 1
echo read >>` + r.mounts + `.reads
[ "$BILLET_TEST_FINDMNT" != second ] || [ "$(wc -l <` + r.mounts + `.reads)" -lt 2 ] || exit 1
[ "$BILLET_TEST_FINDMNT" != empty ] || [ "$(wc -l <` + r.mounts + `.reads)" -lt 2 ] || exit 0
[ "$#" -eq 5 ] && [ "$1" = --nofsroot ] && [ "$2" = -J ] && [ "$3" = -l ] && [ "$4" = -o ] && [ "$5" = TARGET,SOURCE ] ||
	{ echo "findmnt $*" >&2; exit 1; }
jq -Rn '{filesystems: [inputs | split("\t") | {target: .[0], source: (if .[1] == "" then null else .[1] end)}]}' <` + r.mounts + "\n",
		// sort SORTS, AND THEN FAILS under BILLET_TEST_SORT=fail: every target is
		// unmounted, and the sweep is still could-not-tell.
		"sort": "#!/bin/sh\n/usr/bin/sort \"$@\" || exit\n[ \"$BILLET_TEST_SORT\" != fail ] || exit 2\n",
		"stat": "#!/bin/sh\n" + log + "[ \"$#\" -eq 4 ] && [ \"$1 $2 $3\" = \"-f -c %T\" ] && [ \"$4\" = \"" + r.dir + "\" ] || { echo \"stat $*\" >&2; exit 1; }\n" +
			"[ \"$BILLET_TEST_FS\" != fail ] || exit 1\necho \"$BILLET_TEST_FS\"\n",
	} {
		writeExecutable(t, filepath.Join(fakes, name), body)
	}
	// NOT THE JOB'S: another source, one whose name the job's opens, and one with
	// no source at all; the removal leaves each as it was.
	if err := os.WriteFile(r.mounts, []byte(othersMounts), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+fakes+":"+os.Getenv("PATH"), "GITHUB_OUTPUT="+r.env,
		"BILLET_TEST_MKTEMP="+o.mktemp, "BILLET_TEST_MOUNT="+o.mount, "BILLET_TEST_FS="+o.fs, "BILLET_TEST_UMOUNT="+o.umount,
		"BILLET_TEST_MOUNTPOINT="+o.mountpoint, "BILLET_TEST_FINDMNT="+o.findmnt, "BILLET_TEST_SORT="+o.sort)
	// TRACED FROM THE START, as a runner with ACTIONS_STEP_DEBUG or a shell option
	// could run a step: each step must turn it off before it reads anything secret.
	run := func(script string, extra ...string) (string, error) {
		// AS GITHUB RUNS A STEP WITH NO shell: (bash -e), so the step's own pipefail is
		// what the tests see.
		cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-x", "-e", "-c", script)
		cmd.Env = append(append([]string{}, env...), extra...)
		out, err := cmd.CombinedOutput()

		return string(out), err
	}
	if o.handed {
		r.hand, r.handErr = run(steps["Hand the build GitHub's API token"].Run, "API_TOKEN="+aToken)
	}
	if o.stray {
		f, err := os.OpenFile(r.mounts, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		// AS findmnt --nofsroot NAMES A BIND: by the tmpfs's own source.
		if _, err := fmt.Fprintf(f, "%s\t%s\n", r.bind, r.src); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		// AND THE BUILD'S OWN COPY ON THE tmpfs, which the bind shows its trial.
		if _, err := os.Stat(r.dir); err == nil {
			if err := os.MkdirAll(filepath.Join(r.dir, "build.abc123"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"token", "netrc", ".curlrc"} {
				if err := os.WriteFile(filepath.Join(r.dir, "build.abc123", name), []byte(aToken+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if o.covered {
		f, err := os.OpenFile(r.mounts, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(f, "%s\tsomeone-elses\n", r.dir); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	written, err := os.ReadFile(r.env)
	if err != nil {
		t.Fatal(err)
	}
	// BY LINE, as the runner reads $GITHUB_OUTPUT: NAME=VALUE, the value the rest of it;
	// a line that is neither is one the runner would refuse.
	r.outputs = map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(written), "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		switch {
		case line == "":
		case !ok || k == "":
			t.Fatalf("the token step wrote an output line the runner would refuse: %q", line)
		default:
			r.outputs[k] = v
		}
	}
	// ABSENT ONLY ON ITS OWN ANSWER: any other error is no evidence either way; and
	// present only as the token, exactly, its owner's alone.
	switch info, err := os.Stat(filepath.Join(r.dir, "token")); {
	case err == nil:
		got, err := os.ReadFile(filepath.Join(r.dir, "token"))
		if err != nil {
			t.Fatal(err)
		}
		r.tokenBefore = string(got) == aToken+"\n" && info.Mode().Perm() == 0o600
		if !r.tokenBefore {
			t.Errorf("the token file holds %d bytes, mode %v, not the token, its owner's alone", len(got), info.Mode().Perm())
		}
	case !errors.Is(err, fs.ErrNotExist):
		t.Fatalf("could not tell whether the token was written: %v", err)
	}
	// THE REMOVAL IS TOLD THE DIRECTORY AS THE WORKFLOW TELLS IT, by the token step's
	// output, and by nothing else in its environment.
	told := r.outputs["dir"]
	if o.told != "" {
		told = o.told
	}
	r.temp = t.TempDir()
	before, err := os.ReadFile(r.argv)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	r.remove, r.removeErr = run(steps["Remove the GitHub API token"].Run, "TOKEN_DIR="+told, "RUNNER_TEMP="+r.temp)
	after, err := os.ReadFile(r.argv)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	r.ran = string(after[len(before):])

	return r
}

// THE TOKEN'S STEPS, RUN (#993): on a tmpfs named for the job the token is written
// to a fresh directory through stdin, the build is told its path and the removal
// its directory, no command the step runs is handed the token, and the removal
// unmounts it and removes the directory; a trial's bind a killed build left is
// unmounted too, before the tmpfs; a builder that cannot make or mount the
// directory builds anonymously and says so; a directory not shown to be a tmpfs
// gets no token and fails the step; a removal whose token step never ran touches
// nothing; and one that cannot unmount fails rather than leave the token unsaid.
func TestTheGuestBuildsTokenStepsLeaveNothingBehind(t *testing.T) {
	t.Parallel()

	ok := tokenOptions{mktemp: "ok", mount: "ok", fs: "tmpfs", umount: "ok", handed: true}
	gone := func(name string, r tokenRun) {
		t.Helper()
		if r.removeErr != nil {
			t.Errorf("%s: the removal failed: %v\n%s", name, r.removeErr, r.remove)
		}
		if table, err := os.ReadFile(r.mounts); err != nil || string(table) != othersMounts {
			t.Errorf("%s: the mounts left are not exactly those the steps did not make (%v):\n%s", name, err, table)
		}
		argv, err := os.ReadFile(r.argv)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(argv), "umount -- /srv/") {
			t.Errorf("%s: a mount the steps did not make was unmounted:\n%s", name, argv)
		}
		// EMPTIED BEFORE ANY UNMOUNT, through the tmpfs itself.
		if strings.Contains(string(argv), "umount --") && !strings.Contains(string(argv), "held 0\n") ||
			regexp.MustCompile(`held [1-9]`).Match(argv) {
			t.Errorf("%s: something was unmounted while the tmpfs still held files:\n%s", name, argv)
		}
		if strings.Contains(r.hand, aToken[:20]) || strings.Contains(r.remove, aToken[:20]) {
			t.Errorf("%s: a step's trace holds the token", name)
		}
		if _, err := os.Stat(r.dir); !os.IsNotExist(err) {
			t.Errorf("%s: the token's directory is still there after the removal (%v)", name, err)
		}
	}

	r := tokenSteps(t, ok)
	if r.handErr != nil || r.outputs["dir"] != r.dir || r.outputs["file"] != r.dir+"/token" || !r.tokenBefore {
		t.Fatalf("the token step answered %v, said %v, and wrote the token: %v\n%s", r.handErr, r.outputs, r.tokenBefore, r.hand)
	}
	argv, err := os.ReadFile(r.argv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), aToken[:20]) || strings.Contains(string(argv), "API_TOKEN=ghs_") {
		t.Errorf("a command the step ran was handed the token:\n%s", argv)
	}
	if !strings.Contains(string(argv), "mount -t tmpfs -o size=1m,mode=0700 "+r.src+" "+r.dir+" ") {
		t.Errorf("the tmpfs was not mounted under the job's own name:\n%s", argv)
	}
	gone("a tmpfs", r)

	// A REMOVAL THAT CANNOT UNMOUNT FAILS, and has still taken the token out of the
	// tmpfs, which whatever holds a mount of it goes on reaching.
	busy := ok
	busy.umount = "busy"
	r = tokenSteps(t, busy)
	if !r.tokenBefore {
		t.Errorf("the token step did not write the token where it said:\n%s", r.hand)
	}
	if left, err := os.ReadDir(r.dir); err != nil || len(left) != 0 {
		t.Errorf("a tmpfs that could not be unmounted still holds %d files (%v)", len(left), err)
	}
	if r.removeErr == nil || !strings.Contains(r.remove, "could not unmount every mount of "+r.src) {
		t.Errorf("a removal that could not unmount answered %v:\n%s", r.removeErr, r.remove)
	}

	// A TRIAL'S BIND A KILLED BUILD LEFT, which outlives the tmpfs's own mount, goes
	// first.
	stray := ok
	stray.stray = true
	r = tokenSteps(t, stray)
	gone("a stray bind", r)
	// A PATH IS UNMOUNTED AS IT IS, a space or a backslash in it included.
	for _, at := range []string{"work dir", `work\cdir`} {
		spaced := stray
		spaced.strayAt = filepath.Join(at, "trial", "merged")
		gone("a stray bind under "+at, tokenSteps(t, spaced))
	}

	// A SWEEP THAT FAILED IS NOT ONE THAT FINISHED, though every unmount in it did.
	sorted := stray
	sorted.sort = "fail"
	if r = tokenSteps(t, sorted); r.removeErr == nil {
		t.Errorf("a removal whose sweep failed succeeded:\n%s", r.remove)
	} else if argv, err := os.ReadFile(r.argv); err != nil || strings.Contains(string(argv), "umount --") {
		t.Errorf("a sweep whose list could not be made unmounted from it anyway (%v):\n%s", err, argv)
	}
	if left, err := os.ReadDir(r.temp); err != nil || len(left) != 0 {
		t.Errorf("a sweep whose list could not be made left %d files behind (%v)", len(left), err)
	}

	// ANOTHER'S FILESYSTEM ON TOP IS NOT THE JOB'S TO EMPTY: what a path at the
	// directory reaches is not the token's tmpfs, so nothing is deleted through it.
	covered := ok
	covered.covered = true
	if r = tokenSteps(t, covered); r.removeErr == nil {
		t.Errorf("a removal under another's mount succeeded:\n%s", r.remove)
	}
	if strings.Contains(r.ran, "sudo find") || !strings.Contains(r.ran, "findmnt --nofsroot") {
		t.Errorf("a removal under another's mount deleted through it, or never looked:\n%s", r.ran)
	}

	// TOLD AN ANCESTOR, the removal touches nothing.
	ancestor := ok
	ancestor.told = "/var/lib"
	if r = tokenSteps(t, ancestor); r.removeErr == nil || !strings.Contains(r.remove, "which is not a directory it makes") {
		t.Errorf("a removal told /var/lib answered %v:\n%s", r.removeErr, r.remove)
	}
	if r.ran != "" {
		t.Errorf("a removal told /var/lib ran something:\n%s", r.ran)
	}

	// A MOUNT TABLE THAT CANNOT BE READ IS NOT ONE WITH NOTHING LEFT IN IT, before the
	// sweep or after it.
	for knob, clause := range map[string]string{
		"fail":   "could not read the mount table, so",
		"second": "could not read the mount table again",
		"empty":  "could not read the mount table's mounts of",
	} {
		unread := stray
		unread.findmnt = knob
		r = tokenSteps(t, unread)
		if r.removeErr == nil || !strings.Contains(r.remove, clause) {
			t.Errorf("a removal whose mount table read %s answered %v, want %q:\n%s", knob, r.removeErr, clause, r.remove)
		}
	}

	for name, o := range map[string]tokenOptions{
		"a builder that cannot mount":          {mktemp: "ok", mount: "fail", fs: "tmpfs", umount: "ok", handed: true},
		"a builder that cannot make the place": {mktemp: "fail", mount: "ok", fs: "tmpfs", umount: "ok", handed: true},
	} {
		r = tokenSteps(t, o)
		if r.handErr != nil || !strings.Contains(r.hand, "asks GitHub's API anonymously") ||
			r.outputs["file"] != "" || r.tokenBefore {
			t.Errorf("%s: the step answered %v, said %v and wrote the token: %v\n%s", name, r.handErr, r.outputs, r.tokenBefore, r.hand)
		}
		gone(name, r)
	}

	// NOT SHOWN A tmpfs, OR NOT ANSWERED FOR: no token, judged before the removal ran.
	for name, fs := range map[string]string{"a disk": "ext2/ext3", "a stat that fails": "fail"} {
		o := ok
		o.fs = fs
		r = tokenSteps(t, o)
		if r.handErr == nil || r.tokenBefore || r.outputs["file"] != "" {
			t.Errorf("%s: the step answered %v, said %v and wrote the token: %v\n%s", name, r.handErr, r.outputs, r.tokenBefore, r.hand)
		}
		gone(name, r)
	}

	// A MOUNTPOINT THAT CANNOT TELL IS NOT ONE THAT SAYS NO.
	unsure := ok
	unsure.mountpoint = "error"
	r = tokenSteps(t, unsure)
	if r.removeErr == nil || !strings.Contains(r.remove, "could not be told not to be (mountpoint answered 1)") {
		t.Errorf("a removal whose mountpoint could not tell answered %v:\n%s", r.removeErr, r.remove)
	}

	never := ok
	never.handed = false
	r = tokenSteps(t, never)
	if r.removeErr != nil {
		t.Errorf("a removal whose token step never ran failed: %v\n%s", r.removeErr, r.remove)
	}
	if argv, err := os.ReadFile(r.argv); err == nil {
		t.Errorf("a removal whose token step never ran ran commands:\n%s", argv)
	}
}
