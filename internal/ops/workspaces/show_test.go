package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR IS SHOWN WHY A WORKSPACE HAS NO REPOSITORY TOKEN (#1001), in the words the
// owner is shown, and nothing of a token for one that has its token.
func TestAnOperatorIsShownWhyAWorkspaceHasNoToken(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w1", Name: "steady", Repository: "acme/web", State: workspace.StateRunning,
		TokenRefusal: workspace.TokenNotCovered}

	var out bytes.Buffer
	printWorkspace(&out, ws, nil, nil)

	if want := "repository token: none: " + workspace.TokenNotCovered.Describe(); !strings.Contains(out.String(),
		want) {
		t.Errorf("show printed %q, want it to say %q", out.String(), want)
	}

	ws.TokenRefusal = ""
	out.Reset()
	printWorkspace(&out, ws, nil, nil)

	if strings.Contains(out.String(), "repository token") {
		t.Errorf("a workspace with its token printed %q", out.String())
	}
}
