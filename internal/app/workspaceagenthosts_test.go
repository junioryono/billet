package app

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// agentGoldenWorkspace starts a workspace, through a controller configured with omit, from
// a golden recorded as carrying components, and answers the egress its launch carried.
func agentGoldenWorkspace(t *testing.T, components *[]config.ImageComponent,
	omit []config.ImageComponent,
) []string {
	t.Helper()

	ctx := t.Context()

	ctl, a, wire := controllerWith(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"registry.npmjs.org"}},
			OmitAgentHosts: omit}})

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidenceWith(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}, components); err != nil {
		t.Fatalf("RecordGoldenEvidenceWith: %v", err)
	}

	passes(t, ctl, 3)

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "agents", GoldenID: g.ID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 3)

	launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch)
	if launch.Network == nil {
		t.Fatal("the launch carried no network")
	}

	// THE WORKSPACE'S OWN RECORD IS UNCHANGED: the hosts are added at every start, never
	// recorded on it.
	back, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	recorded, err := workspace.ParseNetwork(back.Network)
	if err != nil || slices.Contains(recorded.Allow, "api.anthropic.com") {
		t.Errorf("the workspace's recorded network became %v (%v)", recorded.Allow, err)
	}

	return launch.Network.Allow
}

// A WORKSPACE WHOSE GOLDEN CARRIES A CODING AGENT IS LAUNCHED REACHING ITS VENDOR (#1230): the
// agent's hosts are added outside the configured ceiling; an agent the operator omits adds
// none; and a golden that records no components adds nothing.
func TestAWorkspaceReachesItsGoldensCodingAgentsVendors(t *testing.T) {
	t.Parallel()

	claude := []config.ImageComponent{config.ComponentClaudeCode}

	allow := agentGoldenWorkspace(t, &claude, nil)
	for _, h := range config.AgentHosts(config.ComponentClaudeCode) {
		if !slices.Contains(allow, h) {
			t.Errorf("a workspace whose golden carries claude-code was launched without %s: %v", h, allow)
		}
	}

	if !slices.Contains(allow, "registry.npmjs.org") || slices.Contains(allow, "api.openai.com") {
		t.Errorf("the launch's egress is %v, want the recorded list and claude-code's hosts alone", allow)
	}

	if omitted := agentGoldenWorkspace(t, &claude, claude); slices.Contains(omitted, "api.anthropic.com") {
		t.Errorf("an omitted agent's hosts were added: %v", omitted)
	}

	if none := agentGoldenWorkspace(t, nil, nil); !slices.Equal(none, []string{"registry.npmjs.org"}) {
		t.Errorf("a golden that records no components was launched with %v", none)
	}
}
