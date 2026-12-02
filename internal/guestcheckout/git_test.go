package guestcheckout

import (
	"context"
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

	return bin
}

// repo is a checkout a test makes with the real git, and the bare remote it pushes to.
type repo struct {
	t      *testing.T
	bin    string
	dir    string
	remote string
}

func newRepo(t *testing.T) *repo {
	t.Helper()

	r := &repo{t: t, bin: gitBinary(t), dir: t.TempDir(), remote: filepath.Join(t.TempDir(), "remote.git")}
	r.git("init", "-q", "-b", "main")
	r.run(r.remote, "init", "-q", "--bare", "-b", "main")
	r.git("remote", "add", "origin", r.remote)

	return r
}

func (r *repo) git(args ...string) string { return r.run(r.dir, args...) }

func (r *repo) run(dir string, args ...string) string {
	r.t.Helper()

	if dir != r.dir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			r.t.Fatal(err)
		}
	}

	cmd := exec.Command(r.bin, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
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
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}

	g := &Git{Dir: dir, Binary: gitBinary(t)}

	if rep := g.Report(t.Context()); rep.State != Saved {
		t.Fatalf("a checkout holding only lost+found answered %+v, want saved", rep)
	}

	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, "clone"), 0o755); err != nil {
		t.Fatal(err)
	}

	rep := g.Report(t.Context())
	if rep.State != Unsaved || !slices.Equal(rep.Uncommitted, []string{"clone/", "notes.txt"}) {
		t.Fatalf("a checkout holding files and no repository answered %+v", rep)
	}
}

func TestARepositoryWhoseWorkIsOnItsRemoteIsSaved(t *testing.T) {
	t.Parallel()

	r := newRepo(t)
	r.write(".gitignore", "build/\n")
	r.write("a.txt", "a\n")
	r.commit("first")
	r.git("push", "-q", "origin", "main")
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
	r.git("push", "-q", "origin", "main")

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
	r.git("push", "-q", "origin", "main")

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
	r.git("push", "-q", "origin", "main")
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
	cmd := exec.Command(r.bin, "status", "--porcelain")
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null"}
	_ = cmd.Run()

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

	if _, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: 0}}); ok {
		t.Fatal("a checkout root owns is read as root")
	}

	if cred, ok := ownerOf(ownerInfo{st: &syscall.Stat_t{Uid: euid}}); euid != 0 && (!ok || cred != nil) {
		t.Fatalf("a checkout this process owns answered %+v, %v; want no switch", cred, ok)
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
