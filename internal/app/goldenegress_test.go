package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// AN APPLICATION'S BUILD RUNS ONLY WITHIN THE CONFIGURED NETWORK AS IT IS AT THE LAUNCH (#518): a
// declaration whose build.egress the ceiling covers is launched, and one admitted under a ceiling
// narrowed since fails its golden before anything is sent, as every workspace's network is held
// again at each start.
func TestABuildsEgressIsHeldToTheCeilingAtItsLaunch(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"registry.npmjs.org"}}}}
	h := newAppBuildOver(t, nodeapi.Version, cfg)

	within, _, err := h.a.RequestGoldenBuild(t.Context(), registryBuild(t))
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	h.pass(t)

	if got := h.golden(t, within.ID); got.State == workspace.GoldenFailed ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Fatalf("a build.egress within the ceiling: the golden is %s (%q), %d launches", got.State, got.Detail,
			h.wire.count(nodeapi.CommandGoldenBuild))
	}

	// THE CEILING NARROWED AFTER ADMISSION: the controller reads it as it is now, never as it was.
	other := registryBuild(t)
	other.Scope = "acme/api"
	other.RepositoryID++

	narrowed, _, err := h.a.RequestGoldenBuild(t.Context(), other)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	cfg.Network.Egress.Allow = []string{}

	h.pass(t)

	got := h.golden(t, narrowed.ID)
	if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "build.egress") ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Errorf("a build.egress the ceiling no longer covers: the golden is %s (%q), %d launches", got.State,
			got.Detail, h.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// registryBuild is anApplicationRequest whose declaration's build reaches registry.npmjs.org.
func registryBuild(t *testing.T) alloc.GoldenBuildRequest {
	t.Helper()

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

	return req
}
