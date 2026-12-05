//go:build linux

package e2e

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
)

// THE REAL TESTS' PERSISTED DIRECTORY (#1339): AWS CLI v2's SSO cache, whose path no setting
// moves, the issue's first case.
const persistedEntry = ".aws/sso"

// awsSSOHosts are what `aws sso login` reaches before it waits for a person: the IAM Identity
// Center OIDC service of the throwaway session's region, whose RegisterClient answers anyone.
var awsSSOHosts = []string{"oidc.us-east-1.amazonaws.com"}

// awsSSOSession is a throwaway sso-session, written to the guest's local ~/.aws/config (never
// persisted): its start URL is no portal of anyone's, so no person ever signs in to it, and the
// CLI's client registration, which it caches before it waits, is what reaches the home.
const awsSSOSession = `[sso-session billet-probe]
sso_start_url = https://d-0000000000.awsapps.com/start
sso_region = us-east-1
sso_registration_scopes = sso:account:access
`

// signInThroughTheHome checks sh's ~/.aws/sso is the runner's link into its home's persist/
// directory, 0700, and writes a sign-in through it: a file of the test's, named marker, and,
// where the image carries the AWS CLI, the CLI's own client registration, written by `aws
// sso login` before it waits for a person. It answers the cache's file names the CLI wrote,
// none without the CLI.
func signInThroughTheHome(t *testing.T, name string, sh *homeShell, marker string) []string {
	t.Helper()

	want := agentauth.HomeMount + "/persist/" + persistedEntry

	if out, status := sh.run(t, "readlink ~/"+persistedEntry); status != "0" || out != want {
		t.Fatalf("%s's ~/%s links to %q (%s), want %s: the start did not link its home's persisted directory",
			name, persistedEntry, out, status, want)
	}

	if out, status := sh.run(t, "stat -c '%a' "+want); status != "0" || out != "700" {
		t.Errorf("%s's home keeps %s as %q (%s), want a directory, 0700", name, persistedEntry, out, status)
	}

	if _, status := sh.run(t, "mkdir -p ~/"+persistedEntry+"/cache && echo "+marker+" > ~/"+persistedEntry+
		"/cache/"+marker+".json && sync"); status != "0" {
		t.Fatalf("the runner in %s cannot write through ~/%s (%s)", name, persistedEntry, status)
	}

	version, status := sh.run(t, "command -v aws && aws --version")
	if status != "0" {
		t.Logf("%s's guest carries no AWS CLI (%s), so only the test's own file is signed in through the home", name,
			version)

		return nil
	}

	t.Logf("%s's guest carries %s", name, version)

	// THE CLI'S OWN WRITE: what it caches before it prints the device's code, whatever the
	// portal answers after. Bounded, and its output read only when nothing was cached.
	if _, status := sh.run(t, "mkdir -p ~/.aws && printf '"+awsSSOSession+"' > ~/.aws/config && "+
		"timeout 60 aws sso login --no-browser --sso-session billet-probe </dev/null >/tmp/billet-sso.out 2>&1; "+
		"sync"); status != "0" {
		t.Fatalf("the AWS CLI's sign-in in %s could not be run (%s)", name, status)
	}

	// GREP'S STATUS IS NOT THE VERDICT: none listed is grep's 1, and what was listed is.
	out, _ := sh.run(t, "ls ~/"+persistedEntry+"/cache | grep -v '^"+marker+".json$'")

	cached := strings.Fields(out)
	if len(cached) == 0 {
		said, _ := sh.run(t, "tail -c 2000 /tmp/billet-sso.out")
		t.Fatalf("the AWS CLI in %s cached nothing in ~/%s/cache; it said: %s", name, persistedEntry, said)
	}

	t.Logf("MEASURED: the AWS CLI in %s cached %v through ~/%s, into its owner's home", name, cached, persistedEntry)

	return cached
}

// seesTheSignIn checks sh's ~/.aws/sso, linked into its own home, holds what another of its
// owner's workspaces signed in through it: the test's file and each of cached.
func seesTheSignIn(t *testing.T, name string, sh *homeShell, marker string, cached []string) {
	t.Helper()

	if out, status := sh.run(t, "cat ~/"+persistedEntry+"/cache/"+marker+".json"); status != "0" || out != marker {
		t.Errorf("%s reads %q (%s) through ~/%s, want %s, which its owner's other workspace wrote", name, out, status,
			persistedEntry, marker)
	}

	for _, f := range cached {
		if _, status := sh.run(t, "test -s ~/"+persistedEntry+"/cache/"+f); status != "0" {
			t.Errorf("%s does not see %s, which the AWS CLI cached in its owner's other workspace", name, f)
		}
	}
}

// seesNoSignIn checks sh, another owner's workspace, holds none of what marker's owner signed
// in through their home, though its own ~/.aws/sso is linked into its own.
func seesNoSignIn(t *testing.T, name string, sh *homeShell, marker string) {
	t.Helper()

	if out, status := sh.run(t, "readlink ~/"+persistedEntry); status != "0" ||
		out != agentauth.HomeMount+"/persist/"+persistedEntry {
		t.Errorf("%s's ~/%s links to %q (%s), want its own home's", name, persistedEntry, out, status)
	}

	if out, status := sh.run(t, "cat ~/"+persistedEntry+"/cache/"+marker+".json"); status == "0" {
		t.Errorf("another owner's workspace %s reads %q, the first owner's sign-in", name, out)
	}
}
