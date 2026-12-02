package guestclone

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	// THE CLASH IS .git, WHICH MOVES LAST, so a move that skipped the check would have moved
	// every other name before its rename of .git refused, whatever order they are listed in.
	for name, body := range map[string]string{filepath.Join(staging, "a"): "clone", filepath.Join(staging, "b"): "clone",
		filepath.Join(root, ".git"): "the owner's"} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fd, err := openDir(unix.AT_FDCWD, root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	if moved, err := moveIntoPlace(t.Context(), fd); err == nil || moved != 0 {
		t.Fatalf("a move onto a name the checkout holds moved %d entries (%v), want none", moved, err)
	}

	if body, err := os.ReadFile(filepath.Join(root, ".git")); err != nil || string(body) != "the owner's" {
		t.Errorf("the checkout's own .git now reads %q", body)
	}

	for _, name := range []string{"src", "a", "b"} {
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

	if body, err := os.ReadFile(filepath.Join(root, "taken")); err != nil || string(body) != "the owner's" {
		t.Errorf("a rename replaced the owner's file, which now reads %q", body)
	}
}

// A CLONE WHOSE REMOTE CARRIES A CREDENTIAL IS NEVER PUBLISHED: it would leave the
// credential in the checkout's configuration, so it is refused and its staging removed.
func TestACloneWhoseRemoteCarriesACredentialIsNeverPublished(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)
	opts.URL = func(repository string) string {
		return strings.Replace(s.URL, "http://", "http://x-access-token:"+cloneToken+"@", 1) + "/" + repository + ".git"
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Fatalf("a clone whose remote names a credential = %+v, want refused failed", got)
	}

	if names := entries(t, dir); len(names) != 0 {
		t.Errorf("the refused clone left %v in the checkout", names)
	}
}

// A COMMIT ASKED FOR WHOLE IS THAT COMMIT: the id of an annotated tag, which git would
// peel to the commit it names, is no commit, and is refused as a ref not found.
func TestAnAnnotatedTagsIDIsNoCommit(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: repo.annotated}, dir,
		s.options(t, tokenHelper)); got != (Outcome{State: Refused, Reason: RefNotFound}) {
		t.Fatalf("a clone at an annotated tag's id = %+v, want refused ref_not_found", got)
	}

	if names := entries(t, dir); len(names) != 0 {
		t.Errorf("the refused clone left %v in the checkout", names)
	}
}

// A MOVE A RENAME REFUSED PARTWAY LEAVES BOTH HALVES, read as interrupted: what was moved
// stays in the checkout, the rest stays staged with .git among it, and nothing is removed,
// so the checkout never reads as cloned, nor as a checkout that was never cloned into.
// Not parallel: it replaces the package's rename.
func TestAMoveRefusedPartwayLeavesBothHalves(t *testing.T) {
	s, _ := newGitServer(t)
	dir := checkout(t)

	calls := 0
	renameEntry = func(from int, fromName string, to int, toName string) error {
		calls++
		if calls == 2 {
			return unix.EEXIST
		}

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Fatalf("a move refused partway = %+v, want refused interrupted", got)
	}

	if calls != 2 {
		t.Fatalf("the move made %d renames, want it to stop at the refused second", calls)
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName, ".git")); err != nil {
		t.Errorf("the staged .git is gone after a move refused partway: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Errorf("the checkout holds .git after a move refused before it: %v", err)
	}

	if names := entries(t, dir); len(names) != 2 {
		t.Errorf("the checkout holds %v, want the one entry moved and the staging directory", names)
	}

	// AND THE NEXT RUN READS IT AS INTERRUPTED, touching nothing.
	renameEntry = renameNoReplace

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Errorf("the run after a move refused partway = %+v, want refused interrupted", got)
	}
}

// A REPOSITORY MADE IN THE ROOT BEFORE THE LAST RENAME IS NEVER READ AS THE CLONE (#1150):
// the rename of .git refuses it, and the staged .git left behind keeps the checkout
// interrupted on every later run, whatever .git the root now holds. Not parallel: it
// replaces the package's rename.
func TestARepositoryMadeBeforeTheLastRenameIsNeverTheClone(t *testing.T) {
	s, _ := newGitServer(t)
	dir := checkout(t)

	renameEntry = func(from int, fromName string, to int, toName string) error {
		if fromName == ".git" {
			if out, err := gitInit(t, dir); err != nil {
				t.Errorf("git init the root: %v\n%s", err, out)
			}
		}

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Fatalf("a clone whose .git rename met another = %+v, want refused interrupted", got)
	}

	renameEntry = renameNoReplace

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Errorf("the run after it = %+v, want refused interrupted", got)
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName, ".git")); err != nil {
		t.Errorf("the staged .git is gone: %v", err)
	}
}

// A REPOSITORY MADE IN THE ROOT BEFORE AN EMPTY CLONE'S ONLY RENAME IS NEVER THE CLONE
// (#1150): an empty repository's clone is its .git alone, so its rename refused moves
// nothing, and the staged .git is kept beside the root's, read as interrupted then and
// on every later run. Not parallel: it replaces the package's rename.
func TestARepositoryMadeBeforeAnEmptyClonesRenameIsNeverTheClone(t *testing.T) {
	s, _ := newGitServer(t)
	dir := checkout(t)

	renameEntry = func(from int, fromName string, to int, toName string) error {
		if fromName == ".git" {
			if out, err := gitInit(t, dir); err != nil {
				t.Errorf("git init the root: %v\n%s", err, out)
			}
		}

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	for _, run := range []string{"the clone", "the run after it"} {
		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, s.options(t, tokenHelper)); got !=
			(Outcome{State: Refused, Reason: Interrupted}) {
			t.Fatalf("%s = %+v, want refused interrupted", run, got)
		}

		renameEntry = renameNoReplace
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName, ".git")); err != nil {
		t.Errorf("the staged .git is gone: %v", err)
	}
}

// A .git FILE THAT REFUSED THE LAST RENAME KEEPS THE CHECKOUT INTERRUPTED (#1150): the
// staged .git beside it is a move that never reached its end, on every later run too,
// never a checkout read as merely not empty. Not parallel: it replaces the package's rename.
func TestAGitFileThatRefusedTheLastRenameKeepsTheCheckoutInterrupted(t *testing.T) {
	s, _ := newGitServer(t)
	dir := checkout(t)

	renameEntry = func(from int, fromName string, to int, toName string) error {
		if fromName == ".git" {
			if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /elsewhere\n"), 0o600); err != nil {
				t.Error(err)
			}
		}

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	for _, run := range []string{"the clone", "the run after it"} {
		if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
			(Outcome{State: Refused, Reason: Interrupted}) {
			t.Fatalf("%s = %+v, want refused interrupted", run, got)
		}

		renameEntry = renameNoReplace
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName, ".git")); err != nil {
		t.Errorf("the staged .git is gone: %v", err)
	}
}

// A FILE OF THE STAGING DIRECTORY'S NAME IS NO STAGING (#1150): billet makes only a
// directory there, so a checkout holding the owner's file of that name is one that holds
// something, never an interrupted clone.
func TestAFileOfTheStagingNameIsNoStaging(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if err := os.WriteFile(filepath.Join(dir, stagingName), []byte("the owner's"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: NotEmpty}) {
		t.Fatalf("a checkout holding a file of the staging name = %+v, want refused not_empty", got)
	}
}

// A MOVE ITS BOUND ENDS ONCE BEGUN FINISHES WHOLE (#1150): its renames take microseconds,
// and one stopped between two would leave a checkout split for good, so a move that has
// begun publishes the whole clone, and only one not begun is held to the bound. Not
// parallel: it replaces the package's rename.
func TestAMoveItsBoundEndsOnceBegunFinishesWhole(t *testing.T) {
	s, repo := newGitServer(t)
	dir := checkout(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	calls := 0
	renameEntry = func(from int, fromName string, to int, toName string) error {
		calls++
		if calls == 1 {
			cancel()
		}

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	if got := Clone(ctx, Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Cloned, Commit: repo.main}) {
		t.Fatalf("a move its context ended once begun = %+v, want cloned at %s", got, repo.main)
	}

	if calls != 2 || ctx.Err() == nil {
		t.Fatalf("the move made %d renames with its context %v, want both of acme/api's after it ended", calls,
			ctx.Err())
	}

	for _, name := range []string{"README", ".git/HEAD"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("the published checkout has no %s: %v", name, err)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName)); !os.IsNotExist(err) {
		t.Errorf("the staging directory is still there after a whole move: %v", err)
	}
}

// A LINK OF THE STAGING DIRECTORY'S NAME IS NO STAGING, whatever it names (#1150): it is
// read as itself, never followed to a directory, so a checkout holding one holds something.
func TestALinkOfTheStagingNameIsNoStaging(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if err := os.Symlink(t.TempDir(), filepath.Join(dir, stagingName)); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: NotEmpty}) {
		t.Fatalf("a checkout holding a link of the staging name = %+v, want refused not_empty", got)
	}
}

// A FILE THE OWNER MADE OF THE STAGING NAME AFTER A CLONE KEEPS IT CLONED (#1150): billet
// makes only a directory there, and a repository tracking the name is never published, so
// the file is the owner's and hides no staged move.
func TestAFileOfTheStagingNameAfterACloneKeepsItCloned(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got.State != Cloned {
		t.Fatalf("the first clone = %+v", got)
	}

	if err := os.WriteFile(filepath.Join(dir, stagingName), []byte("the owner's"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got !=
		(Outcome{State: Cloned, Commit: repo.main}) {
		t.Fatalf("a cloned checkout holding a file of the staging name = %+v, want cloned at %s", got, repo.main)
	}

	if body, err := os.ReadFile(filepath.Join(dir, stagingName)); err != nil || string(body) != "the owner's" {
		t.Errorf("the owner's file of the staging name reads %q (%v)", body, err)
	}
}

// A REFUSAL NEVER CLEANS A STAGED CLONE AWAY FROM A ROOT ANOTHER REPOSITORY NOW HOLDS
// (#1150): the root held no .git when the clone began, so one there at its refusal is
// another's, and the staged clone stays beside it, read as interrupted then and on every
// later run, never the other repository read as the clone.
func TestARefusalBesideARepositoryMadeMeanwhileKeepsItsStaging(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	var once sync.Once

	hook := func() {
		once.Do(func() {
			if out, err := gitInit(t, dir); err != nil {
				t.Errorf("git init the root: %v\n%s", err, out)
			}
		})
	}
	s.onRequest.Store(&hook)

	missing := Request{Repository: "acme/api", Ref: strings.Repeat("0", 40)}

	if got := Clone(t.Context(), missing, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Fatalf("a refusal beside a repository made meanwhile = %+v, want refused interrupted", got)
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName)); err != nil {
		t.Fatalf("the staged clone was removed: %v", err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Errorf("the run after it = %+v, want refused interrupted", got)
	}
}

// A HEAD NAMING AN OBJECT THAT IS NOT THERE IS NO EMPTY CLONE (#1150): an empty clone's
// HEAD names a branch not yet born, so a checkout whose HEAD is detached at a missing
// commit, with no ref, is refused rather than read as a clone of an empty repository.
func TestABrokenDetachedHeadIsNoEmptyClone(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got.State != Cloned {
		t.Fatalf("the first clone = %+v", got)
	}

	gitDir := filepath.Join(dir, ".git")
	for _, name := range []string{"refs", "packed-refs"} {
		if err := os.RemoveAll(filepath.Join(gitDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Fatalf("a checkout whose HEAD names a missing commit = %+v, want refused failed", got)
	}
}

// gitInit makes dir a repository with git's own defaults, as the suite's git runs.
func gitInit(t *testing.T, dir string) ([]byte, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", dir)
	cmd.Env = gitEnviron()

	return cmd.CombinedOutput()
}

// A FAILED CLONE OF A MISSING BRANCH BESIDE A REPOSITORY MADE MEANWHILE STAYS INTERRUPTED
// (#1150): git empties the staging directory it did not make when its clone fails, so the
// refusal marks the staging as a move staged, and no later run reads the other repository
// as the clone.
func TestAFailedBranchCloneBesideARepositoryMadeMeanwhileStaysInterrupted(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	var once sync.Once

	hook := func() {
		once.Do(func() {
			if out, err := gitInit(t, dir); err != nil {
				t.Errorf("git init the root: %v\n%s", err, out)
			}
		})
	}
	s.onRequest.Store(&hook)

	for _, run := range []string{"the clone", "the run after it"} {
		if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "no-such-branch"}, dir,
			s.options(t, tokenHelper)); got != (Outcome{State: Refused, Reason: Interrupted}) {
			t.Fatalf("%s = %+v, want refused interrupted", run, got)
		}
	}
}

// A STAGING DIRECTORY SWAPPED FOR ANOTHER IS NEVER REMOVED BY THE REFUSAL (#1150): only the
// directory the clone made, by its inode, is the clone's to remove; another of the name is
// left as it is, read as interrupted. Not parallel: it replaces the package's rename, which
// swaps the directory once git has ended and refuses the move before anything moved.
func TestARefusalNeverRemovesAStagingDirectorySwappedIn(t *testing.T) {
	s, _ := newGitServer(t)
	dir := checkout(t)

	renameEntry = func(int, string, int, string) error {
		if err := os.Rename(filepath.Join(dir, stagingName), filepath.Join(dir, "moved")); err != nil {
			t.Error(err)
		}

		if err := os.Mkdir(filepath.Join(dir, stagingName), 0o700); err != nil {
			t.Error(err)
		}

		if err := os.WriteFile(filepath.Join(dir, stagingName, "kept"), []byte("kept"), 0o600); err != nil {
			t.Error(err)
		}

		return unix.EIO
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Interrupted}) {
		t.Fatalf("a refusal over a staging directory swapped in = %+v, want refused interrupted", got)
	}

	if body, err := os.ReadFile(filepath.Join(dir, stagingName, "kept")); err != nil || string(body) != "kept" {
		t.Fatalf("the swapped-in directory's file reads %q (%v), want it kept", body, err)
	}
}

// AN UNBORN HEAD NAMING NO BRANCH IS NO EMPTY CLONE (#1150): a HEAD naming a tag, with no
// ref, is refused rather than read as a clone of an empty repository.
func TestAHeadNamingATagIsNoEmptyClone(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)

	if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got != (Outcome{State: Cloned}) {
		t.Fatalf("the empty repository's clone = %+v", got)
	}

	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/tags/missing\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Fatalf("a checkout whose HEAD names a tag = %+v, want refused failed", got)
	}
}

// THE PREFLIGHT REFUSES A CLASH ON ANY NAME BEFORE ANYTHING MOVES (#1150): not one rename
// is made, the clash being the last ordinary name staging lists, so a check made name by
// name as each is moved would have renamed the ones listed before it. Not parallel: it
// replaces the package's rename.
func TestThePreflightRefusesAnyClashBeforeAnythingMoves(t *testing.T) {
	root := t.TempDir()
	staging := filepath.Join(root, stagingName)

	if err := os.MkdirAll(filepath.Join(staging, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"a", "m", "z"} {
		if err := os.WriteFile(filepath.Join(staging, name), []byte("clone"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stagingFD, err := openDir(unix.AT_FDCWD, staging)
	if err != nil {
		t.Fatal(err)
	}

	listed, err := dirNames(stagingFD)
	unix.Close(stagingFD)

	if err != nil {
		t.Fatal(err)
	}

	clash := ""
	for _, name := range listed {
		if name != ".git" {
			clash = name
		}
	}

	if err := os.WriteFile(filepath.Join(root, clash), []byte("the owner's"), 0o600); err != nil {
		t.Fatal(err)
	}

	renamed := 0
	renameEntry = func(from int, fromName string, to int, toName string) error {
		renamed++

		return renameNoReplace(from, fromName, to, toName)
	}

	t.Cleanup(func() { renameEntry = renameNoReplace })

	fd, err := openDir(unix.AT_FDCWD, root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	if moved, err := moveIntoPlace(t.Context(), fd); err == nil || moved != 0 || renamed != 0 {
		t.Fatalf("a move onto %s, which the checkout holds, moved %d with %d renames (%v), want none asked", clash,
			moved, renamed, err)
	}
}

// A REPOSITORY BESIDE AN EMPTY STAGING DIRECTORY IS NEVER THE CLONE (#1150): the root's
// repository is the clone only by its remote, the one URL cloned, so one made beside a
// clone whose staging was emptied is a checkout that holds something.
func TestARepositoryBesideAnEmptyStagingIsNeverTheClone(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	if out, err := gitInit(t, dir); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	if err := os.Mkdir(filepath.Join(dir, stagingName), 0o700); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: NotEmpty}) {
		t.Fatalf("a repository beside an empty staging directory = %+v, want refused not_empty", got)
	}
}

// A STAGING DIRECTORY SWAPPED IN BESIDE A REPOSITORY MADE MEANWHILE IS NEVER MARKED (#1150):
// only the directory the clone made is the clone's to mark; another of the name gains
// nothing from the refusal. The swap and the repository are made while git fetches a branch
// the repository has not, so the clone fails and the refusal meets both.
func TestASwappedStagingBesideARepositoryIsNeverMarked(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	dir := checkout(t)

	var (
		once        sync.Once
		replacement atomic.Pointer[os.FileInfo]
	)

	hook := func() {
		once.Do(func() {
			if err := os.Rename(filepath.Join(dir, stagingName), filepath.Join(dir, "moved")); err != nil {
				t.Error(err)
			}

			if err := os.Mkdir(filepath.Join(dir, stagingName), 0o700); err != nil {
				t.Error(err)
			}

			// ITS IDENTITY, not a file in it: git empties a destination it did not make.
			info, err := os.Stat(filepath.Join(dir, stagingName))
			if err != nil {
				t.Error(err)
			} else {
				replacement.Store(&info)
			}

			if out, err := gitInit(t, dir); err != nil {
				t.Errorf("git init: %v\n%s", err, out)
			}
		})
	}
	s.onRequest.Store(&hook)

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "no-such-branch"}, dir,
		s.options(t, tokenHelper)); got != (Outcome{State: Refused, Reason: Interrupted}) {
		t.Fatalf("a refusal beside a repository over a staging directory swapped in = %+v, want refused interrupted", got)
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName, ".git")); !os.IsNotExist(err) {
		t.Fatalf("the swapped-in directory was marked as a staged move: %v", err)
	}

	made := replacement.Load()
	if made == nil {
		t.Fatal("the hook never swapped the staging directory")
	}

	if now, err := os.Stat(filepath.Join(dir, stagingName)); err != nil || !os.SameFile(now, *made) {
		t.Fatalf("the swapped-in directory is gone or another (%v)", err)
	}
}

// AN EMPTY CLONE'S HEAD NAMES ITS BRANCH ITSELF (#1150): a HEAD naming a symbolic tag that
// names an unborn branch is no clone of an empty repository, nor is one beside a ref git
// skipped as broken.
func TestAnEmptyClonesHeadNamesItsBranchItself(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	for name, spoil := range map[string]func(t *testing.T, gitDir string){
		"a HEAD naming a symbolic tag": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := os.MkdirAll(filepath.Join(gitDir, "refs", "tags"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "refs", "tags", "t"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/tags/t\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a ref git skips as broken": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "broken"), []byte("not a ref\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := checkout(t)
		opts := s.options(t, tokenHelper)

		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got != (Outcome{State: Cloned}) {
			t.Fatalf("%s: the empty repository's clone = %+v", name, got)
		}

		spoil(t, filepath.Join(dir, ".git"))

		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got !=
			(Outcome{State: Refused, Reason: Failed}) {
			t.Errorf("%s: = %+v, want refused failed", name, got)
		}
	}
}

// A CHECKOUT'S REPOSITORY IS THE CLONE ONLY ON ITS OWN VOLUME AND BY ITS ONE ORIGIN (#1150): a
// .git naming another directory's repository, or an origin listed twice (git fetches from
// the first, and config --get answers the last), is a checkout that holds something.
func TestACheckoutsRepositoryIsTheCloneOnlyByItsOwnOrigin(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	for name, spoil := range map[string]func(t *testing.T, dir, url string){
		"an origin listed twice, the clone's last": func(t *testing.T, dir, url string) {
			t.Helper()

			gitIn(t, dir, "config", "remote.origin.url", "https://elsewhere.example/other.git")
			gitIn(t, dir, "config", "--add", "remote.origin.url", url)
		},
		// AN objects/info THAT IS A LINK, to a directory holding no alternates: the lookup of
		// alternates follows no link to get there.
		"a .git whose objects/info is a link": func(t *testing.T, dir, _ string) {
			t.Helper()

			info := filepath.Join(dir, ".git", "objects", "info")
			if err := os.RemoveAll(info); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(t.TempDir(), info); err != nil {
				t.Fatal(err)
			}
		},
		// OBJECTS THAT ARE A LINK to another clone's, of the same repository.
		"a .git whose objects are another's": func(t *testing.T, dir, _ string) {
			t.Helper()

			elsewhere := checkout(t)
			if got := Clone(t.Context(), Request{Repository: "acme/api"}, elsewhere, s.options(t, tokenHelper)); got.State != Cloned {
				t.Fatalf("the other clone = %+v", got)
			}

			objects := filepath.Join(dir, ".git", "objects")
			if err := os.RemoveAll(objects); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(filepath.Join(elsewhere, ".git", "objects"), objects); err != nil {
				t.Fatal(err)
			}
		},
		// A URL GIT WOULD FETCH FROM ELSEWHERE, its origin rewritten.
		"an origin a rewrite sends elsewhere": func(t *testing.T, dir, url string) {
			t.Helper()

			gitIn(t, dir, "config", "url.https://elsewhere.example/.insteadOf", url)
		},
		// AN ORIGIN ONLY AN INCLUDED FILE NAMES, from outside the checkout.
		"an origin only an include names": func(t *testing.T, dir, url string) {
			t.Helper()

			included := filepath.Join(t.TempDir(), "origin.conf")
			if err := os.WriteFile(included, []byte("[remote \"origin\"]\n\turl = "+url+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			gitIn(t, dir, "config", "--unset-all", "remote.origin.url")
			gitIn(t, dir, "config", "include.path", included)
		},
		// ANOTHER CLONE OF THE SAME REPOSITORY, whose origin is the one cloned: only the
		// commondir check tells it from this checkout's own.
		"a .git naming another's common directory": func(t *testing.T, dir, _ string) {
			t.Helper()

			elsewhere := checkout(t)
			if got := Clone(t.Context(), Request{Repository: "acme/api"}, elsewhere, s.options(t, tokenHelper)); got.State != Cloned {
				t.Fatalf("the other clone = %+v", got)
			}

			if err := os.WriteFile(filepath.Join(dir, ".git", "commondir"), []byte(filepath.Join(elsewhere, ".git")+"\n"),
				0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := checkout(t)
		opts := s.options(t, tokenHelper)

		if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got.State != Cloned {
			t.Fatalf("%s: the first clone = %+v", name, got)
		}

		spoil(t, dir, opts.url("acme/api"))

		if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got !=
			(Outcome{State: Refused, Reason: NotEmpty}) {
			t.Errorf("%s: = %+v, want refused not_empty", name, got)
		}
	}
}

// AN EMPTY CLONE'S BRANCH IS ONE GIT TAKES, AND NO REF HOLDS IT (#1150): a HEAD naming a
// malformed branch, or one a dangling symbolic ref holds, is no empty clone.
func TestAnEmptyClonesBranchIsWellFormedAndAbsent(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	for name, spoil := range map[string]func(t *testing.T, gitDir string){
		"a malformed branch": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/bad..name\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"an unborn branch beside another a dangling symbolic ref holds": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "other"), []byte("ref: refs/heads/gone\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a branch a dangling symbolic ref holds": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "held"), []byte("ref: refs/heads/gone\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/held\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := checkout(t)
		opts := s.options(t, tokenHelper)

		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got != (Outcome{State: Cloned}) {
			t.Fatalf("%s: the empty repository's clone = %+v", name, got)
		}

		spoil(t, filepath.Join(dir, ".git"))

		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got !=
			(Outcome{State: Refused, Reason: Failed}) {
			t.Errorf("%s: = %+v, want refused failed", name, got)
		}
	}
}

// ONLY THE CLONE AND ITS FETCH REACH THE REPOSITORY (#1150): every other git command runs
// with no protocol and no credential helper, so a checkout's inspection fetches nothing a
// repository's own configuration names.
func TestOnlyTheCloneReachesTheRepository(t *testing.T) {
	t.Parallel()

	r := runner{opts: Options{URL: GitHubURL}}

	offline := r.command(t.Context(), t.TempDir(), "rev-parse", "HEAD")

	net := r
	net.online = true
	online := net.command(t.Context(), t.TempDir(), "clone")

	if !slices.Contains(offline.Env, "GIT_ALLOW_PROTOCOL=") || !slices.Contains(offline.Env, "GIT_NO_LAZY_FETCH=1") {
		t.Errorf("an offline command's environment is %v, want no protocol and no lazy fetch", offline.Env)
	}

	if strings.Contains(strings.Join(offline.Args, " "), DefaultHelper) {
		t.Errorf("an offline command names the credential helper: %v", offline.Args)
	}

	if !slices.Contains(online.Env, "GIT_ALLOW_PROTOCOL=https") ||
		!strings.Contains(strings.Join(online.Args, " "), DefaultHelper) {
		t.Errorf("the clone's command is %v in %v, want https and the helper", online.Args, online.Env)
	}
}

// AN INSPECTION THAT COULD NOT RUN IS ASKED AGAIN, AND ENDS (#1150): an answer after a
// failure is the answer, and one never given is an error, never a clone pending for good.
func TestAnInspectionIsAskedAgainAndEnds(t *testing.T) {
	t.Parallel()

	calls := 0
	if ok, err := retryInspection(t.Context(), func() (bool, error) {
		calls++
		if calls == 1 {
			return false, errors.New("git did not start")
		}

		return true, nil
	}); err != nil || !ok || calls != 2 {
		t.Errorf("an inspection that answered on its second ask = %t, %v after %d asks", ok, err, calls)
	}

	calls = 0
	if _, err := retryInspection(t.Context(), func() (bool, error) {
		calls++

		return false, errors.New("git did not start")
	}); err == nil || calls != 4 {
		t.Errorf("an inspection never answered = %v after %d asks, want an error after four", err, calls)
	}
}

// AN EMPTY CLONE'S CHECK OF ITS REFS ENDS, WHATEVER THEY HOLD (#1150): a packed-refs that is
// a FIFO, with no writer or an idle one, is never waited on, and a refs tree wider than an
// empty clone's is never walked whole.
func TestAnEmptyClonesRefCheckEnds(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	for name, spoil := range map[string]func(t *testing.T, gitDir string){
		"a packed-refs FIFO with no writer": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := unix.Mkfifo(filepath.Join(gitDir, "packed-refs"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a packed-refs FIFO with an idle writer": func(t *testing.T, gitDir string) {
			t.Helper()

			fifo := filepath.Join(gitDir, "packed-refs")
			if err := unix.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}

			writer, err := os.OpenFile(fifo, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { writer.Close() })
		},
		"a refs tree wider than an empty clone's": func(t *testing.T, gitDir string) {
			t.Helper()

			for i := range maxRefEntries + 1 {
				if err := os.Mkdir(filepath.Join(gitDir, "refs", "heads", "d"+strconv.Itoa(i)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		dir := checkout(t)
		opts := s.options(t, tokenHelper)

		if got := Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts); got != (Outcome{State: Cloned}) {
			t.Fatalf("%s: the empty repository's clone = %+v", name, got)
		}

		if err := os.MkdirAll(filepath.Join(dir, ".git", "refs", "heads"), 0o700); err != nil {
			t.Fatal(err)
		}

		spoil(t, filepath.Join(dir, ".git"))

		// GIT ITSELF WAITS ON A FIFO WITH NO WRITER, and is killed whole at the bound; billet's
		// own read never waits on one.
		opts.Bound = 5 * time.Second
		done := make(chan Outcome, 1)

		go func() { done <- Clone(t.Context(), Request{Repository: "acme/empty"}, dir, opts) }()

		select {
		case got := <-done:
			if got != (Outcome{State: Refused, Reason: Failed}) && got != (Outcome{State: Refused, Reason: TimedOut}) {
				t.Errorf("%s: = %+v, want refused failed or timed out", name, got)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the check did not end within 30 s", name)
		}
	}
}

// THE REF CHECK ITSELF ANSWERS, WITH TIME TO SPARE, WHATEVER THE REFS HOLD (#1150): a
// packed-refs that is a FIFO, with no writer or an idle one, or a directory wider than its
// budget, is a repository holding something, answered at once rather than waited on.
func TestTheRefCheckAnswersAtOnce(t *testing.T) {
	t.Parallel()

	for name, spoil := range map[string]func(t *testing.T, gitDir string){
		"a packed-refs FIFO with no writer": func(t *testing.T, gitDir string) {
			t.Helper()

			if err := unix.Mkfifo(filepath.Join(gitDir, "packed-refs"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a packed-refs FIFO with an idle writer": func(t *testing.T, gitDir string) {
			t.Helper()

			fifo := filepath.Join(gitDir, "packed-refs")
			if err := unix.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}

			writer, err := os.OpenFile(fifo, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { writer.Close() })
		},
		"a directory wider than the budget": func(t *testing.T, gitDir string) {
			t.Helper()

			for i := range maxRefEntries + 1 {
				if err := os.Mkdir(filepath.Join(gitDir, "refs", "heads", "d"+strconv.Itoa(i)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		dir := t.TempDir()
		gitDir := filepath.Join(dir, ".git")

		if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
			t.Fatal(err)
		}

		if none, err := holdsNoRef(t.Context(), dir); err != nil || !none {
			t.Fatalf("%s: an empty refs tree = %t, %v; want no ref", name, none, err)
		}

		spoil(t, gitDir)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		none, err := holdsNoRef(ctx, dir)

		if ctx.Err() != nil {
			t.Errorf("%s: the check ran out its time", name)
		}

		cancel()

		if err != nil || none {
			t.Errorf("%s: = %t, %v; want a ref held, answered", name, none, err)
		}
	}
}
