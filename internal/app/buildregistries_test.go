package app

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// declaringDockerHub is a golden build of acme/web whose declaration names
// build.registries: [docker-hub].
func declaringDockerHub(t *testing.T) alloc.GoldenBuildRequest {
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

	return req
}

// requestDeclaringDockerHub records declaringDockerHub, past admission.
func (h *appBuild) requestDeclaringDockerHub(t *testing.T) workspace.Golden {
	t.Helper()

	g, _, err := h.a.RequestGoldenBuild(t.Context(), declaringDockerHub(t))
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

// A BUILD NAMING REGISTRIES IS LAUNCHED ONLY ON A NODE THAT REACHES THEM (#1513): it is never
// placed on a host below VersionBuildRegistries, which would refuse its declaration unread; one
// whose host's process is found below it at its launch fails saying why and nothing is
// launched; a build naming none is launched there as before; and one at it is launched, its
// registries within the ceiling.
func TestABuildNamingRegistriesIsLaunchedOnlyWhereTheyAreReached(t *testing.T) {
	t.Parallel()

	unplaced := newAppBuildOver(t, nodeapi.VersionBuildRegistries-1, dockerHubCeiling())

	if _, _, err := unplaced.a.RequestGoldenBuild(t.Context(), declaringDockerHub(t)); !errors.Is(err, alloc.ErrNoCapacity) ||
		!strings.Contains(err.Error(), fmt.Sprintf("no host that builds goldens at wire %d or newer has",
			nodeapi.VersionBuildRegistries)) {
		t.Errorf("a build naming registries with only a host below their wire: RequestGoldenBuild = %v, want "+
			"no capacity", err)
	}

	// PLACED AT THE WIRE, ITS PROCESS FOUND BELOW IT AT ITS LAUNCH: a rollback since.
	below := newAppBuildOver(t, nodeapi.VersionBuildRegistries, dockerHubCeiling())
	g := below.requestDeclaringDockerHub(t)

	below.wire.mu.Lock()
	below.wire.wires[ctlNode] = nodeapi.VersionBuildRegistries - 1
	below.wire.mu.Unlock()

	below.pass(t)

	if got := below.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, fmt.Sprintf("names build.registries, and its host's node process speaks "+
			"wire %d, below the %d", nodeapi.VersionBuildRegistries-1, nodeapi.VersionBuildRegistries)) ||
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

// A BUILD'S REGISTRIES ARE HELD TO THE CEILING AT ITS LAUNCH as at its admission, whatever was
// recorded: one recorded under a ceiling that does not cover them now fails, and one adding
// the package managers' hosts still covers Docker Hub's.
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

	const want = `its guest refused at its hold: build; its build's resolver refused "production.cloudfront.docker.com" ` +
		`(build.registries' docker-hub reaches it), "telemetry.example", and perhaps more`

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed || got.Detail != want {
		t.Errorf("the golden is %s (%q), want failed saying %q", got.State, got.Detail, want)
	}
}

// A BUILD NAMING REGISTRIES IS SENT ONLY AT THE WIRE THAT READS THEM, its launch, its poll and
// its capture each (#1513), whichever process the command reaches; and its launch carries the
// hosts this plane checked, which its node compiles in their place.
func TestABuildNamingRegistriesIsSentOnlyAtTheirWire(t *testing.T) {
	t.Parallel()

	h := newAppBuildOver(t, nodeapi.Version, dockerHubCeiling())
	h.requestDeclaringDockerHub(t)

	h.launchAndHear(t)

	docker, _ := config.RegistryHosts(config.RegistryDockerHub)

	launch := h.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil || !slices.Equal(launch.Application.BuildHosts, docker) {
		t.Fatalf("the build was launched as %+v, want it carrying Docker Hub's hosts", launch)
	}

	if err := launch.Application.Check(); err != nil {
		t.Errorf("the launch's application does not pass its own check: %v", err)
	}

	h.pass(t)
	h.pass(t)

	recorded := h.access.pushed(t, "ghs_build-1")

	h.holdAnswers(held(recorded))
	h.pass(t)

	if h.wire.count(nodeapi.CommandGoldenCapture) != 1 {
		t.Fatalf("the build was captured %d times", h.wire.count(nodeapi.CommandGoldenCapture))
	}

	h.wire.mu.Lock()
	floors := maps.Clone(h.wire.floors)
	h.wire.mu.Unlock()

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandGoldenBuild, nodeapi.CommandGoldenHeld,
		nodeapi.CommandGoldenCapture} {
		if floors[kind] != nodeapi.VersionBuildRegistries {
			t.Errorf("%s was held to wire %d, want %d", kind, floors[kind], nodeapi.VersionBuildRegistries)
		}
	}

	if poll := h.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || poll.Application == nil ||
		len(poll.Application.BuildHosts) != 0 {
		t.Errorf("a poll carried %+v, and only a launch carries the registries' hosts", poll)
	}
}

// A DENY LIST GROWN SINCE A BUILD'S ADMISSION FAILS IT AT ITS LAUNCH, under a full ceiling,
// as its admission would have refused it: a recorded prefix is never launched reaching what
// its operator has since denied.
func TestADenyListGrownSinceAdmissionFailsTheBuildAtItsLaunch(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}}
	h := newAppBuildOver(t, nodeapi.Version, cfg)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  egress: [203.0.113.0/24]\nservices:\n  db: {class: warm, health: compose}\n"))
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
		t.Fatal(err)
	}

	cfg.Network.Deny = []string{"203.0.113.7/32"}

	h.pass(t)

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "203.0.113.0/24 overlaps 203.0.113.7/32") ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a denied prefix: the golden is %s (%q), %d launches", got.State, got.Detail,
			h.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// AN UNFIT BUILD'S FAILURE NEVER NAMES A TOKEN OF THE BUILD'S, carried by an earlier poll and
// lower-cased by its resolver, and its names are held within what the ledger keeps whole:
// eight names at their longest are counted past the first, never cut.
func TestAnUnfitBuildsFailureNamesNoTokenAndFitsTheLedger(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)

	h.access.mu.Lock()
	h.access.body = "REGISTRYBUILDTOKEN"
	h.access.mu.Unlock()

	g, _ := h.request(t)

	h.launchAndHear(t)
	h.pass(t)

	bearer := h.carried()
	if bearer == "" {
		t.Fatal("no poll carried the build's token")
	}

	recorded := h.access.pushed(t, bearer)

	// A LATER POLL CARRIES NONE, and its answer names the token the earlier one did.
	h.holdAnswers(notYet(recorded))
	h.pass(t)

	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, Tokens: []nodeapi.PushedToken{recorded},
		TokenHeld: true, Refused: []string{"x" + strings.ToLower(strings.TrimPrefix(bearer, "ghs_")) + ".attacker.example",
			"a.example"}})
	h.pass(t)

	got := h.golden(t, g.ID)
	if got.State != workspace.GoldenFailed || strings.Contains(strings.ToLower(got.Detail), strings.ToLower(bearer)) ||
		got.Detail != "its guest refused at its hold: build; its build's resolver refused 2 names it does not quote, "+
			"since any could carry a token" {
		t.Errorf("the golden is %s (%q), want it failed naming no token", got.State, got.Detail)
	}

	long := make([]string, nodeapi.MaxHoldRefused)
	for i := range long {
		long[i] = fmt.Sprintf("%d%s.example", i, strings.Repeat("a", 240))
	}

	h = newAppBuild(t, nodeapi.Version)
	g, _ = h.request(t)

	h.launchAndHear(t)
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, Refused: long,
		RefusedIncomplete: true})
	h.pass(t)

	got = h.golden(t, g.ID)
	if want := `its guest refused at its hold: build; its build's resolver refused "` + long[0] +
		`"; and 7 more; and perhaps others`; got.Detail != want {
		t.Errorf("eight long names: the golden says %q, want %q", got.Detail, want)
	}
}

// AFTER A FAILOVER, A TOKEN THIS CONTROLLER DID NOT MINT WAS HANDED TO THE BUILD, and nothing
// here can match its bearer: the failure names a registry's host and counts every other name.
func TestAnUnfitBuildHandedAnotherControllersTokenNamesOnlyRegistries(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)

	h.launchAndHear(t)

	other := nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint("ghs_ANOTHERCONTROLLERS"),
		ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second).UTC()}

	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, TokenHeld: true,
		Tokens:  []nodeapi.PushedToken{other},
		Refused: []string{"anothercontrollers.attacker.example", "production.cloudfront.docker.com"}})
	h.pass(t)

	const want = `its guest refused at its hold: build; its build's resolver refused "production.cloudfront.docker.com" ` +
		"(build.registries' docker-hub reaches it); and 1 name it does not quote, since it could carry a token"

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed || got.Detail != want {
		t.Errorf("the golden is %s (%q), want failed saying %q", got.State, got.Detail, want)
	}
}

// WHERE THE OPERATOR DENIES A NETWORK, A CEILING ADDING THE PACKAGE MANAGERS' HOSTS COVERS NO
// BUILD'S REGISTRY AT ITS LAUNCH (#1513): a deny list added since its admission fails it,
// since a build's guest is on its node's bridge, where the deny list does not reach.
func TestADenyListTakesThePackageManagersCoverAwayAtLaunch(t *testing.T) {
	t.Parallel()

	on := true
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressLimited,
			PackageManagers: &on}}
	h := newAppBuildOver(t, nodeapi.Version, cfg)
	g := h.requestDeclaringDockerHub(t)

	cfg.Network.Deny = []string{"203.0.113.7/32"}

	h.pass(t)

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.HasSuffix(got.Detail, "build.registries' docker-hub reaches registry-1.docker.io, which "+
			"server.workspaces.network.egress does not: allow it (its package_managers covers no build's registry "+
			"while its deny list names a network, which a build's guest is not refused, #1454)") ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a deny list since its admission: the golden is %s (%q), %d launches", got.State, got.Detail,
			h.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// A RECORDED BUILD WHOSE REACH IS PAST A NODE'S BOUND IS FAILED AT ITS LAUNCH, never sent: a
// reader holds a recorded declaration's names to their rules and its reach to nothing, since a
// later billet may name more of a registry's hosts, so the launch holds it by this billet's.
func TestARecordedBuildPastANodesBoundFailsAtItsLaunch(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}}
	h := newAppBuildOver(t, nodeapi.Version, cfg)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	spec.Build.Egress = make([]string, config.MaxEgressEntries)
	for i := range spec.Build.Egress {
		spec.Build.Egress[i] = fmt.Sprintf("h%d.example", i)
	}

	spec.Build.Registries = []config.Registry{config.RegistryECRPublic}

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

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "come to 258 entries, past the 256") || h.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a reach past the bound: the golden is %s (%q), %d launches", got.State, got.Detail,
			h.wire.count(nodeapi.CommandGoldenBuild))
	}
}

// A BUILD WHOSE OWN LIST COVERS EVERY HOST OF A REGISTRY IT NAMES IS LAUNCHED CARRYING THAT
// LIST, never nothing: its node refuses a registries' build carrying no reach (#1513).
func TestABuildWhoseListCoversItsRegistryCarriesItsList(t *testing.T) {
	t.Parallel()

	h := newAppBuildOver(t, nodeapi.Version, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"*.docker.io", "*.docker.com"}}}})

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  egress: [\"*.docker.io\", \"*.docker.com\"]\n  registries: [docker-hub]\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	req := anApplicationRequest(t)
	req.Application = string(encoded)

	if _, _, err := h.a.RequestGoldenBuild(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	h.pass(t)

	launch := h.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil ||
		!slices.Equal(launch.Application.BuildHosts, []string{"*.docker.io", "*.docker.com"}) {
		t.Fatalf("the build was launched as %+v, want it carrying its own list", launch)
	}

	if err := launch.Application.Check(); err != nil {
		t.Errorf("the launch's application does not pass its own check: %v", err)
	}
}

// UNDER A LIMITED CEILING TOO, a build's listed network that its operator's deny list carves
// out of fails at its launch, its deny list grown since admission: a build's guest is on its
// node's bridge, where the deny list a workspace is refused does not reach.
func TestADenyListInsideALimitedCeilingsNetworkFailsTheBuildAtItsLaunch(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"203.0.113.0/24"}}}}
	h := newAppBuildOver(t, nodeapi.Version, cfg)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  egress: [203.0.113.0/24]\nservices:\n  db: {class: warm, health: compose}\n"))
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
		t.Fatal(err)
	}

	cfg.Network.Deny = []string{"203.0.113.7/32"}

	h.pass(t)

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "203.0.113.0/24 overlaps 203.0.113.7/32") ||
		h.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a denied host inside a limited ceiling's network: the golden is %s (%q), %d launches", got.State,
			got.Detail, h.wire.count(nodeapi.CommandGoldenBuild))
	}
}
