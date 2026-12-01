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
		"acme/ápi"} {
		_, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: name,
			Target: workspacesecret.TargetEnv, Name: "A", By: "operator test"})
		if !errors.Is(err, ErrSecretRefused) {
			t.Errorf("scope name %q: %v, want ErrSecretRefused", name, err)
		}
	}

	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: "Acme/api.go-x_1",
		Target: workspacesecret.TargetEnv, Name: "A", By: "operator test"}); err != nil {
		t.Errorf("a name as GitHub writes it: %v", err)
	}

	// AN OWNER'S SCOPE NAME IS A LOGIN, which this rule does not hold.
	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: ownerScope, ScopeName: "octocat",
		Target: workspacesecret.TargetEnv, Name: "B", By: "operator test",
		Repositories: []SecretRepository{thisRepository}}); err != nil {
		t.Errorf("an owner's secret: %v", err)
	}
}
