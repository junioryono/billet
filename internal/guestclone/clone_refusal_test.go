package guestclone

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// entries is what dir holds, by name.
func entries(t *testing.T, dir string) []string {
	t.Helper()

	got, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(got))
	for _, e := range got {
		names = append(names, e.Name())
	}

	return names
}

// A REFUSED CLONE LEAVES THE CHECKOUT AS IT FOUND IT: a whole clone whose commit was then
// not found, and one killed at its bound, leave nothing, so the next VMM clones afresh
// rather than find an earlier clone that never finished.
func TestARefusedCloneLeavesTheCheckoutAsItFoundIt(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: strings.Repeat("0", 40)}, dir,
		s.options(t, tokenHelper)); got != (Outcome{State: Refused, Reason: RefNotFound}) {
		t.Fatalf("a commit the repository has not = %+v", got)
	}

	if names := entries(t, dir); len(names) != 0 {
		t.Fatalf("a refused clone left %v in the checkout", names)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got.State != Cloned {
		t.Errorf("the checkout a refused clone left could not be cloned into: %+v", got)
	}
}

// A REPOSITORY TRACKING THE STAGING DIRECTORY'S OWN NAME IS REFUSED WHOLE: nothing of it is
// moved into the checkout, and nothing is left there.
func TestARepositoryTrackingTheStagingNameIsRefusedWhole(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/odd"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Fatalf("a repository tracking %s = %+v, want refused failed", stagingName, got)
	}

	if names := entries(t, dir); len(names) != 0 {
		t.Fatalf("the refused clone left %v in the checkout", names)
	}
}

// AN EMPTY REPOSITORY IS CLONED, WITH NO COMMIT: GitHub's repository made with nothing in
// it holds no ref, and its clone is a clone all the same.
func TestAnEmptyRepositoryIsClonedWithNoCommit(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Cloned}) {
		t.Fatalf("an empty repository = %+v, want cloned with no commit", got)
	}

	if info, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
		t.Errorf("the empty repository's clone holds no .git: %v", err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Cloned}) {
		t.Errorf("an empty repository's clone read again = %+v", got)
	}
}

// A COMMIT WRITTEN IN UPPER CASE IS A COMMIT, never a branch of that name.
func TestACommitWrittenInUpperCaseIsCheckedOutAsOne(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: strings.ToUpper(repo.first)}, checkout(t),
		s.options(t, tokenHelper)); got != (Outcome{State: Cloned, Commit: repo.first}) {
		t.Fatalf("a commit in upper case = %+v, want cloned at %s", got, repo.first)
	}
}

// GIT NEVER RUNS AS ROOT: a checkout root's owns is no workspace owner's, and is refused
// before anything is read of it or asked of the server. "/" is root's, and holds things, so
// without the refusal it would read as not empty.
func TestACheckoutRootOwnsIsNeverClonedInto(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	var st unix.Stat_t
	if err := unix.Stat("/", &st); err != nil || st.Uid != 0 {
		t.Skip("/ is not root's here")
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, "/", s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Fatalf("a root-owned checkout = %+v, want refused failed before it is read", got)
	}

	if s.authed.Load() != 0 {
		t.Error("a clone into a root-owned checkout asked the server")
	}
}

// PUBLISHING REPLACES NOTHING: a name the checkout already holds refuses the whole move
// before any of it, so neither the file there nor anything else is touched, and .git,
// moved last, is never moved.
func TestPublishingReplacesNothingTheCheckoutHolds(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	staging := filepath.Join(root, stagingName)

	for _, d := range []string{filepath.Join(staging, ".git"), filepath.Join(staging, "src")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for name, body := range map[string]string{filepath.Join(staging, "README"): "clone",
		filepath.Join(root, "README"): "the owner's"} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fd, err := openDir(unix.AT_FDCWD, root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	if err := moveIntoPlace(fd); err == nil {
		t.Fatal("a move onto a name the checkout holds was made")
	}

	if body, _ := os.ReadFile(filepath.Join(root, "README")); string(body) != "the owner's" {
		t.Errorf("the checkout's own README now reads %q", body)
	}

	for _, name := range []string{".git", "src"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("%s was moved though the move was refused: %v", name, err)
		}
	}

	// AND A NAME TAKEN BETWEEN THE CHECK AND ITS RENAME is refused by the rename itself.
	if err := os.WriteFile(filepath.Join(root, "taken"), []byte("the owner's"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(staging, "taken"), []byte("clone"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := renameNoReplace(fd, stagingName+"/taken", fd, "taken"); err == nil {
		t.Fatal("a rename onto a name taken was made")
	}

	if body, _ := os.ReadFile(filepath.Join(root, "taken")); string(body) != "the owner's" {
		t.Errorf("a rename replaced the owner's file, which now reads %q", body)
	}
}
