package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/workspace"
)

// A CREATE'S REF REACHES THE BACKEND, A REF GIT WOULD REFUSE OR READ AS A FLAG IS REFUSED
// BEFORE IT, AND WHAT BECAME OF THE CLONE IS SHOWN (#1150): the state as recorded, and a
// refusal in its words, labelled the guest's where it is.
func TestACreatesRefAndItsCloneAreShown(t *testing.T) {
	t.Parallel()

	ws := backend()
	a := workspacesAPI(t, ws)
	me := person(t, "")

	for _, bad := range []string{`{"repository":"acme/api","name":"x","ref":"--upload-pack=touch"}`,
		`{"repository":"acme/api","name":"x","ref":"a..b"}`, `{"repository":"acme/api","name":"x","ref":"a b"}`} {
		if code, body := send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces", bad); code !=
			http.StatusBadRequest || !strings.Contains(string(body), "ref is") {
			t.Errorf("%s: %d %s", bad, code, body)
		}
	}

	if len(ws.created) != 0 {
		t.Fatalf("a refused ref reached the backend: %v", ws.created)
	}

	code, body := send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces",
		`{"repository":"acme/api","name":"cloned","ref":"release/1.2"}`)
	if code != http.StatusAccepted || len(ws.created) != 1 || ws.created[0] != "octocat acme/api cloned  ref=release/1.2" {
		t.Fatalf("a create with a ref: %d %s, backend asked %v", code, body, ws.created)
	}

	var got api.WorkspaceResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if got.Ref != "release/1.2" || got.Clone != "pending" || got.CloneRefusal != "" {
		t.Errorf("the create is shown with ref %q, clone %q, refusal %q", got.Ref, got.Clone, got.CloneRefusal)
	}

	ws.mu.Lock()
	row := ws.rows[got.ID]
	row.Clone, row.CloneRefusal = workspace.CloneRefused, workspace.CloneRefNotFound
	ws.rows[got.ID] = row
	ws.mu.Unlock()

	code, body = send(t, a, me, http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+got.ID, "")
	if code != http.StatusOK {
		t.Fatalf("read the workspace: %d %s", code, body)
	}

	var shown api.WorkspaceResponse
	if err := json.Unmarshal(body, &shown); err != nil {
		t.Fatal(err)
	}

	if shown.Clone != "refused" || !strings.Contains(shown.CloneRefusal, "the guest reports") ||
		!strings.Contains(shown.CloneRefusal, "acme/api@release/1.2") {
		t.Errorf("a refused clone is shown as %q/%q", shown.Clone, shown.CloneRefusal)
	}
}
