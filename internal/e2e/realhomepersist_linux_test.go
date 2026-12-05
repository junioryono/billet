//go:build linux

package e2e

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
)

// THE REAL TESTS' PERSISTED DIRECTORY (#1339): AWS CLI v2's SSO cache, whose path no setting
// moves, the issue's first case.
const persistedEntry = ".aws/sso"

// awsSSOHosts are what `aws sso login` reaches before it would wait for a person: the IAM
// Identity Center OIDC service of the throwaway session's region, whose RegisterClient answers
// anyone and creates nothing in any account.
var awsSSOHosts = []string{"oidc.us-east-1.amazonaws.com"}

// awsSSOSession is a throwaway sso-session, written to the guest's local ~/.aws/config (never
// persisted): its start URL is no portal of anyone's, so no person ever signs in to it, and the
// CLI's client registration, which it caches before it asks for a device's authorization, is
// what reaches the home.
const awsSSOSession = `[sso-session billet-probe]
sso_start_url = https://d-0000000000.awsapps.com/start
sso_region = us-east-1
sso_registration_scopes = sso:account:access
`

// cacheNameRe is a file name the CLI's cache may hold that is safe to type into another
// guest's shell: anything else it wrote is refused before it is named there.
var cacheNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// persistedSignIn is what a workspace signed in through its home: the test's marker, and each file
// the AWS CLI cached there by its digest.
type persistedSignIn struct {
	marker string
	cached map[string]string
}

// cacheListing is the names in sh's ~/.aws/sso/cache, each held to cacheNameRe.
func cacheListing(t *testing.T, name string, sh *homeShell) []string {
	t.Helper()

	out, status := sh.run(t, "ls -1A ~/"+persistedEntry+"/cache")
	if status != "0" {
		t.Fatalf("%s cannot list ~/%s/cache (%s): %s", name, persistedEntry, status, out)
	}

	names := strings.Fields(out)
	for _, n := range names {
		if !cacheNameRe.MatchString(n) {
			t.Fatalf("%s's ~/%s/cache holds a name this test will not type: %q", name, persistedEntry, n)
		}
	}

	return names
}

// digest is the sha256 of path in sh, read as the runner.
func digest(t *testing.T, name string, sh *homeShell, path string) string {
	t.Helper()

	out, status := sh.run(t, "sha256sum < "+path+" | cut -d' ' -f1")
	if status != "0" || len(out) != 64 {
		t.Fatalf("%s cannot read %s (%s): %s", name, path, status, out)
	}

	return out
}

// signInThroughTheHome checks sh's ~/.aws/sso is the runner's link into its home's persist/
// directory, 0700, and writes a sign-in through it: a file of the test's, named marker, and the
// AWS CLI's own client registration, written by `aws sso login` before it asks for a device's
// authorization: each file new to the cache, by its digest.
func signInThroughTheHome(t *testing.T, name string, sh *homeShell, marker string) persistedSignIn {
	t.Helper()

	want := agentauth.HomeMount + "/persist/" + persistedEntry

	if out, status := sh.run(t, "readlink ~/"+persistedEntry); status != "0" || out != want {
		t.Fatalf("%s's ~/%s links to %q (%s), want %s: the start did not link its home's persisted directory",
			name, persistedEntry, out, status, want)
	}

	if out, status := sh.run(t, "stat -c '%F %a' "+want); status != "0" || out != "directory 700" {
		t.Errorf("%s's home keeps %s as %q (%s), want a directory, 0700", name, persistedEntry, out, status)
	}

	if _, status := sh.run(t, "mkdir -p ~/"+persistedEntry+"/cache && echo "+marker+" > ~/"+persistedEntry+
		"/cache/"+marker+".json"); status != "0" {
		t.Fatalf("the runner in %s cannot write through ~/%s (%s)", name, persistedEntry, status)
	}

	in := persistedSignIn{marker: marker, cached: map[string]string{}}

	// THE ISSUE'S FIRST CASE IS THE CLI'S OWN CACHE, which an image without it cannot prove.
	version, status := sh.run(t, "command -v aws && aws --version")
	if status != "0" {
		t.Fatalf("%s's guest carries no AWS CLI (%s), so the CLI's own sign-in cannot be proved through the home",
			name, version)
	}

	t.Logf("%s's guest carries %s", name, version)

	before := cacheListing(t, name, sh)

	// THE CLI'S OWN WRITE: its client's registration, which it caches before it asks for a
	// device's authorization, whatever the portal answers after. THE DEVICE-CODE GRANT, since
	// the default one caches nothing for a start URL that is no one's (measured, AWS CLI 2.43.3
	// on the Mac and 2.43.1 in the guest, 2026-12-05: without --use-device-code RegisterClient
	// answered InvalidRequestException and nothing was cached; with it one file was, and
	// StartDeviceAuthorization was then refused). Its status is no verdict; what it cached is.
	if _, status := sh.run(t, "mkdir -p ~/.aws && printf '"+awsSSOSession+"' > ~/.aws/config"); status != "0" {
		t.Fatalf("%s's ~/.aws/config could not be written (%s)", name, status)
	}

	said, _ := sh.run(t, "timeout 60 aws sso login --no-browser --use-device-code --sso-session billet-probe "+
		"</dev/null 2>&1 | tail -c 2000; sync")

	for _, f := range cacheListing(t, name, sh) {
		if !slices.Contains(before, f) {
			in.cached[f] = digest(t, name, sh, "~/"+persistedEntry+"/cache/"+f)
		}
	}

	if len(in.cached) == 0 {
		t.Fatalf("the AWS CLI in %s cached nothing new in ~/%s/cache; it said: %s", name, persistedEntry, said)
	}

	t.Logf("MEASURED: the AWS CLI in %s cached %d file(s) through ~/%s, into its owner's home; it said: %s", name,
		len(in.cached), persistedEntry, said)

	for f := range in.cached {
		mode, _ := sh.run(t, "stat -c '%a' ~/"+persistedEntry+"/cache/"+f)
		t.Logf("MEASURED: %s's cached %s is mode %s", name, f, mode)
	}

	return in
}

// seesTheSignIn checks sh's ~/.aws/sso, linked into its own home, holds what another of its
// owner's workspaces signed in through it: the test's file, and each file the CLI cached there,
// byte for byte.
func seesTheSignIn(t *testing.T, name string, sh *homeShell, in persistedSignIn) {
	t.Helper()

	if out, status := sh.run(t, "readlink ~/"+persistedEntry); status != "0" ||
		out != agentauth.HomeMount+"/persist/"+persistedEntry {
		t.Fatalf("%s's ~/%s links to %q (%s), want its own home's", name, persistedEntry, out, status)
	}

	if out, status := sh.run(t, "cat ~/"+persistedEntry+"/cache/"+in.marker+".json"); status != "0" ||
		out != in.marker {
		t.Errorf("%s reads %q (%s) through ~/%s, want %s, which its owner's other workspace wrote", name, out, status,
			persistedEntry, in.marker)
	}

	for f, want := range in.cached {
		if got := digest(t, name, sh, "~/"+persistedEntry+"/cache/"+f); got != want {
			t.Errorf("%s reads %s as %s, want %s, what the AWS CLI cached in its owner's other workspace", name, f,
				got, want)
		}
	}
}

// seesNoSignIn checks sh, another owner's workspace, holds none of what in's owner signed in
// through their home: its own ~/.aws/sso is linked into its own home, which it writes and reads
// back, and neither the first owner's marker nor any file the CLI cached there is in it, by the
// filesystem's own answer.
func seesNoSignIn(t *testing.T, name string, sh *homeShell, in persistedSignIn) {
	t.Helper()

	if out, status := sh.run(t, "readlink ~/"+persistedEntry); status != "0" ||
		out != agentauth.HomeMount+"/persist/"+persistedEntry {
		t.Fatalf("%s's ~/%s links to %q (%s), want its own home's", name, persistedEntry, out, status)
	}

	// ITS OWN HOME ANSWERS, so an absence below is an absence, not a home it cannot read.
	if out, status := sh.run(t, "mkdir -p ~/"+persistedEntry+"/cache && echo own > ~/"+persistedEntry+
		"/cache/own.json && cat ~/"+persistedEntry+"/cache/own.json"); status != "0" || out != "own" {
		t.Fatalf("%s cannot write and read its own ~/%s (%s): %s", name, persistedEntry, status, out)
	}

	files := []string{in.marker + ".json"}
	for f := range in.cached {
		files = append(files, f)
	}

	for _, f := range files {
		out, status := sh.run(t, "stat ~/"+persistedEntry+"/cache/"+f)
		if status == "0" || !strings.Contains(out, "No such file or directory") {
			t.Errorf("another owner's workspace %s finds the first owner's %s, or cannot tell (%s): %s", name, f,
				status, out)
		}
	}
}
