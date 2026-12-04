package guestclone

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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

	if _, err := ReadFile(t.Context(), dir, repo.feature, "FEATURE", Options{Git: opts.Git}); err != nil {
		t.Errorf("the commit's file, read from its objects: %v", err)
	}

	noTokenLeft(t, dir, s)

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "feature"}, checkout(t), opts); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Errorf("a branch asked no checkout: Clone = %+v, want refused", got)
	}
}
