package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR IS SHOWN WHAT BECAME OF A WORKSPACE'S CLONE (#1150), in the owner's words.
func TestAnOperatorIsShownWhatBecameOfTheClone(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w1", Name: "steady", Repository: "acme/web", State: workspace.StateRunning,
		Ref: "v2", Clone: workspace.CloneRefused, CloneRefusal: workspace.CloneGoldenPredates, GoldenID: "g7"}

	var out bytes.Buffer
	printWorkspace(&out, ws, nil, nil)

	if want := "checkout:    " + workspace.CloneGoldenPredates.Describe("acme/web", "v2", "g7"); !strings.Contains(
		out.String(), want) {
		t.Errorf("show printed %q, want it to say %q", out.String(), want)
	}
}
