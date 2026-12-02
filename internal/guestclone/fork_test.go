package guestclone

import (
	"errors"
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
	write("bin/run", "#!/bin/sh\n", 0o755)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "first")

	head = gitIn(t, dir, "rev-parse", "HEAD")

	// WHAT NO COMMIT HOLDS, which a fork exists to carry.
	write("README.md", "changed, not committed\n", 0o644)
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
		"README.md": "changed, not committed\n", "notes/untracked.txt": "not tracked\n", "src/main.go": "package main\n",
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

	// NOTHING THE SOURCE PUSHED TO IS AIMED AT.
	for _, key := range []string{"remote.origin.push", "branch.main.pushRemote", "branch.main.remote",
		"branch.main.merge", "remote.pushDefault", "branch.billet/fork.remote", "branch.billet/fork.merge"} {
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
