package e2e

import (
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// The image a golden boots in these scenarios, and the shape it is built at.
const (
	workspaceImage  = "simulated-golden"
	workspaceVCPU   = 2
	workspaceMemory = 2 * config.GiB
	// workspaceTTL is the lease TTL these stacks run under: short enough that a
	// scenario outlives it many times over, so a workspace that were a lease with a
	// longer TTL would be reaped in front of the test.
	workspaceTTL = 2 * time.Second
)

// workspaceAllow and workspacePorts are the configured network every workspace in these
// scenarios is recorded with and carried to its node with (#976).
var (
	workspaceAllow = []string{"registry.npmjs.org", "*.example.com"}
	workspacePorts = []uint16{3000}
)

// workspaceStackOpts are a wire stack whose node runs the simulated backend over
// host, behind gate, with server.workspaces configured.
func workspaceStackOpts(host *simulated.Host, gate *gatedProvider) []stackOpt {
	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		p, err := simulated.New(deployment, simulated.OnHost(host), simulated.WithLogger(testLogger(t)))
		if err != nil {
			t.Fatalf("simulated.New: %v", err)
		}

		gate.Provider = p

		return gate
	}

	return []stackOpt{
		overTheWire, withBackend(config.ProviderSimulated, build), withLeaseTTL(workspaceTTL),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: workspaceAllow},
					PreviewPorts: workspacePorts},
			}
		}),
	}
}

// workspaceIn reads a workspace, failing the test on a read error.
func workspaceIn(t *testing.T, s *stack, id string) workspace.Workspace {
	t.Helper()

	ws, err := s.alloc.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("read workspace %s: %v", id, err)
	}

	return ws
}

// awaitWorkspace waits until a workspace is in state.
func awaitWorkspace(t *testing.T, s *stack, id string, want workspace.State) workspace.Workspace {
	t.Helper()

	var ws workspace.Workspace

	waitUntil(t, "workspace "+id+" to be "+string(want), func() bool {
		ws = workspaceIn(t, s, id)

		return ws.State == want
	})

	return ws
}

// usedVCPU is what the deployment has committed, leases and workspace computes
// together.
func usedVCPU(t *testing.T, s *stack) int {
	t.Helper()

	u, err := s.alloc.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}

	return u.VCPU
}

// listed reports whether the node's backend lists an instance by name.
func listed(t *testing.T, p provider.Provider, name string) bool {
	t.Helper()

	instances, err := p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	for _, inst := range instances {
		if inst.Name == name {
			return true
		}
	}

	return false
}

// buildGolden builds a golden of acme/test and waits until it is published.
func buildGolden(t *testing.T, s *stack) workspace.Golden {
	t.Helper()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory,
		RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	waitUntil(t, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		return got.State == workspace.GoldenPublished
	})

	got, err := s.alloc.Golden(t.Context(), g.ID)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}

	// AND ITS HOST'S FINGERPRINT, which a workspace of it is placed by.
	waitUntil(t, "the node's fingerprint for "+got.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), got.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == got.Evidence.Fingerprint
	})

	return got
}

// A WORKSPACE LIVES UNTIL ITS OWNER DESTROYS IT, AND ITS CAPACITY COMES BACK ONLY ON
// PROOF ITS COMPUTE IS GONE (#509's done-when).
//
// Built from a golden this deployment's controller admitted and captured, the
// workspace outlives the lease TTL many times over while the reaper and the sweep
// run, and a restart of the whole stack, and stays charged throughout. It is
// suspended (its charge released only once its VMM is proved gone), resumed once
// (and a generation never runs twice), forked onto a fresh branch, and destroyed
// only on request: while the destroy is held open the charge holds.
func TestAWorkspaceLivesUntilItsOwnerDestroysIt(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	opts := workspaceStackOpts(host, gate)

	s := newStack(t, opts...)
	stop := s.run(t)

	golden := buildGolden(t, s)

	if golden.Evidence.Complete() != "" || golden.Evidence.Builder != golden.BuilderCompute {
		t.Fatalf("the published golden's evidence is incomplete or names another builder: %+v", golden.Evidence)
	}

	builder, err := s.alloc.WorkspaceCompute(t.Context(), golden.BuilderCompute)
	if err != nil {
		t.Fatalf("read the builder: %v", err)
	}

	// THE VMM A GOLDEN CAME FROM NEVER RUNS AGAIN: it is proved gone before the
	// golden is published.
	if builder.Phase != workspace.PhaseGone || builder.GoneProof != workspace.ProofTeardownStopped {
		t.Fatalf("the golden was published while its builder was %s (%s)", builder.Phase, builder.GoneProof)
	}

	before := usedVCPU(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "feature-one",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
	first := ws.CurrentCompute
	name := provider.InstanceName(first)

	if got := usedVCPU(t, s); got != before+workspaceVCPU {
		t.Fatalf("a running workspace charges %d vCPU, want %d", got-before, workspaceVCPU)
	}

	// OUTLIVE THE TTL, the reaper and the sweep, several times over.
	baseline := gate.inventoryReads.Load()
	deadline := time.Now().Add(4 * workspaceTTL)

	for time.Now().Before(deadline) {
		time.Sleep(workspaceTTL / 4)
	}

	gate.awaitInventoryRead(t, baseline+1)

	if !listed(t, s.provider, name) {
		t.Fatalf("the workspace's VMM was destroyed without a request")
	}

	if got := workspaceIn(t, s, ws.ID); got.State != workspace.StateRunning || got.CurrentCompute != first {
		t.Fatalf("past %s of lease TTL the workspace is %s on %s, want running on %s", 4*workspaceTTL,
			got.State, got.CurrentCompute, first)
	}

	if got := usedVCPU(t, s); got != before+workspaceVCPU {
		t.Fatalf("past the TTL the workspace charges %d vCPU, want %d", got-before, workspaceVCPU)
	}

	// AND A RESTART OF THE WHOLE STACK: the node recovers what it finds, and a
	// workspace's VMM is neither an orphan nor a job.
	stop()
	s.closeDB()

	s = newStackIn(t, s.dir, s.plane, opts...)
	stop = s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	if err := s.runner.Recover(t.Context()); err != nil {
		t.Fatalf("Recover after the restart: %v", err)
	}

	if !listed(t, s.provider, name) {
		t.Fatalf("the restarted node destroyed a workspace's VMM")
	}

	if got := usedVCPU(t, s); got != before+workspaceVCPU {
		t.Fatalf("after the restart the workspace charges %d vCPU, want %d", got-before, workspaceVCPU)
	}

	if err := host.WriteVolumeFile(ws.Volume, "README.md", "the source's checkout"); err != nil {
		t.Fatalf("write into the workspace's volume: %v", err)
	}

	// SUSPEND, on request: the generation is recorded, the VMM proved gone, and only
	// then is its charge released.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("request suspend: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateSuspended)

	if listed(t, s.provider, name) {
		t.Fatalf("a suspended workspace's VMM still runs")
	}

	if got := usedVCPU(t, s); got != before {
		t.Fatalf("a suspended workspace still charges %d vCPU", got-before)
	}

	gens, err := s.alloc.Generations(t.Context(), ws.ID)
	if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationEligible || gens[0].ID != ws.VolumeHolder {
		t.Fatalf("a suspension left %+v (%v), want one eligible generation holding the volume", gens, err)
	}

	gen := gens[0]

	// RESUME, once.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request resume: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	if ws.CurrentCompute == first {
		t.Fatalf("a resume ran on the compute it was suspended from")
	}

	if got, err := s.alloc.Generation(t.Context(), gen.ID); err != nil || got.State != workspace.GenerationConsumed {
		t.Fatalf("the resumed generation is %+v (%v), want consumed", got, err)
	}

	if content, _, ok := host.VolumeFile(ws.Volume, "README.md"); !ok || content != "the source's checkout" {
		t.Fatalf("the resumed workspace lost its checkout: %q, %v", content, ok)
	}

	// A GENERATION NEVER RUNS TWICE, however a resume is asked again.
	if _, _, err := s.alloc.BeginResume(t.Context(), ws.ID, ws.Epoch); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("a second resume of a running workspace answered %v, want a refusal", err)
	}

	// FORK onto a fresh branch, the source untouched.
	fork, err := ctl.Fork(t.Context(), ws.ID, "feature-two", "", "octocat")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	fork = awaitWorkspace(t, s, fork.ID, workspace.StateRunning)

	content, branch, ok := host.VolumeFile(fork.Volume, "README.md")
	if !ok || content != "the source's checkout" || branch != "billet/feature-two" {
		t.Fatalf("the fork holds %q on branch %q (%v), want the source's checkout on billet/feature-two",
			content, branch, ok)
	}

	if err := host.WriteVolumeFile(fork.Volume, "README.md", "the fork's change"); err != nil {
		t.Fatalf("write into the fork: %v", err)
	}

	if content, _, _ := host.VolumeFile(ws.Volume, "README.md"); content != "the source's checkout" {
		t.Fatalf("a write to the fork reached the source: %q", content)
	}

	// DESTROY, on request, the charge held while the destroy is held open.
	entered, release := gate.holdDestroys()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("the destroy never reached the backend")
	}

	held, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the compute being destroyed: %v", err)
	}

	if !held.Phase.Charged() || workspaceIn(t, s, ws.ID).State != workspace.StateDestroying {
		release()
		t.Fatalf("while its destroy was held open the compute was %s and the workspace %s", held.Phase,
			workspaceIn(t, s, ws.ID).State)
	}

	release()

	awaitWorkspace(t, s, ws.ID, workspace.StateDestroyed)

	gone, err := s.alloc.WorkspaceCompute(t.Context(), held.ID)
	if err != nil || gone.GoneProof != workspace.ProofTeardownStopped {
		t.Fatalf("the destroyed compute was released on %q (%v), want the backend's proof", gone.GoneProof, err)
	}

	if host.HasVolume(ws.Volume) {
		t.Fatalf("a destroyed workspace's volume was left behind")
	}

	// THE FORK IS ITS OWN WORKSPACE, still running and charged.
	if got := workspaceIn(t, s, fork.ID); got.State != workspace.StateRunning {
		t.Fatalf("destroying the source took the fork to %s", got.State)
	}

	if got := usedVCPU(t, s); got != before+workspaceVCPU {
		t.Fatalf("with only the fork left the deployment charges %d vCPU, want %d", got-before, workspaceVCPU)
	}
}

// A DESTROY THE BACKEND ONLY REQUESTED KEEPS THE CHARGE: the compute stays stopping
// and charged, and is released when a later answer proves it gone.
func TestARequestedTeardownKeepsAWorkspaceCharged(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	before := usedVCPU(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "requested",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	gate.requestOnly(true)

	if err := s.scheduler.Workspaces().Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	waitUntil(t, "the compute to be asked to stop", func() bool {
		c, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)

		return err == nil && c.Phase == workspace.PhaseStopping
	})

	// SEVERAL MORE PASSES, each answered "requested".
	baseline := gate.requested.Load()
	waitUntil(t, "the destroy to be asked again", func() bool { return gate.requested.Load() >= baseline+3 })

	c, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if c.Phase != workspace.PhaseStopping || usedVCPU(t, s) != before+workspaceVCPU {
		t.Fatalf("a teardown only requested released the compute: %s, %d vCPU charged", c.Phase,
			usedVCPU(t, s)-before)
	}

	gate.requestOnly(false)

	awaitWorkspace(t, s, ws.ID, workspace.StateDestroyed)

	if got := usedVCPU(t, s); got != before {
		t.Fatalf("a destroyed workspace still charges %d vCPU", got-before)
	}
}

// A WORKSPACE WHOSE HOST RESTARTED UNDER IT NEEDS RECOVERY, AND ITS CHARGE COMES BACK
// ON THE HOST'S OWN PROOF: two positive findings that its VMM is not there, across
// the grace, and nothing destroyed to learn it.
func TestAWorkspaceWhoseVMMVanishedNeedsRecovery(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	before := usedVCPU(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "vanished",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
	compute := ws.CurrentCompute

	restarted := time.Now()

	host.Restart()

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateNeedsRecovery)

	// NOT ON THE FIRST ABSENCE: the second must be the grace (a second here) after it.
	if waited := time.Since(restarted); waited < time.Second {
		t.Fatalf("the vanished compute was released %s after its VMM went, inside the one-second grace", waited)
	}

	c, err := s.alloc.WorkspaceCompute(t.Context(), compute)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if c.Phase != workspace.PhaseGone || c.GoneProof != workspace.ProofInventoryAbsent {
		t.Fatalf("the vanished compute is %s on %q, want gone on the host's absence", c.Phase, c.GoneProof)
	}

	if got := usedVCPU(t, s); got != before {
		t.Fatalf("a vanished workspace still charges %d vCPU", got-before)
	}

	if ws.Recovery == "" {
		t.Fatalf("a workspace that needs recovery says nothing about why")
	}
}
