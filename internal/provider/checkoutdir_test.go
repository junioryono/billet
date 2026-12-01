package provider

import "testing"

// A WORKSPACE'S CHECKOUT IS MOUNTED AT ONE PATH PER REPOSITORY, the same in every
// workspace of it and never one naming the workspace (#517): /work/<owner>/<name>, and
// a repository that would make any other path has none.
func TestACheckoutHasOnePathPerRepository(t *testing.T) {
	t.Parallel()

	for repository, want := range map[string]string{
		"acme/web":            "/work/acme/web",
		"Octo-Cat/my.repo_v2": "/work/Octo-Cat/my.repo_v2",
	} {
		if got, err := CheckoutDir(repository); err != nil || got != want {
			t.Errorf("CheckoutDir(%q) = %q, %v; want %q", repository, got, err, want)
		}
	}

	for _, repository := range []string{"", "acme", "acme/", "/web", "acme/web/x", "../web", "acme/..",
		"acme/.hidden", "-acme/web", "acme/web space", "acme/wéb"} {
		if got, err := CheckoutDir(repository); err == nil {
			t.Errorf("CheckoutDir(%q) = %q, want it refused", repository, got)
		}
	}
}
