package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// AN APPLICATION'S BUILD RUNS ONLY WITHIN THE CONFIGURED NETWORK AS IT IS AT THE LAUNCH (#518): a
// declaration whose build.egress the ceiling no longer covers fails its golden before anything
// is sent, as every workspace's network is held again at each start.
func TestABuildsEgressIsHeldToTheCeilingAtItsLaunch(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  egress: [registry.npmjs.org]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	req := anApplicationRequest(t)
	req.Application = string(encoded)

	g, _, err := h.a.RequestGoldenBuild(t.Context(), req)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	h.pass(t)

	got := h.golden(t, g.ID)
	if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "build.egress") ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a build.egress the ceiling does not cover: the golden is %s (%q), %d launches", got.State,
			got.Detail, h.wire.count(nodeapi.CommandGoldenBuild))
	}

	// WITHIN IT, launched: the declaration of the other tests names none.
	within := newAppBuild(t, nodeapi.Version)
	within.request(t)
	within.pass(t)

	if within.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Errorf("a build within the ceiling was launched %d times", within.wire.count(nodeapi.CommandGoldenBuild))
	}
}
