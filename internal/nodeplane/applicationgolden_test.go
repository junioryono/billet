package nodeplane

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
)

// anApplication is an application a golden build brings up, as the controller names it.
func anApplication(t *testing.T) *nodeapi.GoldenApplication {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	return &nodeapi.GoldenApplication{Declaration: string(raw), Commit: strings.Repeat("a", 40),
		Digest: "sha256:" + strings.Repeat("b", 64), Repository: "acme/web", RepositoryID: 7777}
}

func aBuildToken(repository string) nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: repository,
		Token: nodeapi.NewCredential("ghs_build-delivered"), ExpiresAt: time.Now().Add(time.Hour)}
}

// A BUILD'S TOKEN RIDES ITS BUILD'S POLL ALONE, FOR ITS OWN REPOSITORY, AND AN APPLICATION IS
// NAMED ONLY BY ITS BUILD AND ITS POLLS (#518): anything else is refused before it is
// queued, answered not attempted, quoting no token.
func TestABuildsTokenAndApplicationAreRefusedWhereTheyDoNotBelong(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))

	network := &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}
	app := anApplication(t)
	broken := *app
	broken.Commit = "main"

	fingerprint := "sha256:" + strings.Repeat("c", 64)

	for name, c := range map[string]struct {
		kind       nodeapi.CommandKind
		app        *nodeapi.GoldenApplication
		deliveries []nodeapi.WorkspaceDelivery
		cleared    []nodeapi.ClearedToken
		says       string
	}{
		"a build's token to a workspace's start": {nodeapi.CommandWorkspaceLaunch, nil,
			[]nodeapi.WorkspaceDelivery{aBuildToken("acme/web")}, nil, "rides its poll alone"},
		"a build's token to a deliver": {nodeapi.CommandWorkspaceDeliver, nil,
			[]nodeapi.WorkspaceDelivery{aBuildToken("acme/web")}, nil, "rides its poll alone"},
		"a build's token to the build's launch": {nodeapi.CommandGoldenBuild, app,
			[]nodeapi.WorkspaceDelivery{aBuildToken("acme/web")}, nil, "only a workspace's start"},
		"a workspace's token to a build's poll": {nodeapi.CommandGoldenHeld, app,
			[]nodeapi.WorkspaceDelivery{aToken()}, nil, "rides its poll alone"},
		"another repository's build token": {nodeapi.CommandGoldenHeld, app,
			[]nodeapi.WorkspaceDelivery{aBuildToken("acme/other")}, nil, "to a build of acme/web"},
		"two build tokens": {nodeapi.CommandGoldenHeld, app,
			[]nodeapi.WorkspaceDelivery{aBuildToken("acme/web"), aBuildToken("acme/web")}, nil, "more than one"},
		"a poll naming no application": {nodeapi.CommandGoldenHeld, nil, nil, nil, "names no application"},
		"an application on a workspace's start": {nodeapi.CommandWorkspaceLaunch, app, nil, nil,
			"only a golden build, its poll or its capture"},
		"an application that is refused": {nodeapi.CommandGoldenBuild, &broken, nil, nil,
			"application that is refused"},
		"tokens cleared by a poll": {nodeapi.CommandGoldenHeld, app, nil, []nodeapi.ClearedToken{{Fingerprint: fingerprint}},
			"only an application's capture"},
		"tokens cleared with no application": {nodeapi.CommandGoldenCapture, nil, nil, []nodeapi.ClearedToken{{Fingerprint: fingerprint}},
			"only an application's capture"},
		"a bearer cleared as a fingerprint": {nodeapi.CommandGoldenCapture, app, nil, []nodeapi.ClearedToken{{Fingerprint: "ghs_bearer"}},
			"clears tokens that are refused"},
	} {
		res, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, nodeapi.WorkspaceCommand{Compute: "c1",
			Network: network, Repository: "acme/web", Application: c.app, Deliveries: c.deliveries,
			ClearedTokens: c.cleared}, WorkspaceDispatch{})
		if err != nil || res.OK || !strings.Contains(res.Error, c.says) || res.Workspace == nil ||
			!res.Workspace.NotAttempted {
			t.Errorf("%s = %+v, %v; want it answered not attempted saying %q, before anything is queued", name, res,
				err, c.says)
		}

		if strings.Contains(res.Error, "ghs_") {
			t.Errorf("%s quoted a token: %s", name, res.Error)
		}
	}
}

// AN APPLICATION'S BUILD, ITS POLL CARRYING ITS TOKEN, AND ITS CAPTURE CLEARING TOKENS, GO ONLY
// TO A PROCESS AT THE APPLICATION'S WIRE (VersionApplicationStarts, #518), whatever floor the caller names: an
// older one would build the image alone. At the wire, the poll is handed whole.
func TestAnApplicationsBuildGoesOnlyToAProcessThatBuildsOne(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	app := anApplication(t)
	build := nodeapi.WorkspaceCommand{Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB, Application: app}
	poll := nodeapi.WorkspaceCommand{Compute: "c1", Application: app,
		Deliveries: nodeapi.WorkspaceDeliveries{aBuildToken("acme/web")}}
	capture := nodeapi.WorkspaceCommand{Compute: "c1", Snapshot: "gold-1", Scope: "acme/web", Application: app,
		ClearedTokens: []nodeapi.ClearedToken{{Fingerprint: "sha256:" + strings.Repeat("c", 64), Revoked: true}}}

	send := func(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionApplicationStarts-1, "older")

	for kind, body := range map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandGoldenBuild: build, nodeapi.CommandGoldenHeld: poll, nodeapi.CommandGoldenCapture: capture,
	} {
		answered := send(kind, body)

		if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
			t.Fatalf("a process below the application's wire was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
			t.Fatalf("the %s an older process was not handed answered %+v, want not delivered", kind, res)
		}
	}

	register(nodeapi.VersionApplicationStarts, "current")

	for kind, body := range map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandGoldenBuild: build, nodeapi.CommandGoldenHeld: poll, nodeapi.CommandGoldenCapture: capture,
	} {
		answered := send(kind, body)

		cmd, took, err := p.Poll(t.Context(), "n1", "current")
		if err != nil || !took || cmd.Kind != kind || cmd.Workspace == nil || cmd.Workspace.Application == nil ||
			cmd.Workspace.Application.Commit != app.Commit ||
			(kind == nodeapi.CommandGoldenHeld && (len(cmd.Workspace.Deliveries) != 1 ||
				cmd.Workspace.Deliveries[0].Token.Reveal() != "ghs_build-delivered")) ||
			(kind == nodeapi.CommandGoldenCapture && len(cmd.Workspace.ClearedTokens) != 1) {
			t.Fatalf("a process at the application's wire polled %+v, %t, %v, want the %s whole", cmd, took, err, kind)
		}

		if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("the %s answered %+v", kind, res)
		}
	}
}

// AN APPLICATION'S BUILD NAMING REGISTRIES GOES ONLY TO A PROCESS THAT READS THEM
// (VersionBuildRegistries, #1513), whatever floor its caller names: an older one refuses its
// declaration unread. At the wire it is handed whole.
func TestAnApplicationsBuildNamingRegistriesGoesOnlyToAProcessThatReadsThem(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  registries: [ghcr]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	app := anApplication(t)
	app.Declaration, app.BuildHosts = string(raw), []string{"ghcr.io", "pkg-containers.githubusercontent.com"}
	build := nodeapi.WorkspaceCommand{Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB, Application: app}

	if err := app.Check(); err != nil {
		t.Fatalf("the build's application: %v", err)
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandGoldenBuild, build, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionBuildRegistries-1, "older")

	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the registries' wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the build an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionBuildRegistries, "current")

	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.Application == nil ||
		cmd.Workspace.Application.Declaration != app.Declaration ||
		!slices.Equal(cmd.Workspace.Application.BuildHosts, app.BuildHosts) {
		t.Fatalf("a process at the registries' wire polled %+v, %t, %v, want the build whole", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the build answered %+v", res)
	}
}
