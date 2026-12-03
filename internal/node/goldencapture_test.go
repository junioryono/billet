package node

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// capturingHost is a launching host whose captures answer components.
type capturingHost struct {
	*launchingHost

	components *[]string
}

func (h *capturingHost) Capture(_ context.Context, _, _, scope string) (provider.SnapshotEvidence, error) {
	return provider.SnapshotEvidence{Deployment: "dep", Builder: "b", Scope: scope, Disk: "golden@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		Components: h.components}, nil
}

// A CAPTURE'S ANSWER NAMES WHAT ITS GENERATION CARRIES (#1230), as its backend read it, beside
// its evidence; one whose backend could not tell names nothing.
func TestACapturesAnswerNamesWhatItsGenerationCarries(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}

	for name, components := range map[string]*[]string{
		"carried": {"claude-code", "codex"},
		"unknown": nil,
	} {
		host := &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, components: components}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
		if !res.OK || res.Workspace == nil || res.Workspace.Evidence == nil {
			t.Fatalf("%s: a capture answered %+v (%s)", name, res.Workspace, res.Error)
		}

		got := res.Workspace.GoldenComponents
		switch {
		case components == nil && got != nil:
			t.Errorf("%s: a capture whose backend could not tell named %v", name, *got)
		case components != nil && (got == nil || !slices.Equal(*got, *components)):
			t.Errorf("%s: a capture named %v, want %v", name, got, *components)
		}
	}
}
