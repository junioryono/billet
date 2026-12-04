package nodeclient

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// AN APPLICATION GOLDEN'S BUILD IS TAKEN ONLY ON THE WIRE THAT CARRIES IT (#518): a build
// carrying an application, the hold's poll, and a build token each refused by name below
// VersionApplicationGolden and never reaching the runtime, which would build the image alone;
// a build refused so is answered not attempted, so its builder goes back to placed. At the
// wire, each reaches the runtime.
func TestAnApplicationGoldensBuildIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	token := nodeapi.Credential("ghs_build")

	for name, cmd := range map[string]nodeapi.Command{
		"a build carrying an application": {ID: "b1", Kind: nodeapi.CommandGoldenBuild,
			Workspace: &nodeapi.WorkspaceCommand{Application: &nodeapi.GoldenApplication{}}},
		"the hold's poll": {ID: "h1", Kind: nodeapi.CommandGoldenHeld, Workspace: &nodeapi.WorkspaceCommand{}},
		"a build token": {ID: "t1", Kind: nodeapi.CommandGoldenBuild, Workspace: &nodeapi.WorkspaceCommand{
			Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: "acme/web",
				Token: &token, ExpiresAt: time.Now().Add(time.Hour)}}}},
		"a capture clearing tokens": {ID: "c1", Kind: nodeapi.CommandGoldenCapture, Workspace: &nodeapi.WorkspaceCommand{
			ClearedTokens: []nodeapi.ClearedToken{{Fingerprint: "sha256:" + strings.Repeat("c", 64)}}}},
	} {
		older := &workspaceCompute{}

		res := execute(t.Context(), older, cmd, false, nodeapi.VersionApplicationGolden-1)
		if res.OK || !strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionApplicationGolden)) ||
			len(older.asked) != 0 {
			t.Errorf("%s on wire %d answered %+v after asking the runtime %v", name,
				nodeapi.VersionApplicationGolden-1, res, older.asked)
		}

		if cmd.Kind == nodeapi.CommandGoldenBuild && (res.Workspace == nil || !res.Workspace.NotAttempted) {
			t.Errorf("%s refused by its wire is not answered not attempted: %+v", name, res.Workspace)
		}

		if strings.Contains(res.Error, "ghs_") {
			t.Errorf("%s's refusal quotes its token: %s", name, res.Error)
		}

		current := &workspaceCompute{}
		execute(t.Context(), current, cmd, false, nodeapi.VersionApplicationGolden)

		if len(current.asked) != 1 {
			t.Errorf("%s on wire %d asked the runtime %v, want it asked once", name, nodeapi.VersionApplicationGolden,
				current.asked)
		}
	}
}
