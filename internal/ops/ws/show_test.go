package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A WORKSPACE WITH NO REPOSITORY TOKEN SAYS WHY (#1001), so a person whose push fails
// sees the reason; one with its token says nothing of it.
func TestShowSaysWhyAWorkspaceHasNoToken(t *testing.T) {
	t.Parallel()

	ws := apiwire.WorkspaceResponse{ID: "w1", Name: "steady", Repository: "acme/web", State: "running",
		TokenRefusal: "GitHub says its owner may not write to the repository"}

	var out bytes.Buffer
	if err := printWorkspace(&out, ws, false); err != nil {
		t.Fatalf("printWorkspace: %v", err)
	}

	if want := "repository token: none: GitHub says its owner may not write to the repository"; !strings.Contains(
		out.String(), want) {
		t.Errorf("show printed %q, want it to say %q", out.String(), want)
	}

	ws.TokenRefusal = ""
	out.Reset()

	if err := printWorkspace(&out, ws, false); err != nil {
		t.Fatalf("printWorkspace: %v", err)
	}

	if strings.Contains(out.String(), "repository token") {
		t.Errorf("a workspace with its token printed %q", out.String())
	}
}
