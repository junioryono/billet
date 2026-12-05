package nodeclient

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
)

// unfitBuildCompute answers every workspace command as a build unfit at its hold, naming
// what its resolver refused.
type unfitBuildCompute struct{ workspaceCompute }

func (u *unfitBuildCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hold: &nodeapi.GoldenHold{
		State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild,
		Refused: []string{"production.cloudfront.docker.com"}, RefusedIncomplete: true,
	}}}
}

// WHAT A BUILD'S RESOLVER REFUSED IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1513): a plane
// below it would refuse the whole answer, so its hold is answered unfit without the names; at
// it, with them.
func TestABuildsRefusedNamesAreSaidOnlyOnTheWireThatCarriesThem(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "g1", Kind: nodeapi.CommandGoldenHeld,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	for wire, want := range map[int][]string{
		nodeapi.VersionBuildRegistries - 1: nil,
		nodeapi.VersionBuildRegistries:     {"production.cloudfront.docker.com"},
	} {
		res := execute(t.Context(), &unfitBuildCompute{}, cmd, false, wire)

		switch {
		case !res.OK || res.Workspace == nil || res.Workspace.Hold == nil:
			t.Errorf("wire %d: answered %+v (%s), want the hold", wire, res.Workspace, res.Error)
		case res.Workspace.Hold.State != nodeapi.HoldUnfit || res.Workspace.Hold.Reason != nodeapi.UnfitBuild:
			t.Errorf("wire %d: the hold reads %+v, want unfit for its build", wire, *res.Workspace.Hold)
		case !slices.Equal(res.Workspace.Hold.Refused, want) || res.Workspace.Hold.RefusedIncomplete != (want != nil):
			t.Errorf("wire %d: named %q (incomplete %v), want %q", wire, res.Workspace.Hold.Refused,
				res.Workspace.Hold.RefusedIncomplete, want)
		}
	}
}

// AN APPLICATION NAMING REGISTRIES IS REFUSED ON A WIRE BELOW THE ONE THAT CARRIES THEM (#1513):
// a plane below it never sends one, so its build is answered not attempted and its runtime is
// never asked.
func TestAnApplicationNamingRegistriesIsRefusedBelowItsWire(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  registries: [quay]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	cmd := nodeapi.Command{ID: "g2", Kind: nodeapi.CommandGoldenBuild, Workspace: &nodeapi.WorkspaceCommand{
		Compute: strings.Repeat("b", 32), Application: &nodeapi.GoldenApplication{Declaration: string(raw)},
	}}

	res := execute(t.Context(), &unfitBuildCompute{}, cmd, false, nodeapi.VersionBuildRegistries-1)
	if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionBuildRegistries)) {
		t.Errorf("below the wire: answered %+v (%s), want not attempted", res.Workspace, res.Error)
	}

	if res := execute(t.Context(), &unfitBuildCompute{}, cmd, false, nodeapi.VersionBuildRegistries); !res.OK {
		t.Errorf("at the wire: answered %+v (%s), want the runtime asked", res.Workspace, res.Error)
	}
}
