package guestclone

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A FILE IS READ AS ITS COMMIT STORES IT (#518): the blob, never the work tree's copy that
// the repository's attributes rewrote or a replace ref stands in for, and never what a link
// names; a path the commit holds no regular file at is ErrNoFile, and a file past the bound
// is refused.
func TestAFileIsReadAsItsCommitStoresIt(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("git runs as the checkout's owner, which a test run as root is not")
	}

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this host")
	}

	dir := checkout(t)
	gitIn(t, dir, "init", "-q", "-b", "main")

	stored := []byte("version: 1\nlines: lf\n")

	write := func(name string, body []byte) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".billet/golden.yaml", stored)
	write("large", bytes.Repeat([]byte("x"), MaxRead+1))
	write("sub/file", []byte("inside"))

	if err := os.Symlink("../large", filepath.Join(dir, ".billet", "link.yaml")); err != nil {
		t.Fatal(err)
	}

	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "files")
	commit := gitIn(t, dir, "rev-parse", "HEAD")

	// THE WORK TREE REWRITTEN AFTER THE COMMIT: what a checkout's attributes or its owner may
	// leave there is not what the commit holds.
	write(".billet/golden.yaml", []byte("version: 1\r\nlines: crlf\r\n"))

	// AND A REPLACE REF FOR THE FILE'S BLOB, which git would otherwise show in its place.
	write("replacement", []byte("version: 1\nreplaced: true\n"))

	blob := gitIn(t, dir, "rev-parse", commit+":.billet/golden.yaml")
	replacement := gitIn(t, dir, "hash-object", "-w", "replacement")
	gitIn(t, dir, "replace", blob, replacement)

	opts := Options{Git: gitPath}

	got, err := ReadFile(t.Context(), dir, commit, ".billet/golden.yaml", opts)
	if err != nil || !bytes.Equal(got, stored) {
		t.Fatalf("ReadFile = %q, %v, want the stored %q", got, err, stored)
	}

	for name, want := range map[string]error{
		".billet/link.yaml": ErrNoFile,
		".billet/none.yaml": ErrNoFile,
		"sub":               ErrNoFile,
	} {
		if _, err := ReadFile(t.Context(), dir, commit, name, opts); !errors.Is(err, want) {
			t.Errorf("ReadFile(%s) = %v, want %v", name, err, want)
		}
	}

	if _, err := ReadFile(t.Context(), dir, commit, "large", opts); err == nil || errors.Is(err, ErrNoFile) {
		t.Errorf("a file past the bound: ReadFile = %v, want it refused as no answer", err)
	}

	for _, name := range []string{"../x", "/etc/passwd", "a//b", ""} {
		if _, err := ReadFile(t.Context(), dir, commit, name, opts); err == nil || errors.Is(err, ErrNoFile) {
			t.Errorf("ReadFile(%q) = %v, want it refused before git is asked", name, err)
		}
	}

	if _, err := ReadFile(t.Context(), dir, "main", ".billet/golden.yaml", opts); err == nil {
		t.Error("a file read by a branch's name, not a whole commit, was answered")
	}
}

// A CLONE ASKED NO CHECKOUT WRITES NOTHING TO THE WORK TREE (#518): a golden's build fetches
// its commit and points HEAD at it, so git applies none of the commit's attributes while
// the build's token may be held, and the commit's files are read from its objects. A ref
// that is no whole commit is refused.
func TestACloneAskedNoCheckoutWritesNoWorkTree(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)
	opts.NoCheckout = true

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: repo.feature}, dir, opts); got !=
		(Outcome{State: Cloned, Commit: repo.feature}) {
		t.Fatalf("Clone = %+v, want cloned at %s", got, repo.feature)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 || entries[0].Name() != ".git" {
		t.Errorf("the checkout holds %v, want .git alone", entries)
	}

	if head := readGit(t, dir, "rev-parse", "HEAD"); head != repo.feature {
		t.Errorf("HEAD is %s, want the commit %s", head, repo.feature)
	}

	// DETACHED: no branch moved to the commit.
	symbolic := exec.CommandContext(t.Context(), "git", "-c", "safe.directory=*", "symbolic-ref", "-q", "HEAD")
	symbolic.Dir = dir

	if err := symbolic.Run(); exitCode(err) != 1 {
		t.Errorf("git symbolic-ref HEAD answered %v, want 1: HEAD detached at the commit", err)
	}

	if _, err := ReadFile(t.Context(), dir, repo.feature, "FEATURE", Options{Git: opts.Git}); err != nil {
		t.Errorf("the commit's file, read from its objects: %v", err)
	}

	noTokenLeft(t, dir, s)

	// A REPOSITORY ALREADY THERE IS NEVER REUSED, nor git run against it.
	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: repo.feature}, dir, opts); got !=
		(Outcome{State: Refused, Reason: NotEmpty}) {
		t.Errorf("a repository already there, asked no checkout: Clone = %+v, want refused as not empty", got)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "feature"}, checkout(t), opts); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Errorf("a branch asked no checkout: Clone = %+v, want refused", got)
	}
}

// A COMMIT NO REF REACHES IS FETCHED READING NOTHING OF THE REPOSITORY'S (#518): the second
// fetch, which the clone asks for a commit its first did not bring, recurses into no
// submodule, so git never reads the default branch's .gitmodules while the build's token may
// be held. A .gitmodules git cannot parse there fails any fetch that reads it.
func TestACommitNoRefReachesIsFetchedReadingNoSubmodules(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	bare := filepath.Join(s.root, "acme", "api.git")
	work := filepath.Join(t.TempDir(), "work")

	gitIn(t, filepath.Dir(work), "clone", "-q", bare, work)
	gitIn(t, work, "checkout", "-q", "-b", "hidden")

	if err := os.WriteFile(filepath.Join(work, "HIDDEN"), []byte("hidden\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, work, "add", "HIDDEN")
	gitIn(t, work, "commit", "-q", "-m", "hidden")
	hidden := gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "push", "-q", "origin", "hidden")
	gitIn(t, bare, "update-ref", "-d", "refs/heads/hidden")

	gitIn(t, work, "checkout", "-q", "main")

	if err := os.WriteFile(filepath.Join(work, ".gitmodules"), []byte("[submodule \"x\"\n\tpath = \"x\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, work, "add", ".gitmodules")
	gitIn(t, work, "commit", "-q", "-m", "a .gitmodules git cannot parse")
	gitIn(t, work, "push", "-q", "origin", "main")

	opts := s.options(t, tokenHelper)
	opts.NoCheckout = true

	// GIT AS THE CLONE RUNS IT, each invocation's arguments recorded.
	calls := filepath.Join(t.TempDir(), "calls")
	wrapper := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>'" + calls + "'\nexec '" + opts.Git + "' \"$@\"\n"

	if err := forkSafeWriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	gitPath := opts.Git
	opts.Git = wrapper

	dir := checkout(t)
	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: hidden}, dir, opts); got !=
		(Outcome{State: Cloned, Commit: hidden}) {
		t.Fatalf("Clone of a commit no ref reaches = %+v, want cloned at %s", got, hidden)
	}

	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	fetched := false

	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, " fetch ") {
			fetched = true

			if !strings.Contains(line, " --no-recurse-submodules ") {
				t.Errorf("the second fetch recursed into submodules: git %s", line)
			}
		}
	}

	if !fetched {
		t.Errorf("the clone never fetched the commit by itself: %q", raw)
	}

	opts.Git = gitPath

	if _, err := ReadFile(t.Context(), dir, hidden, "HIDDEN", Options{Git: opts.Git}); err != nil {
		t.Errorf("the commit's file, read from its objects: %v", err)
	}

	noTokenLeft(t, dir, s)
}
