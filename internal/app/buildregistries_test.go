package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// requestDeclaringDockerHub records a golden build of acme/web whose declaration names
// build.registries: [docker-hub], past admission.
func (h *appBuild) requestDeclaringDockerHub(t *testing.T) workspace.Golden {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  registries: [docker-hub]\nservices:\n  db: {class: warm, health: compose}\n"))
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

	return g
}

// dockerHubCeiling is a configured network listing Docker Hub's hosts and nothing else.
func dockerHubCeiling() *config.WorkspacesConfig {
	hosts, _ := config.RegistryHosts(config.RegistryDockerHub)

	return &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: hosts}}}
}

// A BUILD NAMING REGISTRIES IS LAUNCHED ONLY ON A NODE THAT REACHES THEM (#1513): one below
// VersionBuildRegistries would refuse its declaration unread, so the golden fails saying why
// and nothing is launched; a build naming none is launched there as before; and one at it is
// launched, its registries within the ceiling.
func TestABuildNamingRegistriesIsLaunchedOnlyWhereTheyAreReached(t *testing.T) {
	t.Parallel()

	below := newAppBuildOver(t, nodeapi.VersionBuildRegistries-1, dockerHubCeiling())
	g := below.requestDeclaringDockerHub(t)

	below.pass(t)

	if got := below.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "names build.registries, and its host's node process speaks wire 86, below the 87") ||
		below.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("registries below the wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			below.wire.count(nodeapi.CommandGoldenBuild))
	}

	plain := newAppBuildOver(t, nodeapi.VersionBuildRegistries-1, dockerHubCeiling())
	g, _ = plain.request(t)

	plain.pass(t)

	if got := plain.golden(t, g.ID); got.State == workspace.GoldenFailed ||
		plain.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Errorf("no registries below the wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			plain.wire.count(nodeapi.CommandGoldenBuild))
	}

	at := newAppBuildOver(t, nodeapi.VersionBuildRegistries, dockerHubCeiling())
	g = at.requestDeclaringDockerHub(t)

	at.pass(t)

	if got := at.golden(t, g.ID); got.State == workspace.GoldenFailed || at.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Errorf("registries at the wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			at.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// A CEILING NARROWED SINCE A BUILD'S ADMISSION FAILS IT AT ITS LAUNCH, its registries held to
// it as they were at admission, and one adding the package managers' hosts still covers Docker
// Hub's.
func TestABuildsRegistriesAreHeldToTheCeilingAtItsLaunch(t *testing.T) {
	t.Parallel()

	narrowed := newAppBuildOver(t, nodeapi.Version, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"registry-1.docker.io"}}}})
	g := narrowed.requestDeclaringDockerHub(t)

	narrowed.pass(t)

	if got := narrowed.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "no longer within server.workspaces.network: build.registries' docker-hub reaches auth.docker.io") ||
		narrowed.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a narrowed ceiling: the golden is %s (%q), %d launches", got.State, got.Detail,
			narrowed.wire.count(nodeapi.CommandGoldenBuild))
	}

	on := true
	packages := newAppBuildOver(t, nodeapi.Version, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressLimited,
			PackageManagers: &on}})
	g = packages.requestDeclaringDockerHub(t)

	packages.pass(t)

	if got := packages.golden(t, g.ID); got.State == workspace.GoldenFailed ||
		packages.wire.count(nodeapi.CommandGoldenBuild) != 1 {
		t.Errorf("a ceiling adding the package managers' hosts: the golden is %s (%q), %d launches", got.State,
			got.Detail, packages.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// A BUILD UNFIT AT ITS HOLD FAILS NAMING WHAT ITS RESOLVER REFUSED (#1513), as its node's
// record says, a registry's host with the registry build.registries would reach it by.
func TestABuildUnfitAtItsHoldFailsNamingWhatItsResolverRefused(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)

	h.launchAndHear(t)
	h.pass(t)

	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild,
		Refused: []string{"production.cloudfront.docker.com", "telemetry.example"}, RefusedIncomplete: true})
	h.pass(t)

	const want = "its guest refused at its hold: build; its build's resolver refused production.cloudfront.docker.com " +
		"(build.registries' docker-hub reaches it), telemetry.example, and more"

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed || got.Detail != want {
		t.Errorf("the golden is %s (%q), want failed saying %q", got.State, got.Detail, want)
	}
}
