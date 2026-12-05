package guestclone

import (
	"os"
	"path/filepath"
	"testing"
)

// A BUILD'S COMMIT IS CHECKED OUT ONLY ONCE ASKED, AND ITS CHECKOUT EMPTIED WHOLE (#518): a
// clone asked no checkout writes its commit out once CheckoutCommit asks, at that commit;
// and EmptyCheckout leaves the checkout holding nothing, removing a link as itself and
// never what it names.
func TestABuildsCommitIsCheckedOutAndItsCheckoutEmptied(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)
	opts.NoCheckout = true

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: repo.feature}, dir, opts); got !=
		(Outcome{State: Cloned, Commit: repo.feature}) {
		t.Fatalf("Clone = %+v", got)
	}

	offline := Options{Git: opts.Git}

	if err := CheckoutCommit(t.Context(), dir, repo.feature, offline); err != nil {
		t.Fatalf("CheckoutCommit: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "FEATURE")); err != nil {
		t.Errorf("the commit's file is not in the checkout: %v", err)
	}

	if err := CheckoutCommit(t.Context(), dir, "feature", offline); err == nil {
		t.Error("a checkout of a branch's name, not a whole commit, was made")
	}

	// WHAT A CONTAINER MIGHT LEAVE: a nested tree, and a link out of the checkout.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(dir, "deep", "er"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(outside, filepath.Join(dir, "deep", "er", "link")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}

	// BENEATH THE TEST'S OWN DIRECTORY, the walk EmptyCheckout makes from the root: a host may
	// reach a temporary directory only through a mount (a runner's), which the walk from the
	// root refuses, as a guest's checkout reached through one must be.
	if err := emptyBeneath(filepath.Dir(dir), filepath.Base(dir)); err != nil {
		t.Fatalf("EmptyCheckout: %v", err)
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the checkout holds %v, %v, want nothing", entries, err)
	}

	if body, err := os.ReadFile(outside); err != nil || string(body) != "outside\n" {
		t.Errorf("what a link named reads %q, %v: the empty followed a link", body, err)
	}

	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		t.Errorf("the checkout itself: %v, %v, want it left a directory", info, err)
	}
}

// A CHECKOUT REACHED THROUGH A LINK IS NEVER EMPTIED (#518): what the repository's code may
// have left at /work or under it is never followed to another directory.
func TestACheckoutReachedThroughALinkIsNeverEmptied(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	elsewhere := filepath.Join(base, "elsewhere", "checkout")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(elsewhere, "keep"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(base, "work")); err != nil {
		t.Fatal(err)
	}

	if err := emptyBeneath(base, filepath.Join("work", "checkout")); err == nil {
		t.Error("a checkout reached through a link was emptied")
	}

	if _, err := os.Stat(filepath.Join(elsewhere, "keep")); err != nil {
		t.Errorf("what the link named lost its file: %v", err)
	}

	for _, dir := range []string{"relative/checkout", "/", filepath.Join(base, "x", "..", "y")} {
		if err := EmptyCheckout(dir); err == nil {
			t.Errorf("EmptyCheckout(%q) emptied it", dir)
		}
	}

	for _, rel := range []string{"", ".", "..", "../elsewhere", "/elsewhere", "x/../elsewhere"} {
		if err := emptyBeneath(base, rel); err == nil {
			t.Errorf("emptyBeneath(%q) emptied it", rel)
		}
	}
}
