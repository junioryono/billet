//go:build linux

package agentguest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// persistFixture is a home and an account's own home in a temporary directory, the home
// taken for a mount, its links made as this test's own account. The seams it steers are
// the package's, so a test that uses it is never parallel.
type persistFixture struct {
	home, own string
}

func newPersistFixture(t *testing.T) persistFixture {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("links are made as the workspace's account, never root; run this as an account of its own")
	}

	mounted, euid := persistHomeMounted, persistEUID
	t.Cleanup(func() { persistHomeMounted, persistEUID = mounted, euid })

	persistHomeMounted = func(int, string) error { return nil }
	persistEUID = os.Geteuid

	dir := t.TempDir()
	f := persistFixture{home: filepath.Join(dir, "home"), own: filepath.Join(dir, "runner")}

	for _, d := range []string{f.home, f.own} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	return f
}

// reasons is each outcome as "entry=reason".
func reasons(out []PersistOutcome) string {
	parts := make([]string, 0, len(out))
	for _, o := range out {
		parts = append(parts, o.Entry+"="+o.Reason)
	}

	return strings.Join(parts, " ")
}

// EACH ENTRY IS A DIRECTORY OF ITS OWN IN THE HOME, 0700, AND ~/<entry> A LINK TO IT, made
// again as it was: a second start finds the link and keeps it, and what a tool writes through
// it is in the home.
func TestEachPersistedDirectoryIsLinkedIntoTheHome(t *testing.T) {
	f := newPersistFixture(t)

	entries := []string{".aws/sso", ".config/gcloud", ".netrc.d"}

	for range 2 {
		out, err := PersistHome(f.home, f.own, entries, nil)
		if err != nil {
			t.Fatalf("PersistHome: %v", err)
		}

		if got := reasons(out); got != ".aws/sso=linked .config/gcloud=linked .netrc.d=linked" {
			t.Fatalf("PersistHome answered %s", got)
		}
	}

	for _, e := range entries {
		target := filepath.Join(f.home, "persist", e)

		st, err := os.Lstat(target)
		if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
			t.Errorf("the home's %s is %v (%v), want a directory, 0700", e, st, err)
		}

		if got, err := os.Readlink(filepath.Join(f.own, e)); err != nil || got != target {
			t.Errorf("~/%s links to %q (%v), want %s", e, got, err, target)
		}
	}

	// THROUGH THE LINK, INTO THE HOME.
	if err := os.MkdirAll(filepath.Join(f.own, ".aws", "sso", "cache"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(f.own, ".aws", "sso", "cache", "token.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(f.home, "persist", ".aws", "sso", "cache", "token.json")); err != nil {
		t.Errorf("a file written through ~/.aws/sso is not in the home: %v", err)
	}
}

// SOMETHING OF THE ACCOUNT'S AT ~/<entry> IS KEPT, NEVER REPLACED: a sign-in made in this
// workspace before the start stays its own, and the rest of the list goes on.
func TestWhatTheAccountMadeAtAnEntryIsKept(t *testing.T) {
	f := newPersistFixture(t)

	mine := filepath.Join(f.own, ".aws", "sso", "cache", "mine.json")
	if err := os.MkdirAll(filepath.Dir(mine), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(mine, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(f.own, ".kube"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := PersistHome(f.home, f.own, []string{".aws/sso", ".kube", ".docker"}, nil)
	if err != nil {
		t.Fatalf("PersistHome: %v", err)
	}

	if got := reasons(out); got != ".aws/sso=exists .kube=exists .docker=linked" {
		t.Fatalf("PersistHome answered %s", got)
	}

	if got, err := os.ReadFile(mine); err != nil || string(got) != "mine" {
		t.Errorf("the account's own sign-in reads %q (%v), want it kept", got, err)
	}

	if got, err := os.ReadFile(filepath.Join(f.own, ".kube")); err != nil || string(got) != "a file" {
		t.Errorf("the account's own file reads %q (%v), want it kept", got, err)
	}
}

// A LINK AT ~/<entry> NAMING ANYTHING ELSE IS KEPT, NEVER REPLACED: a golden's own link, or a
// secret's the start placed, stays as it is, and nothing is left beside it.
func TestALinkElsewhereIsKept(t *testing.T) {
	f := newPersistFixture(t)

	for name, to := range map[string]string{".docker": "/data/docker", ".kube": "/run/billet/secrets/kube"} {
		if err := os.Symlink(to, filepath.Join(f.own, name)); err != nil {
			t.Fatal(err)
		}
	}

	out, err := PersistHome(f.home, f.own, []string{".docker", ".kube"}, nil)
	if err != nil || reasons(out) != ".docker=exists .kube=exists" {
		t.Fatalf("PersistHome = %s, %v", reasons(out), err)
	}

	for name, want := range map[string]string{".docker": "/data/docker", ".kube": "/run/billet/secrets/kube"} {
		if got, err := os.Readlink(filepath.Join(f.own, name)); err != nil || got != want {
			t.Errorf("~/%s links to %q (%v), want it kept at %s", name, got, err, want)
		}
	}

	left, err := os.ReadDir(f.own)
	if err != nil || len(left) != 2 {
		t.Errorf("~ holds %v (%v), want the two links and nothing beside them", left, err)
	}
}

// THE HOME'S DIRECTORY FOR AN ENTRY IS 0700 WHEREVER IT CAME FROM: one an earlier hand made
// open to others, or closed to the account, is put back before anything is linked to it.
func TestTheHomesDirectoryIsHeldPrivate(t *testing.T) {
	f := newPersistFixture(t)

	modes := map[string]os.FileMode{".aws/sso": 0o755, ".kube": 0o500, ".docker": 0o300, ".npm": 0o000,
		".m2": 0o700 | os.ModeSticky}

	for dir, mode := range modes {
		path := filepath.Join(f.home, "persist", dir)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	// A COMPONENT THE ACCOUNT MAY SEARCH AND NOT READ (0300) OR NEITHER (0000) IS ITS OWN,
	// passed by a handle that reads nothing and put back to 0700.
	out, err := PersistHome(f.home, f.own, []string{".aws/sso", ".kube", ".docker", ".npm", ".m2"}, nil)
	if err != nil || reasons(out) != ".aws/sso=linked .kube=linked .docker=linked .npm=linked .m2=linked" {
		t.Fatalf("PersistHome = %s, %v", reasons(out), err)
	}

	for dir := range modes {
		// EVERY MODE BIT, sticky, setuid and setgid among them.
		if st, err := os.Stat(filepath.Join(f.home, "persist", dir)); err != nil ||
			st.Mode()&(os.ModePerm|os.ModeSticky|os.ModeSetuid|os.ModeSetgid) != 0o700 {
			t.Errorf("the home's %s is %v (%v), want it held to 0700", dir, st, err)
		}
	}
}

// NOTHING IS FOLLOWED OR MADE THROUGH A LINK: a component of the path in ~ or in the home that
// is a link, or is not a directory, refuses that entry, and nothing is made where it leads.
func TestALinkInThePathIsNeverFollowed(t *testing.T) {
	f := newPersistFixture(t)

	elsewhere := t.TempDir()

	if err := os.Symlink(elsewhere, filepath.Join(f.own, ".aws")); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(f.home, "persist"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, filepath.Join(f.home, "persist", ".config")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(f.own, ".local"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := PersistHome(f.home, f.own, []string{".aws/sso", ".config/gcloud", ".local/share/x"}, nil)
	if err != nil {
		t.Fatalf("PersistHome: %v", err)
	}

	if got := reasons(out); got != ".aws/sso=link_in_path .config/gcloud=link_in_path .local/share/x=link_in_path" {
		t.Fatalf("PersistHome answered %s", got)
	}

	if left, err := os.ReadDir(elsewhere); err != nil || len(left) != 0 {
		t.Errorf("what a link leads to holds %v (%v), want nothing made there", left, err)
	}
}

// EACH OUTCOME IS REPORTED AS IT IS HAD, before the next entry is begun, in the list's order,
// and the same as the answer: a caller ended part way has said every link it made.
func TestEachOutcomeIsReportedAsItIsHad(t *testing.T) {
	f := newPersistFixture(t)

	if err := os.WriteFile(filepath.Join(f.own, ".kube"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var reported []PersistOutcome

	out, err := PersistHome(f.home, f.own, []string{".aws/sso", ".docker", ".kube"}, func(o PersistOutcome) {
		if _, err := os.Lstat(filepath.Join(f.own, o.Entry)); err != nil {
			t.Errorf("%s is reported before anything is at it: %v", o.Entry, err)
		}

		// BEFORE THE NEXT ENTRY IS BEGUN: when .aws/sso is reported, nothing of .docker's, the
		// very next, is made, in ~ or in the home.
		if o.Entry == ".aws/sso" {
			for _, p := range []string{filepath.Join(f.own, ".docker"), filepath.Join(f.home, "persist", ".docker")} {
				if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s is there when .aws/sso is reported: %v", p, err)
				}
			}
		}

		reported = append(reported, o)
	})
	if err != nil {
		t.Fatalf("PersistHome: %v", err)
	}

	if got := reasons(reported); got != ".aws/sso=linked .docker=linked .kube=exists" || got != reasons(out) {
		t.Errorf("reported %s, answered %s", got, reasons(out))
	}
}

// A DIRECTORY THE ACCOUNT CANNOT USE IS FAILED, WHATEVER ITS MODE, AND NOTHING IS LINKED TO
// IT: a 0700 leaf another uid made on a CephFS home passes every other check, so it is the
// filesystem's own answer that refuses it.
func TestADirectoryTheAccountCannotUseIsFailed(t *testing.T) {
	f := newPersistFixture(t)

	access := persistAccess
	t.Cleanup(func() { persistAccess = access })

	persistAccess = func(int) error { return errors.New("EACCES") }

	out, err := PersistHome(f.home, f.own, []string{".aws/sso"}, nil)
	if err != nil || reasons(out) != ".aws/sso=failed" {
		t.Fatalf("PersistHome = %s, %v; want the entry failed", reasons(out), err)
	}

	if _, err := os.Lstat(filepath.Join(f.own, ".aws", "sso")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a link was made to a directory the account cannot use: %v", err)
	}
}

// ROOT IS REFUSED BEFORE ANYTHING IS OPENED, whoever runs the test.
func TestPersistRefusesRoot(t *testing.T) {
	euid := persistEUID
	t.Cleanup(func() { persistEUID = euid })

	persistEUID = func() int { return 0 }

	if _, err := PersistHome("/nonexistent/home", "/nonexistent/runner", []string{".aws/sso"}, nil); err == nil ||
		!strings.Contains(err.Error(), "never root") {
		t.Errorf("as root: %v, want refused before anything is opened", err)
	}
}

// IT RUNS AS THE ACCOUNT, ON ITS OWN ~, OVER A HOME, AND ONLY FOR A LIST THE RULE TAKES: root,
// another account's directory, a directory that is no home and a refused list each link
// nothing.
func TestPersistRefusesWhatItIsNotFor(t *testing.T) {
	f := newPersistFixture(t)

	persistEUID = func() int { return 0 }

	if _, err := PersistHome(f.home, f.own, []string{".aws/sso"}, nil); err == nil || !strings.Contains(err.Error(), "never root") {
		t.Errorf("as root: %v, want refused", err)
	}

	persistEUID = func() int { return os.Geteuid() + 1 }

	if _, err := PersistHome(f.home, f.own, []string{".aws/sso"}, nil); err == nil ||
		!strings.Contains(err.Error(), "not this account's own directory") {
		t.Errorf("on another account's directory: %v, want refused", err)
	}

	persistEUID = os.Geteuid

	if _, err := PersistHome(f.home, f.own, []string{".ssh"}, nil); err == nil || !strings.Contains(err.Error(), "billet sets itself") {
		t.Errorf("a refused list: %v, want refused", err)
	}

	persistHomeMounted = func(int, string) error { return errors.New("agentguest: no home") }

	if _, err := PersistHome(f.home, f.own, []string{".aws/sso"}, nil); err == nil || !strings.Contains(err.Error(), "no home") {
		t.Errorf("over no home: %v, want refused", err)
	}

	if _, err := os.Lstat(filepath.Join(f.own, ".aws")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused run made ~/.aws: %v", err)
	}
}

// THE REAL MOUNT CHECK REFUSES A DIRECTORY THAT IS NO HOME'S MOUNT, as a temporary directory
// is.
func TestADirectoryThatIsNoHomeIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("links are made as the workspace's account, never root")
	}

	dir := t.TempDir()
	home, own := filepath.Join(dir, "home"), filepath.Join(dir, "runner")

	for _, d := range []string{home, own} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := PersistHome(home, own, []string{".aws/sso"}, nil); err == nil || !strings.Contains(err.Error(), "holds no home") {
		t.Errorf("a temporary directory taken for a home: %v, want refused", err)
	}
}
