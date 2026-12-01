package app

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/api"
)

// TWO TARGETS SERVING ONE REPOSITORY IS COULD-NOT-TELL, never a repository nothing
// reaches: the controller cannot tell whose workspaces App to ask.
func TestAnAmbiguousWorkspacesAppIsCouldNotTell(t *testing.T) {
	t.Parallel()

	ambiguous := fmt.Errorf("%w: %w: two targets", ErrNoWorkspacesApp, ErrWorkspacesAppAmbiguous)
	e := &edgeSecrets{proofs: &fakeProofs{err: ambiguous}}

	if _, err := e.Resolve(t.Context(), "acme/api"); err == nil || errors.Is(err, api.ErrNoRepository) ||
		errors.Is(err, api.ErrNotProved) {
		t.Errorf("an ambiguous resolution: %v, want could-not-tell", err)
	}

	cfg := workspacesConfig("/nonexistent")
	second := *cfg.GitHub
	second.Name = "second"
	cfg.Targets = append(cfg.Targets, second)

	if _, err := WorkspacesTargetFor(cfg, "acme/web"); !errors.Is(err, ErrWorkspacesAppAmbiguous) {
		t.Errorf("two targets serving one repository: %v, want ErrWorkspacesAppAmbiguous", err)
	}
}
