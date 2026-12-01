package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// A REPOSITORY'S SECRET NAMES ITS REPOSITORY AS GITHUB WRITES IT, or is not declared:
// every later proof resolves it by that name.
func TestARepositorysSecretNamesItsRepositoryAsGitHubWritesIt(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t)

	for _, name := range []string{"", "acme", "acme/a pi", " acme/api", "acme/api/x", "acme/" + strings.Repeat("a", 140),
		"acme/ápi", "acme/..", "acme/.", "a/" + strings.Repeat("r", 101), strings.Repeat("o", 40) + "/r", "ac_me/api",
		"ac.me/api"} {
		_, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: name,
			Target: workspacesecret.TargetEnv, Name: "A", By: "operator test"})
		if !errors.Is(err, ErrSecretRefused) {
			t.Errorf("scope name %q: %v, want ErrSecretRefused", name, err)
		}
	}

	for i, name := range []string{"Acme/api.go-x_1", "a/" + strings.Repeat("r", 100),
		strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100), "acme/.github"} {
		if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: workspacesecret.Repository(int64(100 + i)),
			ScopeName: name, Target: workspacesecret.TargetEnv, Name: "A", By: "operator test"}); err != nil {
			t.Errorf("%q, as GitHub writes it: %v", name, err)
		}
	}

	// AN OWNER'S SCOPE NAME IS A LOGIN, which this rule does not hold.
	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: ownerScope, ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "B", By: "operator test",
		Repositories: []SecretRepository{thisRepository}}); err != nil {
		t.Errorf("an owner's secret: %v", err)
	}
}
