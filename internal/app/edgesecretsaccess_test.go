package app

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/api"
)

// THE EDGE'S SECRETS PROVE THROUGH THE TARGET'S WORKSPACES APP, by GitHub's ids: a
// repository resolved to its id and its owner's, an admin only on admin, and a
// writer on admin or write.
func TestTheEdgesSecretsProveThroughTheWorkspacesApp(t *testing.T) {
	gh := githubForWorkspaces(t, "admin")
	a := bareAllocator(t)

	s := newEdgeSecrets(workspacesConfig(writeTestKey(t)), a)
	if s == nil {
		t.Fatal("an edge with a workspaces App offers no secrets")
	}

	ref, err := s.Resolve(t.Context(), "acme/web")
	if err != nil || ref != (api.SecretRepository{ID: 7777, OwnerID: 9919, Name: "acme/web"}) {
		t.Fatalf("Resolve: %+v, %v", ref, err)
	}

	if err := s.ProveAdmin(t.Context(), ref, 583231); err != nil {
		t.Errorf("an admin: %v", err)
	}

	if err := s.ProveWriter(t.Context(), ref, 583231); err != nil {
		t.Errorf("an admin as a writer: %v", err)
	}

	gh.permission.Store("write")

	if err := s.ProveAdmin(t.Context(), ref, 583231); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("a writer as an admin: %v, want ErrNotProved", err)
	}

	if err := s.ProveWriter(t.Context(), ref, 583231); err != nil {
		t.Errorf("a writer: %v", err)
	}

	gh.permission.Store("read")

	if err := s.ProveWriter(t.Context(), ref, 583231); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("a reader as a writer: %v, want ErrNotProved", err)
	}

	if _, err := s.Resolve(t.Context(), "globex/web"); !errors.Is(err, api.ErrNoRepository) {
		t.Errorf("a repository no target serves: %v, want ErrNoRepository", err)
	}
}
