package alloc

import (
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/workspacesecret"
)

func reachOf(t *testing.T, a *Allocator, id string) []int64 {
	t.Helper()

	repos, err := a.SecretRepositories(t.Context(), id)
	if err != nil {
		t.Fatalf("SecretRepositories: %v", err)
	}

	out := make([]int64, 0, len(repos))
	for _, r := range repos {
		out = append(out, r.ID)
	}

	return out
}

// AN OWNER'S REACH IS REPLACED ONLY FROM THE REACH ITS CHANGE WAS PROVED AGAINST: one
// narrowed meanwhile is never restored, in whatever order the prior names it.
func TestAReachIsReplacedOnlyFromWhatItWasProvedAgainst(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t)
	web := SecretRepository{ID: 8888, Name: "acme/web"}

	s := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "MINE",
		Repositories: []SecretRepository{thisRepository, web}})

	// THE PRIOR AS A SET: its order is not the ledger's.
	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, []SecretRepository{web, thisRepository},
		[]SecretRepository{thisRepository}, "test"); err != nil {
		t.Fatalf("a change from the reach as it is: %v", err)
	}

	if got := reachOf(t, a, s.ID); !slices.Equal(got, []int64{thisRepository.ID}) {
		t.Errorf("the reach is %v", got)
	}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, []SecretRepository{thisRepository, web},
		[]SecretRepository{thisRepository, web}, "test"); !errors.Is(err, ErrSecretReachMoved) {
		t.Errorf("a change from a reach that moved: %v, want ErrSecretReachMoved", err)
	}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, nil, []SecretRepository{web},
		"test"); !errors.Is(err, ErrSecretReachMoved) {
		t.Errorf("a change from no reach: %v, want ErrSecretReachMoved", err)
	}

	if got := reachOf(t, a, s.ID); !slices.Equal(got, []int64{thisRepository.ID}) {
		t.Errorf("a refused change left the reach %v", got)
	}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, []SecretRepository{thisRepository}, nil,
		"test"); err != nil {
		t.Errorf("a change to no reach: %v", err)
	}

	if got := reachOf(t, a, s.ID); len(got) != 0 {
		t.Errorf("the reach is %v, want none", got)
	}

	// A NAME PROVED SINCE IS A REACH THAT MOVED: a change proved against the old name
	// would write it back over the new.
	old := SecretRepository{ID: 9000, Name: "acme/old-name"}
	renamed := SecretRepository{ID: 9000, Name: "acme/new-name"}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, nil, []SecretRepository{old},
		"test"); err != nil {
		t.Fatalf("reach the old name: %v", err)
	}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, []SecretRepository{old},
		[]SecretRepository{renamed}, "test"); err != nil {
		t.Fatalf("prove the new name: %v", err)
	}

	if _, _, err := a.ReplaceSecretRepositories(t.Context(), s.ID, []SecretRepository{old},
		[]SecretRepository{old}, "test"); !errors.Is(err, ErrSecretReachMoved) {
		t.Errorf("a change proved against the old name: %v, want ErrSecretReachMoved", err)
	}

	if repos, err := a.SecretRepositories(t.Context(), s.ID); err != nil || len(repos) != 1 ||
		repos[0] != renamed {
		t.Errorf("the reach is %+v, %v; want the new name kept", repos, err)
	}
}

// A REPOSITORY'S SECRET HAS NO REACH TO CHANGE, and a removed one none at all: each
// refuses, recording nothing.
func TestAReachChangeOfARepositorysOrARemovedSecretIsRefused(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t)

	repo := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "R"})

	for name, err := range map[string]error{
		"set": a.SetSecretRepositories(t.Context(), repo.ID, PolicySelected, nil, "operator"),
		"replace": func() error {
			_, _, err := a.ReplaceSecretRepositories(t.Context(), repo.ID, nil, nil, "operator")

			return err
		}(),
	} {
		if !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s a repository's reach: %v, want ErrSecretRefused", name, err)
		}
	}

	owner := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "O",
		Repositories: []SecretRepository{thisRepository}})

	if err := a.RemoveSecret(t.Context(), owner.ID, "operator"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if err := a.SetSecretRepositories(t.Context(), owner.ID, PolicySelected, []SecretRepository{thisRepository},
		"operator"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("a removed secret's reach: %v, want ErrSecretNotFound", err)
	}

	events, err := a.SecretEvents(t.Context(), nil, 50)
	if err != nil {
		t.Fatalf("SecretEvents: %v", err)
	}

	for _, e := range events {
		if e.Kind == SecretEventAccess {
			t.Errorf("a refused change was recorded: %+v", e)
		}
	}
}
