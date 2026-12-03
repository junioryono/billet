package guestclone

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sourceView is a checkout as a source workspace's owner leaves it, the view a fork copies
// from: commits on main tracking origin and pushing to it, a change not committed, a file
// not tracked, a link out of the checkout, a FIFO, and a setuid file.
func sourceView(t *testing.T) (dir, head string) {
	t.Helper()

	dir = filepath.Join(t.TempDir(), "view")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	gitIn(t, dir, "remote", "add", "origin", "https://github.com/acme/api.git")
	gitIn(t, dir, "config", "branch.main.remote", "origin")
	gitIn(t, dir, "config", "branch.main.merge", "refs/heads/main")
	gitIn(t, dir, "config", "branch.main.pushRemote", "origin")
	gitIn(t, dir, "config", "remote.origin.push", "HEAD:refs/heads/main")
	gitIn(t, dir, "config", "remote.pushDefault", "origin")
	gitIn(t, dir, "config", "remote.origin.mirror", "true")
	gitIn(t, dir, "config", "push.default", "matching")

	write := func(name, body string, mode os.FileMode) {
		t.Helper()

		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := forkSafeWriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	write("README.md", "committed\n", 0o644)
	write("src/main.go", "package main\n", 0o644)
	// A WORKTREE'S OWN LOCK FILES, which only the repository's directory leaves out.
	write("Cargo.lock", "# the owner's\n", 0o644)
	write("web/yarn.lock", "# the owner's too\n", 0o644)
	write("bin/run", "#!/bin/sh\n", 0o755)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "first")

	head = gitIn(t, dir, "rev-parse", "HEAD")

	// WHAT NO COMMIT HOLDS, which a fork exists to carry.
	write("README.md", "changed, not committed\n", 0o644)
	write("src/main.go", "package main // staged\n", 0o644)
	gitIn(t, dir, "add", "src/main.go")
	write("src/main.go", "package main // staged, then changed\n", 0o644)
	write("notes/untracked.txt", "not tracked\n", 0o600)
	write("bin/setuid", "x\n", 0o755|os.ModeSetuid)

	if err := os.Symlink("/etc", filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}

	return dir, head
}

func gitOptions() Options { return Options{Git: gitPath(), Bound: time.Minute} }

// gitPath is the git the tests run, found on PATH as the test's git is.
func gitPath() string {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if path := filepath.Join(dir, "git"); isExecutable(path) {
			return path
		}
	}

	return "/usr/bin/git"
}

func isExecutable(path string) bool {
	st, err := os.Stat(path)

	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// gitConfig reads one key of dir's own configuration as the test, "" when it holds none.
func gitConfig(t *testing.T, dir, key string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "-c", "safe.directory=*", "config", "--local", "--get-all", key)
	cmd.Dir = dir
	cmd.Env = append(gitEnviron(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+dir)

	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

func TestAForkCopiesTheViewWholeAndLeavesItOnItsOwnBranch(t *testing.T) {
	t.Parallel()

	view, head := sourceView(t)
	dir := checkout(t)

	out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions())
	if out.State != Cloned || out.Commit != head {
		t.Fatalf("a fork answered %+v, want copied at %s", out, head)
	}

	if got := readGit(t, dir, "symbolic-ref", "HEAD"); got != "refs/heads/billet/fork" {
		t.Errorf("the copy's HEAD is %s, want its own branch", got)
	}

	if got := readGit(t, dir, "rev-parse", "refs/heads/billet/fork", "refs/heads/main"); got != head+"\n"+head {
		t.Errorf("the branch and the source's are at %q, want both at the copied commit", got)
	}

	for name, want := range map[string]string{
		"README.md": "changed, not committed\n", "notes/untracked.txt": "not tracked\n",
		"Cargo.lock": "# the owner's\n", "web/yarn.lock": "# the owner's too\n",
		"src/main.go": "package main // staged, then changed\n",
	} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s in the copy holds %q, %v, want %q", name, got, err, want)
		}
	}

	if target, err := os.Readlink(filepath.Join(dir, "escape")); err != nil || target != "/etc" {
		t.Errorf("the link was copied as %q, %v, want its text and nothing it names", target, err)
	}

	if _, err := os.Lstat(filepath.Join(dir, "pipe")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a FIFO was copied: %v", err)
	}

	for name, want := range map[string]os.FileMode{"bin/run": 0o755, "bin/setuid": 0o755, "notes/untracked.txt": 0o600} {
		st, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || st.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid) != want {
			t.Errorf("%s in the copy has mode %v, %v, want %v and never setuid", name, st.Mode(), err, want)
		}
	}

	// THE INDEX IS THE SOURCE'S, apart from HEAD and the worktree both.
	if got := readGit(t, dir, "show", ":src/main.go"); got != "package main // staged" {
		t.Errorf("the copy's index holds %q for src/main.go, want what the source staged", got)
	}

	if got := readGit(t, dir, "show", "HEAD:src/main.go"); got != "package main" {
		t.Errorf("the copy's HEAD holds %q for src/main.go, want what was committed", got)
	}

	// NOTHING THE SOURCE PUSHED TO IS AIMED AT.
	for _, key := range []string{"remote.origin.push", "branch.main.pushRemote", "branch.main.remote",
		"branch.main.merge", "remote.pushDefault", "branch.billet/fork.remote", "branch.billet/fork.merge",
		"remote.origin.mirror", "push.default"} {
		if got := gitConfig(t, dir, key); got != "" {
			t.Errorf("the copy's %s is %q, want none", key, got)
		}
	}

	if got := gitConfig(t, dir, "remote.origin.url"); got != "https://github.com/acme/api.git" {
		t.Errorf("the copy's origin is %q, want the source's", got)
	}

	if _, err := os.Lstat(filepath.Join(dir, stagingName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the staging directory was left: %v", err)
	}

	// THE VIEW IS UNTOUCHED.
	if got := gitIn(t, view, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("the view's HEAD became %s", got)
	}
}

// NOTHING THE SOURCE'S REPOSITORY CONFIGURES TO RUN RUNS IN A FORK: its hooks (one for
// every ref the fork's branch moves) and its fsmonitor are copied as its owner's files, and
// the fork answers copied without either having run.
func TestAForkRunsNoHookOrMonitorItsSourceConfigures(t *testing.T) {
	t.Parallel()

	view, head := sourceView(t)
	dir := checkout(t)
	marks := t.TempDir()

	script := func(name string) string {
		return "#!/bin/sh\ntouch '" + filepath.Join(marks, name) + "'\nexit 0\n"
	}

	for _, hook := range []string{"reference-transaction", "post-checkout", "pre-push", "post-index-change"} {
		if err := forkSafeWriteFile(filepath.Join(view, ".git", "hooks", hook), []byte(script(hook)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	monitor := filepath.Join(t.TempDir(), "fsmonitor")
	if err := forkSafeWriteFile(monitor, []byte(script("fsmonitor")), 0o755); err != nil {
		t.Fatal(err)
	}

	gitIn(t, view, "config", "core.fsmonitor", monitor)

	// THE SPOILS ARE LIVE: git run in the view as anyone would run it runs them.
	gitIn(t, view, "update-ref", "refs/heads/probe", "HEAD")
	gitIn(t, view, "update-ref", "-d", "refs/heads/probe")

	if _, err := os.Stat(filepath.Join(marks, "reference-transaction")); err != nil {
		t.Fatalf("the view's hook did not run where git runs it, so this proves nothing: %v", err)
	}

	if err := os.RemoveAll(marks); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(marks, 0o755); err != nil {
		t.Fatal(err)
	}

	out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions())
	if out.State != Cloned || out.Commit != head {
		t.Fatalf("a fork of a repository with hooks answered %+v, want copied at %s", out, head)
	}

	if ran, err := os.ReadDir(marks); err != nil || len(ran) != 0 {
		t.Errorf("the fork ran what its source configures: %v, %v", ran, err)
	}
}

// A REPOSITORY AS GIT LEAVES ONE IN USE IS FORKED: a stash, packed refs, a reflog, a linked
// worktree elsewhere and a branch's rebase stopped part way, none of which the fork's
// refusals may take for a view it cannot be made from.
func TestARepositoryAsGitLeavesOneInUseIsForked(t *testing.T) {
	t.Parallel()

	view, _ := sourceView(t)

	gitIn(t, view, "stash", "push", "--quiet", "--include-untracked", "-m", "kept aside")
	gitIn(t, view, "worktree", "add", "--quiet", "-b", "elsewhere", filepath.Join(t.TempDir(), "elsewhere"))
	gitIn(t, view, "pack-refs", "--all")
	gitIn(t, view, "checkout", "--quiet", "-b", "topic")

	if err := forkSafeWriteFile(filepath.Join(view, "README.md"), []byte("topic\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gitIn(t, view, "commit", "--quiet", "-am", "on topic")
	gitIn(t, view, "checkout", "--quiet", "main")

	if err := forkSafeWriteFile(filepath.Join(view, "README.md"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gitIn(t, view, "commit", "--quiet", "-am", "on main")
	gitIn(t, view, "checkout", "--quiet", "topic")

	// A REBASE THAT STOPS AT ITS CONFLICT, left as it stopped.
	rebase := exec.CommandContext(t.Context(), "git", "-c", "safe.directory=*", "rebase", "--quiet", "main")
	rebase.Dir = view
	rebase.Env = append(gitEnviron(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+view)

	if err := rebase.Run(); err == nil {
		t.Fatal("the rebase did not stop at its conflict, so this proves nothing of one in progress")
	}

	if _, err := os.Stat(filepath.Join(view, ".git", "REBASE_HEAD")); err != nil {
		t.Fatalf("the rebase did not stop part way, so this proves nothing of one in progress: %v", err)
	}

	// WHAT ANOTHER GIT LEFT AT THE VIEW'S MOMENT: its locks, held by no process in the fork,
	// a hook that is a link, which git is never let run, and the empty directory of
	// remotes an old init makes.
	locks := []string{"config.lock", "HEAD.lock", "index.lock", "refs/heads/main.lock"}
	for _, lock := range locks {
		if err := os.WriteFile(filepath.Join(view, ".git", lock), []byte("half written\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("../../bin/run", filepath.Join(view, ".git", "hooks", "pre-commit")); err != nil {
		t.Fatal(err)
	}

	// A HOOK'S OWN LOCK FILE, which is the owner's and no git's.
	if err := os.WriteFile(filepath.Join(view, ".git", "hooks", "Gemfile.lock"), []byte("hooks' gems\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(view, ".git", "branches"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A CONFIGURATION LONGER THAN ANY ANSWER GIT IS READ FOR: a branch tracked for each of
	// three thousand.
	var tracked strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&tracked, "[branch \"old-%d\"]\n\tremote = origin\n\tmerge = refs/heads/old-%d\n", i, i)
	}

	config, err := os.OpenFile(filepath.Join(view, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := config.WriteString(tracked.String()); err != nil {
		t.Fatal(err)
	}

	if err := config.Close(); err != nil {
		t.Fatal(err)
	}

	head := gitIn(t, view, "rev-parse", "HEAD")
	dir := checkout(t)

	out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions())
	if out.State != Cloned || out.Commit != head {
		t.Fatalf("a repository in use answered %+v, want copied at %s", out, head)
	}

	if got := readGit(t, dir, "stash", "list"); !strings.Contains(got, "kept aside") {
		t.Errorf("the copy's stash is %q, want the source's", got)
	}

	if _, err := os.Stat(filepath.Join(dir, ".git", "REBASE_HEAD")); err != nil {
		t.Errorf("the copy lost the rebase in progress: %v", err)
	}

	for _, lock := range locks {
		if _, err := os.Lstat(filepath.Join(dir, ".git", lock)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the copy carried %s: %v", lock, err)
		}
	}

	if got, err := os.ReadFile(filepath.Join(dir, ".git", "hooks", "Gemfile.lock")); err != nil || string(got) != "hooks' gems\n" {
		t.Errorf("the hooks' own lock file was copied as %q, %v", got, err)
	}

	if target, err := os.Readlink(filepath.Join(dir, ".git", "hooks", "pre-commit")); err != nil || target != "../../bin/run" {
		t.Errorf("the hook that is a link was copied as %q, %v, want its text", target, err)
	}
}

// A CHECKOUT ALREADY COPIED IS ANSWERED WITHOUT COPYING AGAIN, since its owner may have
// worked in it since.
func TestACheckoutAlreadyForkedIsAnsweredWithoutCopyingAgain(t *testing.T) {
	t.Parallel()

	view, head := sourceView(t)
	dir := checkout(t)

	if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Cloned {
		t.Fatalf("the first fork answered %+v", out)
	}

	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("the owner's since\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Cloned ||
		out.Commit != head {
		t.Fatalf("a fork asked again answered %+v, want copied at %s", out, head)
	}

	if got, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || string(got) != "the owner's since\n" {
		t.Errorf("a fork asked again copied over its owner's work: %q, %v", got, err)
	}

	// ANOTHER BRANCH'S COPY IS NOT THIS FORK'S.
	if out := Fork(t.Context(), ForkRequest{Branch: "billet/other"}, view, dir, gitOptions()); out.State != Refused ||
		out.Reason != NotEmpty {
		t.Errorf("a fork onto a checkout copied for another branch answered %+v, want not empty", out)
	}
}

// A VIEW A FORK CANNOT BE MADE FROM IS REFUSED FOR WHY, AND THE CHECKOUT LEFT EMPTY.
func TestAViewAForkCannotBeMadeFromIsRefusedAndLeavesNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		spoil  func(t *testing.T, view string)
		branch string
		want   Reason
	}{
		"no repository": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.RemoveAll(filepath.Join(view, ".git")); err != nil {
				t.Fatal(err)
			}
		}, want: ViewNoRepository},
		"a .git file naming a repository elsewhere": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.RemoveAll(filepath.Join(view, ".git")); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(view, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"objects borrowed from another repository": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(view, ".git", "objects", "info", "alternates"),
				[]byte("/elsewhere/objects\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"objects missing": {spoil: func(t *testing.T, view string) {
			t.Helper()

			tree := gitIn(t, view, "rev-parse", "HEAD^{tree}")
			if err := os.Remove(filepath.Join(view, ".git", "objects", tree[:2], tree[2:])); err != nil {
				t.Fatal(err)
			}
		}, want: ViewIncomplete},
		"a tree deeper than a copy goes": {spoil: func(t *testing.T, view string) {
			t.Helper()

			deep := filepath.Join(view, "deep")
			for range maxForkDepth + 1 {
				deep = filepath.Join(deep, "d")
			}

			if err := os.MkdirAll(deep, 0o755); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"a branch the source already has": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "branch", "billet/fork")
		}, want: Failed},
		// AN UNBORN HEAD NEVER POINTS THE FORK AT A BRANCH THE SOURCE ALREADY HAD.
		"an unborn HEAD beside a branch the source already has": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "branch", "billet/fork")
			gitIn(t, view, "symbolic-ref", "HEAD", "refs/heads/not-yet")
		}, want: Failed},
		// A PARTIAL CLONE'S MISSING OBJECTS ARE PROMISED, WHICH fsck WOULD ACCEPT.
		"a repository that promises objects": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "remote.origin.promisor", "true")
		}, want: ViewIncomplete},
		// A FILTER IS A PROMISE TOO.
		"a repository cloned with a filter": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "remote.origin.partialCloneFilter", "blob:none")
		}, want: ViewIncomplete},
		// THE NEW BRANCH'S OWN UPSTREAM, which a plain push would follow to where the source's
		// went.
		"an upstream the new branch already has": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "branch.billet/fork.remote", "origin")
			gitIn(t, view, "config", "branch.billet/fork.merge", "refs/heads/main")
		}, want: Failed},
		// AN INCLUDE OF ANY KIND may name what holds a push setting once published.
		"an include of any kind": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "include.path", "/work/acme/web/.git/pushes")
		}, want: ViewUnsafe},
		// AN INCLUDE THAT DEPENDS ON WHERE THE REPOSITORY IS may hold a push setting once it is
		// published and not now.
		"an include that depends on where it is": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "includeIf.gitdir:/work/.path", "pushes")
		}, want: ViewUnsafe},
		// A PUSH SETTING IN AN INCLUDED FILE IS ONE AN UNSET DOES NOT REACH.
		"push settings in an included file": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(view, ".git", "pushes"),
				[]byte("[remote \"origin\"]\n\tpush = HEAD:refs/heads/main\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			gitIn(t, view, "config", "include.path", "pushes")
		}, want: ViewUnsafe},
		// A COPY WHOSE .git IS NO REPOSITORY, beside a root that looks like a bare one, is
		// never read as that one: every git a fork runs is pinned to the .git it publishes.
		"a root that looks like a bare repository beside a .git that is none": {spoil: func(t *testing.T,
			view string,
		) {
			t.Helper()

			gitIn(t, view, "clone", "--quiet", "--bare", ".git", "bare")

			for _, name := range []string{"HEAD", "objects", "refs", "config"} {
				if err := os.Rename(filepath.Join(view, "bare", name), filepath.Join(view, name)); err != nil {
					t.Fatal(err)
				}
			}

			if err := os.Remove(filepath.Join(view, ".git", "HEAD")); err != nil {
				t.Fatal(err)
			}
		}, want: ViewIncomplete},
		// ONLY A DIRECTORY OF A RESERVED NAME IS LEFT OUT.
		"a reflog that is a link out of the repository": {spoil: func(t *testing.T, view string) {
			t.Helper()

			// GIT APPENDS TO A REFLOG BY ITS PATHNAME, so one that is a link would have the
			// fork's branch write wherever it leads.
			outside := filepath.Join(t.TempDir(), "owners-file")
			if err := os.WriteFile(outside, []byte("the owner's\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			logs := filepath.Join(view, ".git", "logs", "refs", "heads")
			if err := os.MkdirAll(logs, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(outside, filepath.Join(logs, "billet")); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"a staging directory that holds something": {spoil: func(t *testing.T, view string) {
			t.Helper()

			// TWO ENTRIES, past the one a look for any reads.
			for _, name := range []string{"work", "more"} {
				if err := os.MkdirAll(filepath.Join(view, stagingName, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}, want: ViewUnsafe},
		"a remote defined the old way": {spoil: func(t *testing.T, view string) {
			t.Helper()

			remotes := filepath.Join(view, ".git", "remotes")
			if err := os.MkdirAll(remotes, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(remotes, "upstream"),
				[]byte("URL: https://github.com/acme/api.git\nPush: refs/heads/main:refs/heads/main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"a link in the repository's own directory": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.Symlink("/etc/passwd", filepath.Join(view, ".git", "info", "exclude-elsewhere")); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"a remote defined the old way, in branches": {spoil: func(t *testing.T, view string) {
			t.Helper()

			branches := filepath.Join(view, ".git", "branches")
			if err := os.MkdirAll(branches, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(branches, "upstream"), []byte("https://github.com/acme/api.git#main\n"),
				0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"an include in a worktree's configuration": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "extensions.worktreeConfig", "true")
			gitIn(t, view, "config", "--worktree", "include.path", "/work/acme/web/.git/pushes")
		}, want: ViewUnsafe},
		"a hook configured by name": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "hook.probe.command", "touch "+filepath.Join(t.TempDir(), "ran"))
			gitIn(t, view, "config", "hook.probe.event", "reference-transaction")
		}, want: ViewUnsafe},
		"a skip list fsck would read by its path": {spoil: func(t *testing.T, view string) {
			t.Helper()

			gitIn(t, view, "config", "fsck.skipList", "/work/acme/web/.git/skip")
		}, want: ViewUnsafe},
		"a lost+found that holds something": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.Mkdir(filepath.Join(view, lostFound), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(view, lostFound, "#12"), []byte("recovered\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
		"a lost+found that is no directory": {spoil: func(t *testing.T, view string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(view, lostFound), []byte("the owner's\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ViewUnsafe},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			view, _ := sourceView(t)
			c.spoil(t, view)

			dir := checkout(t)

			if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Refused ||
				out.Reason != c.want {
				t.Fatalf("answered %+v, want refused for %s", out, c.want)
			}

			if names, err := os.ReadDir(dir); err != nil || len(names) != 0 {
				t.Fatalf("the refused fork left %v, %v in the checkout", names, err)
			}
		})
	}
}

// A VIEW THAT IS NOT THERE IS UNREADABLE, and a checkout holding anything is not copied into.
func TestAForkNeedsAViewAndAnEmptyCheckout(t *testing.T) {
	t.Parallel()

	view, _ := sourceView(t)

	if out := Fork(t.Context(), ForkRequest{Branch: "b"}, filepath.Join(t.TempDir(), "absent"), checkout(t),
		gitOptions()); out.State != Refused || out.Reason != ViewUnreadable {
		t.Errorf("a fork of no view answered %+v, want unreadable", out)
	}

	dir := checkout(t)
	if err := os.WriteFile(filepath.Join(dir, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if out := Fork(t.Context(), ForkRequest{Branch: "b"}, view, dir, gitOptions()); out.State != Refused ||
		out.Reason != NotEmpty {
		t.Errorf("a fork into a checkout holding a file answered %+v, want not empty", out)
	}
}

// A DEVICE FILE REFUSES THE VIEW: only root can make one, so only root can test it.
func TestADeviceFileRefusesTheView(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("making a device file needs root")
	}

	view, _ := sourceView(t)

	if err := unix.Mknod(filepath.Join(view, "null"), syscall.S_IFCHR|0o666, int(unix.Mkdev(1, 3))); err != nil {
		t.Fatal(err)
	}

	dir := checkout(t)
	if err := os.Chown(dir, 1000, 1000); err != nil {
		t.Fatal(err)
	}

	if out := Fork(t.Context(), ForkRequest{Branch: "b"}, view, dir, gitOptions()); out.State != Refused ||
		out.Reason != ViewUnsafe {
		t.Fatalf("a view holding a device file answered %+v, want unsafe", out)
	}
}

func TestAForkRequestIsReadStrictly(t *testing.T) {
	t.Parallel()

	if r, err := ParseForkRequest([]byte(`{"branch":"billet/fork"}`)); err != nil || r.Branch != "billet/fork" {
		t.Fatalf("a fork's request read as %+v, %v", r, err)
	}

	for _, raw := range []string{
		`{}`, `{"branch":null}`, `{"branch":"a","branch":"b"}`, `{"Branch":"a"}`, `{"branch":"a","ref":"b"}`,
		`{"branch":"a"} {}`, `{"branch":""}`, `{"branch":"HEAD"}`, `{"branch":"refs/heads/a"}`,
		`{"branch":"-a"}`, `{"branch":"a..b"}`, `{"branch":"` + strings.Repeat("a", 40) + `"}`,
	} {
		if r, err := ParseForkRequest([]byte(raw)); err == nil {
			t.Errorf("%s read as %+v, want it refused", raw, r)
		}
	}

	if encoded, err := (ForkRequest{Branch: "a&b"}).Encode(); err != nil || encoded != `{"branch":"a&b"}` {
		t.Errorf("a fork's request encoded as %q, %v", encoded, err)
	}
}

// A VIEW'S ROOT HOLDS ITS FILESYSTEM'S lost+found, AND MAY HOLD AN EARLIER CLONE'S STAGING:
// neither is the checkout's, and neither is copied.
func TestAViewsRootHoldsNothingOfItsFilesystemsOrBillets(t *testing.T) {
	t.Parallel()

	view, head := sourceView(t)

	for _, name := range []string{lostFound, stagingName} {
		if err := os.Mkdir(filepath.Join(view, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	dir := checkout(t)

	if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Cloned ||
		out.Commit != head {
		t.Fatalf("a fork of a view holding lost+found and a staging directory answered %+v", out)
	}

	if _, err := os.Lstat(filepath.Join(dir, lostFound)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the view's lost+found was copied: %v", err)
	}
}

// forkOwner is the account a root-run test gives its checkout to.
const forkOwner = 1000

// AS ROOT, AS THE GUEST RUNS IT, A FORK GIVES EVERY FILE, DIRECTORY AND LINK OF ITS COPY TO
// THE CHECKOUT'S OWNER, SHARES NO INODE WITH THE VIEW, AND LEAVES THE VIEW AS IT WAS: the
// view's own files are root's here, as a source's sudo would leave them.
func TestAForkAsRootGivesEveryEntryTheCheckoutsOwner(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("giving the copy to another account needs root")
	}

	// TRAVERSABLE BY THE OWNER, whose git runs in the checkout: the test's directory and the
	// one the test package made it in.
	base := t.TempDir()

	for _, dir := range []string{filepath.Dir(base), base} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	view, head := sourceView(t)

	dir := filepath.Join(base, "checkout")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chown(dir, forkOwner, forkOwner); err != nil {
		t.Fatal(err)
	}

	before := map[string]unix.Stat_t{}

	for _, name := range []string{"README.md", "src", "escape", "bin/setuid"} {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(view, name), &st); err != nil {
			t.Fatal(err)
		}

		before[name] = st
	}

	if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Cloned ||
		out.Commit != head {
		t.Fatalf("a fork as root answered %+v, want copied at %s", out, head)
	}

	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}

		if st.Uid != forkOwner || st.Gid != forkOwner {
			t.Errorf("%s is %d:%d, want the checkout's owner's", path, st.Uid, st.Gid)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for name, was := range before {
		var copied, now unix.Stat_t
		if err := unix.Lstat(filepath.Join(dir, name), &copied); err != nil {
			t.Fatal(err)
		}

		if err := unix.Lstat(filepath.Join(view, name), &now); err != nil {
			t.Fatal(err)
		}

		if copied.Ino == was.Ino && copied.Dev == was.Dev {
			t.Errorf("%s shares the view's inode", name)
		}

		if now.Uid != was.Uid || now.Mode != was.Mode || now.Ino != was.Ino {
			t.Errorf("the view's %s changed: %d %o %d, was %d %o %d", name, now.Uid, now.Mode, now.Ino, was.Uid,
				was.Mode, was.Ino)
		}
	}
}

// A PROMISOR TURNED OFF IS NO PROMISE, AS GIT READS A BOOLEAN: a fork of a repository whose
// remote's promisor is false, explicitly or by an empty value, is made; one set true, or
// left without a value, which git reads as true, is refused.
func TestAPromisorIsReadAsGitReadsItsBoolean(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]Reason{"false": "", "": "", "true": ViewIncomplete, "yes": ViewIncomplete} {
		view, _ := sourceView(t)

		cfg := filepath.Join(view, ".git", "config")

		f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := fmt.Fprintf(f, "[remote \"origin\"]\n\tpromisor = %s\n", value); err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, checkout(t), gitOptions())

		switch {
		case want == "" && out.State != Cloned:
			t.Errorf("a promisor of %q answered %+v, want the fork made", value, out)
		case want != "" && (out.State != Refused || out.Reason != want):
			t.Errorf("a promisor of %q answered %+v, want refused for %s", value, out, want)
		}
	}
}

// A WORKTREE CONFIGURATION THAT IS NO REGULAR FILE refuses the view: a link may name what is
// read only once the copy is published, and a FIFO would be left out of the copy unseen.
func TestAWorktreeConfigurationThatIsALinkRefusesTheView(t *testing.T) {
	t.Parallel()

	for name, make := range map[string]func(path string) error{
		"a link": func(path string) error { return os.Symlink("../../pushes", path) },
		"a FIFO": func(path string) error { return unix.Mkfifo(path, 0o600) },
	} {
		view, _ := sourceView(t)

		if err := make(filepath.Join(view, ".git", "config.worktree")); err != nil {
			t.Fatal(err)
		}

		dir := ownedCheckout(t)

		if out := Fork(t.Context(), ForkRequest{Branch: "billet/fork"}, view, dir, gitOptions()); out.State != Refused ||
			out.Reason != ViewUnsafe {
			t.Errorf("a view whose worktree configuration is %s answered %+v, want unsafe", name, out)
		}

		if names, err := os.ReadDir(dir); err != nil || len(names) != 0 {
			t.Errorf("a view whose worktree configuration is %s left %v, %v", name, names, err)
		}
	}
}

// ownedCheckout is checkout, given an owner who is not root when the test runs as root, as a
// workspace's checkout always has.
func ownedCheckout(t *testing.T) string {
	t.Helper()

	dir := checkout(t)

	if os.Geteuid() == 0 {
		if err := os.Chown(dir, forkOwner, forkOwner); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// A PROMISOR IS READ FROM GIT'S NUL-DELIMITED LISTING, a remote whose name holds a space
// included.
func TestAPromisorOfARemoteWithASpaceIsRead(t *testing.T) {
	t.Parallel()

	for listing, want := range map[string]bool{
		"remote.my origin.promisor\ntrue\x00":                             true,
		"remote.a.promisor\nfalse\x00remote.my origin.promisor\ntrue\x00": true,
		"remote.my origin.promisor\nfalse\x00":                            false,
		"":                                                                false,
	} {
		if got := promises(listing); got != want {
			t.Errorf("promises(%q) = %t, want %t", listing, got, want)
		}
	}
}

// AN ANSWER THAT FILLS THE BOUND EXACTLY IS WHOLE; one byte past it is not, through the
// git a fork reads its repository's configuration with.
func TestAnAnswerOfExactlyTheBoundIsWholeAndOnePastItIsNot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gitIn(t, dir, "init", "--quiet")

	// git config --get answers the value and a newline.
	gitIn(t, dir, "config", "billet.exact", strings.Repeat("a", maxStderr-1))
	gitIn(t, dir, "config", "billet.past", strings.Repeat("a", maxStderr))

	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		t.Fatal(err)
	}

	r := runner{opts: gitOptions(), uid: st.Uid, gid: st.Gid}.at(dir)

	if got, err := r.quietOutput(t.Context(), dir, "config", "--get", "billet.exact"); err != nil ||
		len(got) != maxStderr-1 {
		t.Errorf("an answer of exactly the bound read as %d bytes, %v; want it whole", len(got), err)
	}

	if got, err := r.quietOutput(t.Context(), dir, "config", "--get", "billet.past"); err == nil {
		t.Errorf("an answer one byte past the bound read as %d bytes, want it refused", len(got))
	}
}

// THE BUFFER ITSELF tells the two apart.
func TestABoundedBufferTellsAFullAnswerFromOneCutShort(t *testing.T) {
	t.Parallel()

	var exact, past boundedBuffer

	if _, err := exact.Write(make([]byte, maxStderr)); err != nil || exact.over {
		t.Errorf("an answer of exactly the bound was cut short: %t, %v", exact.over, err)
	}

	if _, err := past.Write(make([]byte, maxStderr+1)); err != nil || !past.over {
		t.Errorf("an answer past the bound was taken whole: %t, %v", past.over, err)
	}
}
