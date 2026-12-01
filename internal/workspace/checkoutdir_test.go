package workspace

import "testing"

// A WORKSPACE'S CHECKOUT IS MOUNTED AT ONE PATH PER REPOSITORY, the same in every
// workspace of it and never one naming the workspace (#517): /work/<owner>/<name>,
// lower-cased, since GitHub's names are case-insensitive; a repository that would make
// any other path has none, and is refused at a create as at a launch.
func TestACheckoutHasOnePathPerRepository(t *testing.T) {
	t.Parallel()

	for repository, want := range map[string]string{
		"acme/web":            "/work/acme/web",
		"Acme/Web":            "/work/acme/web",
		"Octo-Cat/my.repo_v2": "/work/octo-cat/my.repo_v2",
		"acme/.github":        "/work/acme/.github",
		"user/.dotfiles":      "/work/user/.dotfiles",
		"acme/-dash":          "/work/acme/-dash",
	} {
		if got, err := CheckoutDir(repository); err != nil || got != want {
			t.Errorf("CheckoutDir(%q) = %q, %v; want %q", repository, got, err, want)
		}
	}

	for _, repository := range []string{"", "acme", "acme/", "/web", "acme/web/x", "../web", "acme/..",
		"acme/.", "./web", "acme/web space", "acme/wéb", "acme/a+b",
		// A RUNE THAT FOLDS INTO GITHUB'S CHARACTERS IS NOT ONE OF THEM: the Kelvin sign
		// lower-cases to "k".
		"acme/\u212Aey"} {
		if got, err := CheckoutDir(repository); err == nil {
			t.Errorf("CheckoutDir(%q) = %q, want it refused", repository, got)
		}
	}

	if err := CheckOwner("octocat", "acme", "acme/.."); err == nil {
		t.Error("a create for a repository whose checkout has no path was accepted")
	}

	if err := CheckOwner("octocat", "acme", "acme/.github"); err != nil {
		t.Errorf("a create for acme/.github was refused: %v", err)
	}
}
