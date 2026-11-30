package scripts_test

import (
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
	"testing"

	"gopkg.in/yaml.v3"
)

// githubAPI stands in for api.github.com and for one other host at once: it records
// every request's host, path and Authorization header, answers /rate_limit as its
// test says, redirects /redirect to the other host, and answers anything else 200.
type githubAPI struct {
	*httptest.Server

	mu        sync.Mutex
	requests  []apiRequest
	rateLimit func(w http.ResponseWriter)
}

type apiRequest struct{ host, path, auth string }

func newGitHubAPI(t *testing.T) *githubAPI {
	t.Helper()

	api := &githubAPI{rateLimit: func(w http.ResponseWriter) {
		fmt.Fprint(w, `{"resources":{"core":{"limit":1000,"remaining":997,"reset":1764500000}}}`)
	}}
	api.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.requests = append(api.requests, apiRequest{r.Host, r.URL.Path, r.Header.Get("Authorization")})
		answer := api.rateLimit
		api.mu.Unlock()
		switch r.URL.Path {
		case "/rate_limit":
			answer(w)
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

// githubFixture is a runner fixture whose first root step asks the stand-in API
// for releases, asks another host, and follows a redirect from the API to it, as
// the template's helpers and scripts do with curl; with the credential prepared
// on the step before it and the token in a file.
func githubFixture(t *testing.T, api *githubAPI, token string) runnerFixture {
	t.Helper()

	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	fx := newRunnerFixture(t)
	build := filepath.Join(fx.dir, "upstream", "images", "ubuntu", "scripts", "build")
	writeExecutable(t, filepath.Join(build, "lookup.sh"), "#!/bin/sh\nset -e\n"+
		"echo \"CURL_HOME=${CURL_HOME-unset}\" >>\"$BILLET_TEST_LOG\"\n"+
		"curl -fsS \"$BILLET_GITHUB_API/repos/SeleniumHQ/selenium/releases?per_page=100\" >/dev/null\n"+
		"curl -fsS \"$BILLET_TEST_OTHER/other\" >/dev/null\n"+
		"curl -fsSL \"$BILLET_GITHUB_API/redirect\" >/dev/null\n")
	fx.plan = append(fx.plan[:1:1], append([]planStep{
		{ID: "lookup.sh", Kind: "shell", Execute: "root", Script: "images/ubuntu/scripts/build/lookup.sh"},
	}, fx.plan[1:]...)...)
	fx.differences = "prepare:github-api-credentials\tlookup.sh\tguest-x64\tthe template asks GitHub's API\n"

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := api.URL[strings.LastIndex(api.URL, ":")+1:]
	fx.env = append(fx.env, "BILLET_RI_GITHUB_TOKEN_FILE="+tokenFile,
		"BILLET_RI_GITHUB_DIR="+filepath.Join(fx.root, "run", "billet-ri", "github"),
		"BILLET_GITHUB_API=http://127.0.0.1:"+port, "BILLET_TEST_OTHER=http://localhost:"+port)

	return fx
}

// THE TEMPLATE'S GITHUB LOOKUPS CARRY THE TOKEN, AND ONLY TO THE API (#993): with
// a token given, the prepare stages the credential in the target and asks the API
// whether it is accepted; every root step's curl then sends it to the API's host,
// through the environment wrapper's CURL_HOME and nothing the step names, and to
// no other host, a redirect from the API included; the token is in no argv the
// target was handed and nowhere in the build's output; and the credential is gone
// from the target when the template is done.
func TestTheTemplatesGitHubLookupsCarryTheTokenToTheAPIAlone(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t)
	fx := githubFixture(t, api, aToken)
	output, calls, err := runRunner(t, fx)
	if err != nil {
		t.Fatalf("run-runner-images.sh: %v\n%s", err, output)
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
	for _, r := range api.seen() {
		got[r.path] = r.auth
	}
	for path, auth := range want {
		seen, asked := got[path]
		if !asked {
			t.Errorf("nothing asked for %s; asked: %+v", path, api.seen())

			continue
		}
		if seen != auth {
			t.Errorf("%s carried Authorization %q, want %q", path, seen, auth)
		}
	}

	if !strings.Contains(output, "1000 an hour, 997 left") {
		t.Errorf("the preflight did not say what GitHub answered:\n%s", output)
	}
	if steps := readSteps(t, fx); !strings.Contains(steps, "CURL_HOME="+filepath.Join(fx.root, "run", "billet-ri", "github")) {
		t.Errorf("the step was not handed the credential's CURL_HOME:\n%s", steps)
	}
	for _, place := range []struct{ name, text string }{
		{"the target's argv", strings.Join(calls, "\n")}, {"the build's output", output},
	} {
		if strings.Contains(place.text, aToken) || strings.Contains(place.text, aToken[:40]) {
			t.Errorf("the token is in %s", place.name)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.root, "run", "billet-ri", "github")); !os.IsNotExist(err) {
		t.Errorf("the credential is still in the target after the template (%v)", err)
	}
}

// A BUILD GIVEN NO TOKEN ASKS ANONYMOUSLY, AND SAYS SO: no credential is staged
// and no step is handed a CURL_HOME.
func TestAMissingTokenLeavesTheBuildAnonymous(t *testing.T) {
	t.Parallel()

	api := newGitHubAPI(t)
	fx := githubFixture(t, api, aToken)
	kept := fx.env[:0]
	for _, kv := range fx.env {
		if !strings.HasPrefix(kv, "BILLET_RI_GITHUB_TOKEN_FILE=") {
			kept = append(kept, kv)
		}
	}
	fx.env = kept
	output, _, err := runRunner(t, fx)
	if err != nil {
		t.Fatalf("run-runner-images.sh: %v\n%s", err, output)
	}
	if !strings.Contains(output, "asks GitHub's API anonymously") {
		t.Errorf("an anonymous build did not say so:\n%s", output)
	}
	if steps := readSteps(t, fx); !strings.Contains(steps, "CURL_HOME=unset") {
		t.Errorf("a step was handed a CURL_HOME with no token given:\n%s", steps)
	}
	for _, r := range api.seen() {
		if r.auth != "" || r.path == "/rate_limit" {
			t.Errorf("an anonymous build sent %+v", r)
		}
	}
}

// THE CREDENTIAL IS WRITTEN ONLY WHERE IT IS PROVED TO LEAVE NO TRACE, AND ONLY IF
// GITHUB SAYS IT WAS SENT AND ACCEPTED: a target directory not shown to be a
// tmpfs, or one whose filesystem cannot be read, is refused before anything is
// copied in; an answer of 401, an anonymous caller's limit, or anything but 200 is
// refused by the first step; and a token that is not a token's characters is
// refused without being quoted.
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
		"an unreadable answer": {fs: "fail", clause: "could not tell what filesystem"},
		"refused":              {rateLimit: answer(401, `{"message":"Bad credentials"}`), clause: "refused the token given (HTTP 401)", copied: true},
		"not sent":             {rateLimit: answer(200, `{"resources":{"core":{"limit":60,"remaining":59}}}`), clause: "the token was not sent", copied: true},
		"an error":             {rateLimit: answer(503, `{}`), clause: "answered HTTP 503", copied: true},
		"no limit":             {rateLimit: answer(200, `{}`), clause: "answered without a limit", copied: true},
		"not a token":          {token: "ghs_has a space!", clause: "holds a character a GitHub token does not"},
	} {
		api := newGitHubAPI(t)
		if tc.rateLimit != nil {
			api.rateLimit = tc.rateLimit
		}
		token := aToken
		if tc.token != "" {
			token = tc.token
		}
		fx := githubFixture(t, api, token)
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
		copied := strings.Contains(strings.Join(calls, "\n"), "/github/netrc")
		if copied != tc.copied {
			t.Errorf("%s: the credential was copied in: %v, want %v:\n%s", name, copied, tc.copied, strings.Join(calls, "\n"))
		}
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
// again, because its second attempt would append what its first already did; and
// one that never passes stops after its three attempts, by name.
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

// runCredentials runs github-api-credentials.sh with TOKEN in a file, into a new
// directory, and returns the directory, the output, and the exit error.
func runCredentials(t *testing.T, token string, env ...string) (string, string, error) {
	t.Helper()

	dir := t.TempDir()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "./github-api-credentials.sh", tokenFile, dir, "/run/billet-ri/github")
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()

	return dir, string(output), err
}

// THE CREDENTIAL IS TWO FILES, EACH ITS OWNER'S ALONE: a netrc naming the API's
// host and nothing else, and a .curlrc naming that netrc where its reader sees it.
// A token that is not a token's characters, an empty one, and an API with no host
// are refused, and the token is never quoted.
func TestTheGitHubCredentialIsANetrcForTheAPIAlone(t *testing.T) {
	t.Parallel()

	dir, output, err := runCredentials(t, aToken+"\n")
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
			t.Errorf("%s is %v (%v), want 0600", name, info.Mode().Perm(), err)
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
		"a space":      {"ghs_abc def", nil, "holds a character a GitHub token does not (11 characters read)"},
		"a newline":    {"ghs_abc\nmachine evil.test", nil, "holds a character a GitHub token does not"},
		"empty":        {"\n", nil, "the token file is empty"},
		"no host":      {aToken, []string{"BILLET_GITHUB_API=https:///path"}, "names no host"},
		"a host quote": {aToken, []string{"BILLET_GITHUB_API=https://api\".test"}, "names no host"},
	} {
		dir, output, err := runCredentials(t, tc.token, tc.env...)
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

// THE BUILD HOLDS THE TOKEN ON A tmpfs, AND NOT IN ITS OWN VARIABLE ONCE WRITTEN
// (#993): given a token and a tmpfs, the credential directory holds the token and
// the curl configuration, each its owner's alone, and the shell variable is
// cleared; a /run not shown to be a tmpfs, or one whose filesystem cannot be read,
// is refused with nothing written; no token is an anonymous build, said so; and
// forgetting removes the directory.
func TestTheGuestBuildKeepsItsTokenOnATmpfs(t *testing.T) {
	t.Parallel()

	scriptsDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		fs, token, clause string
		refused, written  bool
	}{
		"a tmpfs":   {"tmpfs", aToken, "", false, true},
		"a disk":    {"ext2/ext3", aToken, "not a tmpfs; refusing to write the GitHub API token", true, false},
		"no answer": {"fail", aToken, "could not tell what filesystem", true, false},
		"no token":  {"tmpfs", "", "ask GitHub's API anonymously", false, false},
	} {
		run, fakes := t.TempDir(), t.TempDir()
		writeExecutable(t, filepath.Join(fakes, "stat"), "#!/bin/sh\n[ \"$BILLET_TEST_FS\" != fail ] || exit 1\necho \"$BILLET_TEST_FS\"\n")
		script := "set -euo pipefail\nSCRIPT_DIR=" + scriptsDir + "\nGITHUB_CREDENTIALS=''\nGITHUB_CREDENTIALS_RUN=" + run + "\n" +
			"github_api_token=$BILLET_TEST_TOKEN\n" +
			guestImageFunction(t, "prepare_github_credentials") + "\n" + guestImageFunction(t, "forget_github_credentials") + "\n" +
			"status=0\nprepare_github_credentials || status=$?\n" +
			"echo \"status=$status token=${github_api_token:+held}\"\n" +
			"[ \"$status\" -ne 0 ] || [ -z \"$GITHUB_CREDENTIALS\" ] || cp -p \"$GITHUB_CREDENTIALS\"/token \"$GITHUB_CREDENTIALS\"/netrc \"$GITHUB_CREDENTIALS\"/.curlrc " + fakes + "/\n" +
			"forget_github_credentials\n"
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+fakes+":"+os.Getenv("PATH"), "BILLET_TEST_FS="+tc.fs, "BILLET_TEST_TOKEN="+tc.token)
		// THE SCRIPT'S OWN STATUS IS ITS LAST COMMAND'S; THE PREPARE'S IS IN ITS OUTPUT.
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
		if tc.token != "" && strings.Contains(output, tc.token) {
			t.Errorf("%s: the output quotes the token", name)
		}
		_, statErr := os.Stat(filepath.Join(fakes, "netrc"))
		if written := statErr == nil; written != tc.written {
			t.Errorf("%s: the credential was written: %v, want %v", name, written, tc.written)
		}
		if tc.written {
			if !strings.Contains(output, "token=\n") {
				t.Errorf("%s: the token is still in the build's variable: %q", name, output)
			}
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

// THE WORKFLOW ON MAIN GIVES THE BUILD ITS TOKEN AND THE SOURCE FETCH A DEADLINE
// (#993): the root filesystem's step hands the job's own token across sudo by name,
// and the fetch step is bounded, past the fetcher's own deadline, so the fetcher
// names what it was still fetching before the runner cuts it off.
func TestTheGuestBuildIsGivenItsTokenAndTheFetchADeadline(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name    string            `yaml:"name"`
				Run     string            `yaml:"run"`
				Env     map[string]string `yaml:"env"`
				Timeout int               `yaml:"timeout-minutes"`
			} `yaml:"steps"`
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

	var built, fetched bool
	for _, step := range workflow.Jobs["build"].Steps {
		switch step.Name {
		case "Build the root filesystem":
			built = true
			if step.Env["BILLET_GITHUB_API_TOKEN"] != "${{ github.token }}" {
				t.Errorf("the build is handed %q as its token, want the job's own", step.Env["BILLET_GITHUB_API_TOKEN"])
			}
			preserved := regexp.MustCompile(`sudo --preserve-env=([A-Z_,]+) `).FindStringSubmatch(step.Run)
			if len(preserved) < 2 || !slices.Contains(strings.Split(preserved[1], ","), "BILLET_GITHUB_API_TOKEN") {
				t.Errorf("sudo does not keep BILLET_GITHUB_API_TOKEN for the build: %q", step.Run)
			}
		case "Fetch the corresponding source":
			fetched = true
			if step.Timeout*60 <= deadline {
				t.Errorf("the fetch step is cut off at %d minutes, at or before the fetcher's own deadline of %d seconds",
					step.Timeout, deadline)
			}
		}
	}
	if !built || !fetched {
		t.Fatalf("the build job has no step building the root filesystem (%v) or fetching the sources (%v)", built, fetched)
	}
}
