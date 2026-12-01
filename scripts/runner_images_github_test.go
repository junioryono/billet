package scripts_test

import (
	"context"
	"encoding/base64"
	"fmt"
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
	// CURL_HOME AN EMPTY DIRECTORY, so a step told of no credential reads none, not
	// whatever the machine running the test configured.
	fx.env = append(fx.env, "BILLET_RI_GITHUB_TOKEN_FILE="+filepath.Join(tokenDir, "token"),
		"BILLET_RI_GITHUB_DIR="+filepath.Join(fx.root, "run", "billet-ri"), "CURL_HOME="+t.TempDir(),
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
		if strings.Contains(place.text, aToken) || strings.Contains(place.text, aToken[:40]) {
			t.Errorf("the token is in %s", place.name)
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
	for _, r := range api.seen() {
		if r.auth != "" || r.path == "/rate_limit" {
			t.Errorf("an anonymous build asked for %s with credentials: %v", r.path, r.auth != "")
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
		"an error":    {rateLimit: answer(503, `{}`), clause: "answered HTTP 503", copied: true},
		"no limit":    {rateLimit: answer(200, `{}`), clause: "answered without a limit", copied: true},
		"no JSON":     {rateLimit: answer(200, `<html>`), clause: "answered without a limit", copied: true},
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
// /etc/environment as it found it, and then changed it while the retry waited, as
// an attempt its driver lost may still be running and do, is not run again.
func TestARetryLooksAgainBeforeItRuns(t *testing.T) {
	t.Parallel()

	fx := retryFixture(t, "lingers.sh", "( sleep 1; echo LATE=1 >>\"$BILLET_TEST_ROOT/etc/environment\" ) >/dev/null 2>&1 &\nexit 5\n", true)
	fx.env = append(fx.env, "BILLET_RI_RETRY_WAIT=3")
	output, _, err := runRunner(t, fx)
	if err == nil || attempts(t, fx, "lingers.sh") != 1 ||
		!strings.Contains(output, "changed while its retry waited, so an attempt may still be running") {
		t.Errorf("a step whose attempt changed /etc/environment during the wait: %v after %d attempts:\n%s",
			err, attempts(t, fx, "lingers.sh"), output)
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
		"a space":       {"ghs_abc def", nil, "holds a character a GitHub token does not (11 characters read)"},
		"a newline":     {"ghs_abc\nmachine evil.test", nil, "holds a character a GitHub token does not"},
		"empty":         {"\n", nil, "the token file is empty"},
		"another host":  {aToken, []string{"BILLET_GITHUB_API=https://api.github.com.evil.test"}, "neither GitHub's API nor a local stand-in"},
		"plain http":    {aToken, []string{"BILLET_GITHUB_API=http://api.github.com"}, "neither GitHub's API nor a local stand-in"},
		"no local port": {aToken, []string{"BILLET_GITHUB_API=http://127.0.0.1:"}, "neither GitHub's API nor a local stand-in"},
		"a local path":  {aToken, []string{"BILLET_GITHUB_API=http://127.0.0.1:80/x"}, "neither GitHub's API nor a local stand-in"},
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
	// BOUNDED, so a writer that opened the FIFO fails here rather than at the suite's
	// timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "./github-api-credentials.sh", fifo, t.TempDir(), "/run/billet-ri/github")
	// AND ITS OUTPUT GIVEN UP ON: a reader of the FIFO the kill does not reach holds
	// the pipe open.
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "not a regular file of a token's size") {
		t.Errorf("a FIFO was answered %v:\n%s", err, out)
	}
}

// THE BUILD HOLDS THE TOKEN ON A tmpfs, COPIED FROM THE FILE IT IS NAMED (#993):
// given a token file and a tmpfs, the credential directory holds the token and the
// curl configuration, each its owner's alone; a /run not shown to be a tmpfs, or
// one whose filesystem cannot be read, and a token file that cannot be read are
// refused with nothing written; no token file is an anonymous build, said so; and
// forgetting removes the directory. What is on the tmpfs is read before the forget
// whatever the outcome, so a write before a refusal shows.
func TestTheGuestBuildKeepsItsTokenOnATmpfs(t *testing.T) {
	t.Parallel()

	scriptsDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		fs, clause              string
		file, unreadable, large bool
		refused, written        bool
	}{
		"a tmpfs":   {fs: "tmpfs", file: true, written: true},
		"a disk":    {fs: "ext2/ext3", file: true, clause: "not a tmpfs; refusing to write the GitHub API token", refused: true},
		"no answer": {fs: "fail", file: true, clause: "could not tell what filesystem", refused: true},
		"no file":   {fs: "tmpfs", file: true, unreadable: true, clause: "which cannot be read", refused: true},
		// THE BUILD'S OWN REFUSAL, before anything is copied: the writer would refuse
		// the copy too, once it was on the tmpfs.
		"too large": {fs: "tmpfs", file: true, large: true, clause: "which is not a regular file of a token's size", refused: true},
		"no token":  {fs: "tmpfs", clause: "ask GitHub's API anonymously"},
	} {
		run, fakes, given := t.TempDir(), t.TempDir(), t.TempDir()
		writeExecutable(t, filepath.Join(fakes, "stat"), "#!/bin/sh\n[ \"$BILLET_TEST_FS\" != fail ] || exit 1\necho \"$BILLET_TEST_FS\"\n")
		tokenFile := ""
		if tc.file {
			tokenFile = filepath.Join(given, "token")
			body := aToken + "\n"
			if tc.large {
				body = strings.Repeat("a", 5000)
			}
			if !tc.unreadable {
				if err := os.WriteFile(tokenFile, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		script := "set -euo pipefail\nSCRIPT_DIR=" + scriptsDir + "\nGITHUB_CREDENTIALS=''\nGITHUB_CREDENTIALS_RUN=" + run + "\n" +
			"GITHUB_API_TOKEN_FILE=$BILLET_TEST_TOKEN_FILE\n" +
			guestImageFunction(t, "prepare_github_credentials") + "\n" + guestImageFunction(t, "forget_github_credentials") + "\n" +
			"status=0\nprepare_github_credentials || status=$?\necho \"status=$status\"\n" +
			"for f in \"" + run + "\"/*/* \"" + run + "\"/*/.curlrc; do [ ! -e \"$f\" ] || cp -p \"$f\" " + fakes + "/; done\n" +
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
		if !strings.Contains(output, wantStatus) || !strings.Contains(output, tc.clause) {
			t.Errorf("%s: answered %q, want %s saying %q", name, output, wantStatus, tc.clause)
		}
		if strings.Contains(output, aToken[:20]) {
			t.Errorf("%s: the output quotes the token", name)
		}
		_, statErr := os.Stat(filepath.Join(fakes, "netrc"))
		if written := statErr == nil; written != tc.written {
			t.Errorf("%s: the credential was written: %v, want %v", name, written, tc.written)
		}
		if tc.written {
			for file, want := range map[string]string{"token": aToken + "\n", "netrc": "machine api.github.com login x-access-token password " + aToken + "\n"} {
				got, err := os.ReadFile(filepath.Join(fakes, file))
				if err != nil || string(got) != want {
					t.Errorf("%s: %s holds %d bytes (%v), not what was given", name, file, len(got), err)
				}
				if info, err := os.Stat(filepath.Join(fakes, file)); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s: %s is not its owner's alone (%v)", name, file, err)
				}
			}
		}
		if left, err := os.ReadDir(run); err != nil || len(left) != 0 {
			t.Errorf("%s: forgetting left %d entries on the tmpfs (%v)", name, len(left), err)
		}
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
	trial, forget := at("trial_completion \"$img\""), at("\tforget_github_credentials\n")
	if prepare >= template || template >= trial || trial >= forget {
		t.Errorf("main prepares at %d, runs the template at %d, the trial at %d and forgets at %d; want them in that order",
			prepare, template, trial, forget)
	}
}

// THE WORKFLOW ON MAIN GIVES THE BUILD ITS TOKEN AS A FILE, AND THE SOURCE FETCH A
// DEADLINE (#993): a step of its own writes the job's token to a file on the
// builder's /run through stdin, the root filesystem's step hands the build that
// file's path across sudo by name and holds no token itself, a step that always
// runs removes it, and the fetch step is bounded past the fetcher's own deadline,
// so the fetcher names what it was still fetching before the runner cuts it off.
func TestTheGuestBuildIsGivenItsTokenAndTheFetchADeadline(t *testing.T) {
	t.Parallel()

	type step struct {
		Name    string            `yaml:"name"`
		If      string            `yaml:"if"`
		Run     string            `yaml:"run"`
		Env     map[string]string `yaml:"env"`
		Timeout int               `yaml:"timeout-minutes"`
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []step `yaml:"steps"`
		} `yaml:"jobs"`
	}
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "guest-image-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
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

	const tokenFile = "/var/lib/billet-guest-api-token/token"
	steps, order := map[string]step{}, map[string]int{}
	for i, s := range workflow.Jobs["build"].Steps {
		steps[s.Name] = s
		order[s.Name] = i + 1
	}
	// IN THIS ORDER, the token's write the step before the build that reads it.
	if h, b, r := order["Hand the build GitHub's API token"], order["Build the root filesystem"],
		order["Remove the GitHub API token"]; h == 0 || b != h+1 || r <= b {
		t.Errorf("the token is handed at step %d, the build is step %d and the removal step %d", h, b, r)
	}
	hand, build, remove, fetch := steps["Hand the build GitHub's API token"], steps["Build the root filesystem"],
		steps["Remove the GitHub API token"], steps["Fetch the corresponding source"]

	mount := strings.Index(hand.Run, "mount -t tmpfs")
	proof := strings.Index(hand.Run, "stat -f -c %T /var/lib/billet-guest-api-token")
	write := strings.Index(hand.Run, "cat >"+tokenFile)
	if hand.Env["API_TOKEN"] != "${{ github.token }}" || strings.Contains(hand.Run, "${{") ||
		mount < 0 || proof < mount || write < proof {
		t.Errorf("the token is not written to %s through stdin from the job's own, on a tmpfs mounted and proved first:\n%+v",
			tokenFile, hand)
	}
	if build.Env["BILLET_GITHUB_API_TOKEN_FILE"] != tokenFile {
		t.Errorf("the build is handed %q as its token file, want %s", build.Env["BILLET_GITHUB_API_TOKEN_FILE"], tokenFile)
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
	if remove.If != "always()" || !strings.Contains(remove.Run, "umount /var/lib/billet-guest-api-token") ||
		!strings.Contains(remove.Run, "rm -rf /var/lib/billet-guest-api-token /run/billet-guest-github.*") {
		t.Errorf("nothing always removes the token, the build's own copy included: %+v", remove)
	}
	if fetch.Timeout*60 <= deadline {
		t.Errorf("the fetch step is cut off at %d minutes, at or before the fetcher's own deadline of %d seconds",
			fetch.Timeout, deadline)
	}
}
