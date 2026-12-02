package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// gitBinary is the git a test runs, or the test is skipped.
func gitBinary(t *testing.T) string {
	t.Helper()

	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this machine")
	}

	// THE FIXTURES ARE THE TEST ACCOUNT'S: run as root they are root's, which a report
	// refuses to read (serve_linux_test.go reads one as its owner).
	if os.Geteuid() == 0 {
		t.Skip("the git fixtures are the test account's own, and root's are never read")
	}

	return bin
}

// A CLONE ONE LEVEL DOWN, where ext4's lost+found sends `git clone`, is read as the root's
// would be, its names under its own.
func TestARepositoryOneLevelDownIsRead(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	root := t.TempDir()
	if err := os.Rename(r.dir, filepath.Join(root, "test")); err != nil {
		t.Fatal(err)
	}

	r.dir = filepath.Join(root, "test")
	g := &Git{Dir: root, Binary: r.bin}

	if rep := g.Report(t.Context()); rep.State != Saved {
		t.Fatalf("a pushed clone one level down answered %+v, want saved", rep)
	}

	r.write("draft.txt", "d\n")
	r.write("b.txt", "b\n")
	r.git("add", "b.txt")
	r.git("commit", "-q", "-m", "local")

	rep := g.Report(t.Context())
	if rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{"test/draft.txt"}) ||
		len(rep.Unpushed) != 1 || !strings.HasPrefix(rep.Unpushed[0], "test: ") {
		t.Fatalf("a clone one level down holding work answered %+v", rep)
	}
}

// A COMMIT ONLY A REMOTE ON A PATH HOLDS IS UNPUSHED: that remote is on the disk a removal
// destroys.
func TestACommitOnlyALocalRemoteHoldsIsUnpushed(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	backup := filepath.Join(t.TempDir(), "backup.git")
	r.run(backup, "init", "-q", "--bare", "-b", "main")
	r.git("remote", "add", "backup", backup)
	r.write("b.txt", "b\n")
	r.commit("only in the backup")
	r.git("push", "-q", "backup", "main")

	if rep := r.report(); rep.State != Unsaved || len(rep.Unpushed) != 1 ||
		!strings.HasSuffix(rep.Unpushed[0], " only in the backup") {
		t.Fatalf("a commit only a remote on a path holds answered %+v, want it unpushed", rep)
	}

	for url, network := range map[string]bool{
		"https://github.com/acme/test.git": true, "ssh://git@github.com/acme/test": true,
		"git@github.com:acme/test.git": true, "/home/runner/backup.git": false, "file:///srv/x.git": false,
		"../sibling.git": false, "./x": false, "relative": false, "FILE:///x": false,
		// THE GUEST ITSELF, whose disks a removal destroys, and a helper's address.
		"ssh://localhost/home/me/backup.git": false, "localhost:backup.git": false,
		"http://127.0.0.1:3000/x.git": false, "ssh://git@[::1]:22/x": false, "https://0.0.0.0/x": false,
		"ssh://me@dev.localhost/x": false, "ext::git %S /srv/backup.git": false, "fd::17": false,
		"https://github.com:443/acme/test.git": true,
		"[::1]:repo.git":                       false, "git@[::1]:repo.git": false, "git@127.1:x": false, "ssh://0x7f000001/x": false,
		"ssh://2130706433/x": false, "git@[2001:db8::1]:x.git": true, "[::1": false,
		"ssh://%6cocalhost/x": false, "ssh://[fe80::1%25eth0]/x": false, "git@[fe80::1%eth0]:x": false,
		"ssh://a@b@localhost/x": false, "a@b@localhost:x": false,
		"https://localhost?@example.com/r": false, "https://127.0.0.1#@example.com/r": false,
		"https://_localdnsstub/x": false, "https://example.com/r?a=b": true,
		"ssh://example.com?@localhost/x": false, "ssh://example.com#@127.0.0.1/x": false,
		"git+ssh://e.com?@localhost/x":     false,
		"ssh://localhost%2f@example.com/x": false, "ssh://localhost.localdomain/x": false,
		"ssh://[2001:db8::1]example.com/x": false, "https://[192.0.2.10]/x": false, "ssh://[2001:db8::1]:22/x": true,
		"x/[a]:b.bundle": false, "[a/b]:c.bundle": false, "git@example.com:pa%th/repo.git": true,
		"ssh://u[1]@example.com/x": false, "git@github.com:22:x.git": true,
		"https://a.localhost.localdomain./x": false, "https://ｌocalhost/x": false, "SSH://example.com/x": false,
		"git@ｌocalhost:x": false,
		// A SCHEME IS ANCHORED, and only a network transport's.
		"/srv/a://b.git": false, "foo://host/x": false, "https:///x": false,
	} {
		if got := networkURL(url); got != network {
			t.Errorf("networkURL(%q) = %v, want %v", url, got, network)
		}
	}
}

// WHAT GIT IS TOLD NOT TO LOOK AT, OR CANNOT LOOK AT, IS UNREAD, never saved: an entry
// assumed unchanged or skipped in the worktree, a linked worktree whose repository lives
// elsewhere, and a directory git could not read.
func TestWhatGitCannotVouchForIsUnread(t *testing.T) {
	t.Parallel()

	hidden := newRepo(t)
	hidden.write("a.txt", "a\n")
	hidden.commit("first")
	hidden.pushed()
	hidden.git("update-index", "--assume-unchanged", "a.txt")
	hidden.write("a.txt", "edited but hidden\n")

	if rep := hidden.report(); rep.State != Unread || rep.Why != WhyHidden {
		t.Fatalf("an entry assumed unchanged answered %+v, want unread", rep)
	}

	skipped := newRepo(t)
	skipped.write("a.txt", "a\n")
	skipped.commit("first")
	skipped.pushed()
	skipped.git("update-index", "--skip-worktree", "a.txt")

	if rep := skipped.report(); rep.State != Unread || rep.Why != WhyHidden {
		t.Fatalf("an entry skipped in the worktree answered %+v, want unread", rep)
	}

	linked := newRepo(t)
	linked.write("a.txt", "a\n")
	linked.commit("first")
	worktree := filepath.Join(t.TempDir(), "linked")
	linked.git("worktree", "add", "-q", worktree)

	if rep := (&Git{Dir: worktree, Binary: linked.bin}).Report(t.Context()); rep.State != Unread ||
		rep.Why != WhyLayout {
		t.Fatalf("a linked worktree answered %+v, want unread", rep)
	}

	unreadable := newRepo(t)
	unreadable.write("a.txt", "a\n")
	unreadable.commit("first")
	unreadable.pushed()
	unreadable.write("locked/notes.txt", "n\n")

	if err := os.Chmod(filepath.Join(unreadable.dir, "locked"), 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(filepath.Join(unreadable.dir, "locked"), 0o755); err != nil {
			t.Logf("restore the directory's mode: %v", err)
		}
	})

	if rep := unreadable.report(); rep.State != Unread || rep.Why != WhyGit {
		t.Fatalf("a directory git could not read answered %+v, want unread", rep)
	}
}

// repo is a checkout a test makes with the real git, and the bare remote it pushes to.
type repo struct {
	t   *testing.T
	bin string
	dir string
}

func newRepo(t *testing.T) *repo {
	t.Helper()

	r := &repo{t: t, bin: gitBinary(t), dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	// A REMOTE REACHED OVER A NETWORK, as GitHub is. A test cannot push to one, so a push
	// is recorded as a fetch from it records it (pushed): a remote that is a path, or a
	// push URL that is, is on the disk a removal destroys, and counts for nothing.
	r.git("remote", "add", "origin", "https://example.invalid/acme/test.git")

	return r
}

// pushed records main as on origin, as a fetch from it after a push would.
func (r *repo) pushed() {
	r.t.Helper()
	r.git("update-ref", "refs/remotes/origin/main", "main")
}

func (r *repo) git(args ...string) string { return r.run(r.dir, args...) }

func (r *repo) run(dir string, args ...string) string {
	r.t.Helper()

	if dir != r.dir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			r.t.Fatal(err)
		}
	}

	cmd := exec.CommandContext(r.t.Context(), r.bin, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null"}

	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

func (r *repo) write(name, body string) {
	r.t.Helper()

	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) commit(msg string) {
	r.t.Helper()

	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
}

func (r *repo) report() Report {
	r.t.Helper()

	ctx, cancel := context.WithTimeout(r.t.Context(), GitBound)
	defer cancel()

	return (&Git{Dir: r.dir, Binary: r.bin}).Report(ctx)
}

func TestACheckoutWithNoRepositoryNamesWhatItHolds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	g := &Git{Dir: dir, Binary: gitBinary(t)}

	if rep := g.Report(t.Context()); rep.State != Saved {
		t.Fatalf("an empty checkout answered %+v, want saved", rep)
	}

	// A lost+found NOT ROOT'S, or not empty, is the owner's like any other entry: only the
	// one ext4 made is exempt (serve_linux_test.go holds that one).
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}

	if rep := g.Report(t.Context()); rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{"lost+found/"}) {
		t.Fatalf("a lost+found the owner made answered %+v, want it named", rep)
	}

	if err := os.Remove(filepath.Join(dir, "lost+found")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, "clone"), 0o755); err != nil {
		t.Fatal(err)
	}

	rep := g.Report(t.Context())
	if rep.State != Unsaved || !slices.Equal(slices.Sorted(slices.Values(rep.Uncommitted)), []string{"clone/", "notes.txt"}) {
		t.Fatalf("a checkout holding files and no repository answered %+v", rep)
	}
}

// THE BRANCH A CHECKOUT IS ON IS REPORTED, saved or not, and none when HEAD is detached
// or the repository is not the checkout's root (#1037).
func TestTheBranchACheckoutIsOnIsReported(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	if rep := r.report(); rep.State != Saved || rep.Branch != "main" {
		t.Fatalf("a pushed checkout on main answered %+v", rep)
	}

	r.git("checkout", "-q", "-b", "feature/resumed")
	r.write("b.txt", "b\n")

	if rep := r.report(); rep.State != Unsaved || rep.Branch != "feature/resumed" {
		t.Fatalf("an unsaved checkout on feature/resumed answered %+v", rep)
	}

	r.git("checkout", "-q", "--detach", "main")

	// READ, so no branch is git's answer and not an unread report's.
	if rep := r.report(); rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{"b.txt"}) ||
		rep.Branch != "" {
		t.Fatalf("a detached checkout answered %+v; want b.txt unsaved, no branch claimed", rep)
	}

	r.git("checkout", "-q", "main")

	root := t.TempDir()
	if err := os.Rename(r.dir, filepath.Join(root, "test")); err != nil {
		t.Fatal(err)
	}

	if rep := (&Git{Dir: root, Binary: r.bin}).Report(t.Context()); rep.State != Unsaved ||
		!slices.Equal(rep.Uncommitted, []string{"test/b.txt"}) || rep.Branch != "" {
		t.Fatalf("a repository one level down answered %+v; want test/b.txt unsaved, no branch: its branch is "+
			"no checkout's", rep)
	}
}

// A BRANCH THAT CANNOT BE READ IS NONE CLAIMED, never an unread report (#1037): the
// branch decides nothing about a removal, so a git that answers everything but it still
// reads the checkout.
func TestABranchThatCannotBeReadIsNoneClaimed(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	// THE REAL GIT FOR EVERYTHING BUT `branch`, which fails as a git too old to know
	// --show-current does.
	stub := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = branch ] && { echo 'unknown option' >&2; exit 129; }; done\n" +
		"exec " + r.bin + " \"$@\"\n"

	if err := forkSafeWriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	if rep := (&Git{Dir: r.dir, Binary: stub}).Report(t.Context()); rep.State != Saved || rep.Branch != "" {
		t.Fatalf("a checkout whose branch cannot be read answered %+v; want saved, no branch claimed", rep)
	}

	r.write("b.txt", "b\n")

	if rep := (&Git{Dir: r.dir, Binary: stub}).Report(t.Context()); rep.State != Unsaved || rep.Branch != "" {
		t.Fatalf("an unsaved checkout whose branch cannot be read answered %+v", rep)
	}
}

func TestARepositoryWhoseWorkIsOnItsRemoteIsSaved(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write(".gitignore", "build/\n")
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()
	// IGNORED IS NOT UNSAVED: what .gitignore names is the build's, made again.
	r.write("build/out.bin", "x")

	if rep := r.report(); rep.State != Saved {
		t.Fatalf("a pushed repository answered %+v", rep)
	}
}

func TestWorkNotCommittedAndCommitsOnNoRemoteAreNamed(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.write("old.txt", "old\n")
	r.commit("first")
	r.pushed()

	r.write("b.txt", "b\n")
	r.commit("second, not pushed")

	r.write("a.txt", "changed\n")
	r.write("new/untracked.txt", "u\n")
	r.git("mv", "old.txt", "renamed.txt")

	rep := r.report()
	if rep.State != Unsaved {
		t.Fatalf("answered %+v", rep)
	}

	want := []string{"a.txt", "new/untracked.txt", "renamed.txt"}
	if got := slices.Sorted(slices.Values(rep.Uncommitted)); !slices.Equal(got, want) {
		t.Fatalf("uncommitted %q, want %q (a rename is one change, named by its new path)", got, want)
	}

	if len(rep.Unpushed) != 1 || !strings.HasSuffix(rep.Unpushed[0], " second, not pushed") {
		t.Fatalf("unpushed %q, want the one commit not pushed", rep.Unpushed)
	}
}

// A STASH AND A TAG'S COMMIT ARE ON NO REMOTE EITHER, though no branch holds them.
func TestAStashAndATagOnlyCommitAreUnpushed(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	r.write("a.txt", "stashed\n")
	r.git("stash", "-q")

	if rep := r.report(); rep.State != Unsaved || len(rep.Unpushed) == 0 || len(rep.Uncommitted) != 0 {
		t.Fatalf("a stash answered %+v, want its commits unpushed", rep)
	}

	r.git("stash", "drop", "-q")
	r.git("checkout", "-q", "--detach")
	r.write("t.txt", "t\n")
	r.commit("tagged only")
	r.git("tag", "kept")
	r.git("checkout", "-q", "main")

	rep := r.report()
	if rep.State != Unsaved || len(rep.Unpushed) != 1 || !strings.HasSuffix(rep.Unpushed[0], " tagged only") {
		t.Fatalf("a commit only a tag holds answered %+v", rep)
	}
}

func TestARepositoryWithNoCommitYet(t *testing.T) {
	t.Parallel()

	r := newRepo(t)

	if rep := r.report(); rep.State != Saved {
		t.Fatalf("an empty repository answered %+v", rep)
	}

	r.write("first.txt", "x")

	if rep := r.report(); rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{"first.txt"}) {
		t.Fatalf("an unborn branch with a file answered %+v", rep)
	}
}

func TestARepositoryHoldingSubmodulesIsUnread(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	head := r.git("rev-parse", "HEAD")
	r.git("update-index", "--add", "--cacheinfo", "160000,"+head+",vendored")

	if rep := r.report(); rep.State != Unread || rep.Why != WhySubmodules {
		t.Fatalf("a repository with a gitlink answered %+v", rep)
	}
}

func TestWhatIsNamedIsBoundedAndCounted(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	for i := range MaxNamed + 7 {
		r.write(fmt.Sprintf("f%03d.txt", i), "x")
	}

	rep := r.report()
	if rep.State != Unsaved || len(rep.Uncommitted) != MaxNamed || rep.UncommittedMore != 7 {
		t.Fatalf("answered %d names and %d more, want %d and 7", len(rep.Uncommitted), rep.UncommittedMore, MaxNamed)
	}

	if _, err := Encode(rep); err != nil {
		t.Fatalf("a bounded report does not encode: %v", err)
	}
}

// NOTHING THE REPOSITORY CONFIGURES RUNS: its fsmonitor and its clean filter each would
// drop a marker, and the same status without the report's overrides proves the scenario
// runs both.
func TestNothingTheRepositoryConfiguresRuns(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	markers := t.TempDir()
	script := filepath.Join(t.TempDir(), "marker.sh")

	if err := forkSafeWriteFile(script, []byte("#!/bin/sh\ntouch "+markers+"/\"$1\"\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	r.write(".gitattributes", "*.txt filter=mark\n")
	r.write("a.txt", "same\n")
	r.commit("first")
	r.pushed()
	r.git("config", "filter.mark.clean", script+" filter")
	r.git("config", "core.fsmonitor", script+" fsmonitor")

	// THE SAME BYTES, A NEW TIME: git must read the file again, through its filter.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(r.dir, "a.txt"), later, later); err != nil {
		t.Fatal(err)
	}

	if rep := r.report(); rep.State != Saved {
		t.Fatalf("answered %+v", rep)
	}

	if ran := entries(t, markers); len(ran) != 0 {
		t.Fatalf("a report ran what the repository configures: %q", ran)
	}

	// THE CONTROL: without the overrides, the same status runs both.
	cmd := exec.CommandContext(t.Context(), r.bin, "status", "--porcelain")
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null"}

	// ITS STATUS SAYS NOTHING: what it ran is what the markers show.
	if err := cmd.Run(); err != nil {
		t.Logf("the control's status: %v", err)
	}

	if ran := entries(t, markers); !slices.Contains(ran, "fsmonitor") || !slices.Contains(ran, "filter") {
		t.Fatalf("the control ran %q, so the scenario proves nothing about the filter and fsmonitor", ran)
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()

	got, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range got {
		names = append(names, e.Name())
	}

	return names
}

// A GIT THAT DOES NOT ANSWER is unread at the report's bound, and its whole process group
// is ended with it.
func TestAGitThatDoesNotAnswerIsUnreadAtTheBound(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	stub := filepath.Join(t.TempDir(), "git")

	if err := forkSafeWriteFile(stub, []byte("#!/bin/sh\nsleep 60 &\necho $! > "+pidFile+"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()

	rep := (&Git{Dir: r.dir, Binary: stub}).Report(ctx)
	if rep.State != Unread || rep.Why != WhyGit {
		t.Fatalf("a git that never answered gave %+v", rep)
	}

	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the report took %s past a bound of 500ms", took)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}

	var pid int
	if _, err := fmt.Sscan(string(raw), &pid); err != nil {
		t.Fatal(err)
	}

	// THE CHILD THE STUB STARTED IS GONE TOO: its group was killed.
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("git's child %d outlived the report's bound", pid)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

type ownerInfo struct {
	fs.FileInfo
	st *syscall.Stat_t
}

func (o ownerInfo) Sys() any { return o.st }

func TestGitRunsAsTheCheckoutsOwnerAndNeverAsRoot(t *testing.T) {
	t.Parallel()

	euid := uint32(os.Geteuid())

	if _, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: 0, Gid: 7}}); ok {
		t.Fatal("a checkout root owns is read as root")
	}

	if _, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: euid + 1, Gid: 0}}); ok {
		t.Fatal("a checkout root's group owns is read with root's group")
	}

	if cred, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: euid, Gid: 7}}); euid != 0 && (!ok || cred != nil) {
		t.Fatalf("a checkout this process owns answered %+v, %v; want no switch", cred, ok)
	}

	// THROUGH Report: a checkout root owns is never read, by root or anybody else. Not
	// gitBinary, which skips as root, the one account whose switch this test proves.
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this machine")
	}

	if rep := (&Git{Dir: "/", Binary: bin}).Report(t.Context()); rep.State != Unread || rep.Why != WhyOwner {
		t.Fatalf("a checkout root owns answered %+v, want unread for its owner", rep)
	}

	other := euid + 1
	cred, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: other, Gid: 7}})

	switch {
	case euid == 0 && (!ok || cred == nil || cred.Uid != other || cred.Gid != 7 || len(cred.Groups) != 0):
		t.Fatalf("root reading another's checkout answered %+v, %v; want that owner, no other group", cred, ok)
	case euid != 0 && ok:
		t.Fatal("a process that may not switch accounts read another's checkout")
	}
}

// A PUSH THAT LANDS IN THE GUEST IS NO PUSH: a remote fetched from a network and pushed to
// a path counts for nothing, its commits unpushed though its tracking refs say they were.
func TestARemotePushedToAPathIsNoRemote(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	backup := filepath.Join(t.TempDir(), "backup.git")
	r.run(backup, "init", "-q", "--bare", "-b", "main")
	r.git("config", "remote.origin.pushurl", backup)
	r.write("a.txt", "a\n")
	r.commit("pushed into the guest")
	r.git("push", "-q", "origin", "main")

	if rep := r.report(); rep.State != Unsaved || len(rep.Unpushed) != 1 ||
		!strings.HasSuffix(rep.Unpushed[0], " pushed into the guest") {
		t.Fatalf("a commit pushed to a path answered %+v, want it unpushed", rep)
	}
}

// WHAT THE REPORT CANNOT JUDGE IS UNREAD, NEVER SAVED: configuration included from another
// file, a URL rewritten, a remote whose name could share another's tracking refs, and a
// fetch that writes into another remote's.
func TestARepositoryConfiguredBeyondJudgingIsUnread(t *testing.T) {
	t.Parallel()

	for name, configure := range map[string]func(*repo){
		"an include": func(r *repo) {
			included := filepath.Join(t.TempDir(), "included")
			if err := os.WriteFile(included, []byte("[core]\n\tautocrlf = false\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			r.git("config", "include.path", included)
		},
		"a conditional include": func(r *repo) { r.git("config", "includeIf.onbranch:main.path", "/nonexistent") },
		"a rewritten URL":       func(r *repo) { r.git("config", "url./tmp/elsewhere/.insteadOf", "https://example.invalid/") },
		"a rewritten push URL": func(r *repo) {
			r.git("config", "url./tmp/elsewhere/.pushInsteadOf", "https://example.invalid/")
		},
		// `git remote add` refuses the name, and the repository's own configuration need
		// not.
		"a remote named under another's": func(r *repo) {
			r.git("config", "remote.origin/backup.url", "/tmp/backup.git")
		},
		"a work tree configured elsewhere": func(r *repo) { r.git("config", "core.worktree", t.TempDir()) },
		"an ssh command of its own":        func(r *repo) { r.git("config", "core.sshCommand", "/tmp/ssh") },
		"a proxy of its own":               func(r *repo) { r.git("config", "core.gitProxy", "/tmp/proxy") },
		"a proxy its HTTP goes through":    func(r *repo) { r.git("config", "http.proxy", "http://127.0.0.1:3128") },
		"a proxy one remote goes through": func(r *repo) {
			r.git("config", "remote.origin.proxy", "http://127.0.0.1:3128")
		},
		"an address its HTTP resolves to": func(r *repo) {
			r.git("config", "http.curloptResolve", "example.invalid:443:127.0.0.1")
		},
		"an address one URL's HTTP resolves to": func(r *repo) {
			r.git("config", "http.https://example.invalid.curloptResolve", "example.invalid:443:127.0.0.1")
		},
		"its configuration linked elsewhere": func(r *repo) {
			config := filepath.Join(r.dir, ".git", "config")
			elsewhere := filepath.Join(t.TempDir(), "config")

			if err := os.Rename(config, elsewhere); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(elsewhere, config); err != nil {
				t.Fatal(err)
			}
		},
		"a bare repository": func(r *repo) { r.git("config", "core.bare", "true") },
		"a remote reached through a helper": func(r *repo) {
			r.git("config", "remote.origin.vcs", "testgit")
		},
		"linked worktrees": func(r *repo) {
			if err := os.MkdirAll(filepath.Join(r.dir, ".git", "worktrees", "wt"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"refs shared with another repository": func(r *repo) {
			if err := os.WriteFile(filepath.Join(r.dir, ".git", "commondir"), []byte("../elsewhere\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a fetch into another remote's refs": func(r *repo) {
			r.git("remote", "add", "backup", "/tmp/backup.git")
			r.git("config", "--replace-all", "remote.backup.fetch", "+refs/heads/*:refs/remotes/origin/*")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newRepo(t)
			r.write("a.txt", "a\n")
			r.commit("first")
			r.pushed()

			if rep := r.report(); rep.State != Saved {
				t.Fatalf("the repository before it was configured answered %+v, want saved", rep)
			}

			configure(r)

			if rep := r.report(); rep.State != Unread || rep.Why != WhyLayout {
				t.Fatalf("a repository with %s answered %+v, want unread for its layout", name, rep)
			}
		})
	}
}

// A CHANGE ON EXT4 IS A CHANGE WHATEVER THE REPOSITORY SAYS: a mode changed with fileMode
// off, and a file whose name differs only in case with ignoreCase on, are each unsaved.
func TestAChangeTheRepositoryWouldHideIsUnsaved(t *testing.T) {
	t.Parallel()

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		// before is done before the commit, change after it; want is the one name unsaved.
		before, change func(*testing.T, *repo)
		want           string
	}{
		"a mode with fileMode off": {
			change: func(t *testing.T, r *repo) {
				t.Helper()

				r.git("config", "core.fileMode", "false")

				if err := os.Chmod(filepath.Join(r.dir, "a.txt"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: "a.txt",
		},
		"a name differing in case with ignoreCase on": {
			change: func(t *testing.T, r *repo) {
				t.Helper()

				r.git("config", "core.ignoreCase", "true")
				r.write("A.TXT", "another file\n")

				// A CASE-INSENSITIVE VOLUME has written a.txt instead: ext4 never does.
				if entries, err := os.ReadDir(r.dir); err != nil || len(entries) != 3 {
					t.Skip("this volume does not tell names apart by case")
				}
			},
			want: "A.TXT",
		},
		// A SAME-SIZE EDIT WHOSE MTIME WAS PUT BACK: only its ctime shows it changed.
		"a same-size edit with trustctime off": {
			before: func(t *testing.T, r *repo) {
				t.Helper()
				setMtime(t, r, old)
			},
			change: func(t *testing.T, r *repo) {
				t.Helper()

				r.git("config", "core.trustctime", "false")
				nextSecond()
				r.write("a.txt", "b\n")
				setMtime(t, r, old)
			},
			want: "a.txt",
		},
		"a same-size edit with checkStat minimal": {
			before: func(t *testing.T, r *repo) {
				t.Helper()
				setMtime(t, r, old)
			},
			change: func(t *testing.T, r *repo) {
				t.Helper()

				r.git("config", "core.checkStat", "minimal")
				nextSecond()
				r.write("a.txt", "b\n")
				setMtime(t, r, old)
			},
			want: "a.txt",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newRepo(t)
			r.write("a.txt", "a\n")

			if tc.before != nil {
				tc.before(t, r)
			}

			r.commit("first")
			r.pushed()

			tc.change(t, r)

			if rep := r.report(); rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{tc.want}) {
				t.Fatalf("%s answered %+v, want %s unsaved", name, rep, tc.want)
			}
		})
	}
}

// nextSecond waits for the clock's next whole second: git compares a file's ctime to the
// second, so an edit in the second its commit was made would not show in it.
func nextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 50*time.Millisecond)))
}

// setMtime sets a.txt's modification time in r to at.
func setMtime(t *testing.T, r *repo, at time.Time) {
	t.Helper()

	if err := os.Chtimes(filepath.Join(r.dir, "a.txt"), at, at); err != nil {
		t.Fatal(err)
	}
}

// THE OWNER'S OWN CONFIGURATION IS READ TOO, as every git they run reads it: a rewrite or a
// push URL there sends a push somewhere the repository's URL does not say.
func TestTheOwnersConfigurationIsJudgedToo(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"a push rewritten to a path": "[url \"/tmp/mirror/\"]\n\tpushInsteadOf = https://example.invalid/\n",
		"a push URL for its remote":  "[remote \"origin\"]\n\tpushurl = /tmp/mirror.git\n",
		"an include":                 "[include]\n\tpath = /tmp/elsewhere\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newRepo(t)
			r.write("a.txt", "a\n")
			r.commit("first")
			r.pushed()

			global := filepath.Join(t.TempDir(), ".gitconfig")
			g := &Git{Dir: r.dir, Binary: r.bin, OwnerConfigs: []string{global, filepath.Join(t.TempDir(), "absent")}}

			if rep := g.Report(t.Context()); rep.State != Saved {
				t.Fatalf("with no owner's configuration, answered %+v, want saved", rep)
			}

			if err := os.WriteFile(global, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}

			rep := g.Report(t.Context())
			if rep.State == Saved {
				t.Fatalf("an owner's configuration with %s answered %+v, want not saved", name, rep)
			}
		})
	}

	if files, err := defaultOwnerConfigFiles(uint32(os.Geteuid())); err != nil || len(files) != 3 ||
		files[0] != "/etc/gitconfig" {
		t.Fatalf("the owner's configuration files are %q, %v; want the system's and the owner's two", files, err)
	}

	// AN ACCOUNT WITH NO HOME TO FIND is no configuration judged, never one with none.
	if files, err := defaultOwnerConfigFiles(4294967294 - 7); !errors.Is(err, errLayout) {
		t.Fatalf("an account that does not exist answered %q, %v; want could-not-tell", files, err)
	}
}

// REMOTES NAMED IN FILES OF THEIR OWN (.git/remotes, .git/branches) cannot be judged.
func TestRemotesNamedInFilesOfTheirOwnAreUnread(t *testing.T) {
	t.Parallel()

	for _, legacy := range []string{"remotes", "branches"} {
		t.Run(legacy, func(t *testing.T) {
			t.Parallel()

			r := newRepo(t)
			r.write("a.txt", "a\n")
			r.commit("first")
			r.pushed()

			dir := filepath.Join(r.dir, ".git", legacy)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}

			if rep := r.report(); rep.State != Saved {
				t.Fatalf("an empty .git/%s answered %+v, want saved", legacy, rep)
			}

			if err := os.WriteFile(filepath.Join(dir, "backup"), []byte("URL: /tmp/backup.git\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			if rep := r.report(); rep.State != Unread || rep.Why != WhyLayout {
				t.Fatalf("a remote in .git/%s answered %+v, want unread for its layout", legacy, rep)
			}
		})
	}
}

// EVERY URL A REMOTE IS FETCHED FROM AND PUSHED TO must reach a network, in whatever order
// they are named; one that is a path makes it no remote.
func TestEveryURLOfARemoteMustReachANetwork(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		urls, pushURLs []string
		network        bool
	}{
		"all network":           {urls: []string{"https://a.invalid/x.git", "ssh://b.invalid/x"}, network: true},
		"a path after":          {urls: []string{"https://a.invalid/x.git", "/tmp/x.git"}},
		"a path before":         {urls: []string{"/tmp/x.git", "https://a.invalid/x.git"}},
		"a push path after":     {urls: []string{"https://a.invalid/x.git"}, pushURLs: []string{"https://a.invalid/x.git", "/tmp/x.git"}},
		"a push path before":    {urls: []string{"https://a.invalid/x.git"}, pushURLs: []string{"/tmp/x.git", "https://a.invalid/x.git"}},
		"all network push URLs": {urls: []string{"https://a.invalid/x.git"}, pushURLs: []string{"ssh://b.invalid/x"}, network: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newRepo(t)
			r.git("config", "--unset-all", "remote.origin.url")

			for _, u := range tc.urls {
				r.git("config", "--add", "remote.origin.url", u)
			}

			for _, u := range tc.pushURLs {
				r.git("config", "--add", "remote.origin.pushurl", u)
			}

			r.write("a.txt", "a\n")
			r.commit("first")
			r.pushed()

			if rep := r.report(); (rep.State == Saved) != tc.network {
				t.Fatalf("answered %+v, want saved %v", rep, tc.network)
			}
		})
	}
}

// A FIFO WHERE A REMOTES DIRECTORY GOES is read as what it is, never waited on: the report
// answers, unread.
func TestAFIFOWhereARemotesDirectoryGoesIsNeverWaitedOn(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	if err := syscall.Mkfifo(filepath.Join(r.dir, ".git", "remotes"), 0o644); err != nil {
		t.Fatal(err)
	}

	if rep := r.report(); rep.State != Unread || rep.Why != WhyLayout {
		t.Fatalf("a FIFO at .git/remotes answered %+v, want unread for its layout", rep)
	}
}

// AN OWNER WHOSE ACCOUNT CANNOT BE FOUND is read as no configuration judged, through the
// report itself. Not parallel: it replaces the package's lookup, which every parallel test
// reads only once this one is done.
func TestAnOwnerWhoseAccountCannotBeFoundIsUnread(t *testing.T) {
	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	was := ownerConfigFiles
	ownerConfigFiles = func(uint32) ([]string, error) { return nil, errLayout }

	t.Cleanup(func() { ownerConfigFiles = was })

	if rep := r.report(); rep.State != Unread || rep.Why != WhyLayout {
		t.Fatalf("an owner whose account cannot be found answered %+v, want unread", rep)
	}
}

// A SUBMODULE'S REPOSITORY KEPT AFTER IT LEFT THE INDEX holds commits nothing here reads.
func TestASubmodulesKeptRepositoryIsUnread(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	if err := os.MkdirAll(filepath.Join(r.dir, ".git", "modules", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}

	if rep := r.report(); rep.State != Unread || rep.Why != WhySubmodules {
		t.Fatalf("a repository keeping a submodule's answered %+v, want unread", rep)
	}
}

// A NAME THE GUEST'S HOSTS FILE MAPS TO ITSELF is the guest, spelled with or without its
// trailing dot on either side. Not parallel: it replaces the hosts file every parallel test
// reads only once it is done.
func TestANameTheHostsFileMapsToTheGuestIsNoRemote(t *testing.T) {
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n127.0.1.1 mirror.example. backup # a comment\n"+
		"203.0.113.9 elsewhere.example\nnot-an-address unreadable.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	was := hostsFile
	hostsFile = hosts

	t.Cleanup(func() { hostsFile = was })

	for url, network := range map[string]bool{
		"https://mirror.example/x.git": false, "https://mirror.example./x.git": false, "git@backup:x.git": false,
		"https://elsewhere.example/x.git": true, "https://unreadable.example/x.git": false,
	} {
		if got := networkURL(url); got != network {
			t.Errorf("networkURL(%q) = %v, want %v", url, got, network)
		}
	}
}
