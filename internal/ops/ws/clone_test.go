package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A WORKSPACE'S CHECKOUT SAYS WHAT BECAME OF ITS CLONE (#1150), so a wait for one is not
// silent and a refused one says why; a fork, which asked none, says nothing of it.
func TestShowSaysWhatBecameOfTheClone(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		ws   apiwire.WorkspaceResponse
		want string
	}{
		{apiwire.WorkspaceResponse{Repository: "acme/web", Ref: "main", Clone: "pending"},
			"checkout:    cloning acme/web@main"},
		{apiwire.WorkspaceResponse{Repository: "acme/web", Clone: "cloned"},
			"checkout:    cloned acme/web at its default branch"},
		{apiwire.WorkspaceResponse{Repository: "acme/web", Ref: "nope", Clone: "refused",
			CloneRefusal: "not cloned (the guest reports: the ref is not in the repository)"},
			"checkout:    not cloned (the guest reports: the ref is not in the repository)"},
	} {
		var out bytes.Buffer
		if err := printWorkspace(&out, c.ws, false); err != nil {
			t.Fatalf("printWorkspace: %v", err)
		}

		if !strings.Contains(out.String(), c.want) {
			t.Errorf("show printed %q, want it to say %q", out.String(), c.want)
		}
	}

	var out bytes.Buffer
	if err := printWorkspace(&out, apiwire.WorkspaceResponse{Repository: "acme/web", ForkedFrom: "w0"},
		false); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(out.String(), "checkout:") {
		t.Errorf("a fork printed %q", out.String())
	}
}
