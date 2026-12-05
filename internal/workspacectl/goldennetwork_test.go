package workspacectl

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	netHost        = "fc-1"
	netStore       = "ceph:fsid/pool"
	netImage       = "ubuntu-2404-x64@verified"
	netHolder      = "incarnation-one"
	netDeployment  = "deployment-under-test"
	netFingerprint = "sha256:fingerprint"
	netRepository  = "acme/test"
	netRepoID      = 7777
)

// countingAccess proves every owner of acme/test able to write, by fixed ids, and counts
// what it was asked, so a test can say GitHub was never reached.
type countingAccess struct {
	WriteAccess

	resolved atomic.Int64
	proved   atomic.Int64
	read     atomic.Int64

	// golden is what the repository's declaration reads as; goldenErr, when set, is
	// answered instead. Its zero value is a repository proved to hold none.
	mu        sync.Mutex
	golden    github.GoldenFile
	goldenErr error
	refs      []string
}

func (a *countingAccess) ResolveRepository(context.Context, string) (int64, error) {
	a.resolved.Add(1)

	return netRepoID, nil
}

func (a *countingAccess) ReadGoldenFile(_ context.Context, _, ref string) (github.GoldenFile, error) {
	a.read.Add(1)

	a.mu.Lock()
	defer a.mu.Unlock()

	a.refs = append(a.refs, ref)

	if a.goldenErr != nil {
		return github.GoldenFile{}, a.goldenErr
	}

	file := a.golden
	if file.RepositoryID == 0 {
		file.RepositoryID = netRepoID
	}

	return file, nil
}

func (a *countingAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	a.proved.Add(1)

	return alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: netRepoID}, nil
}

// networkHarness is a ledger with one Firecracker host that builds goldens and runs
// workspaces, and the controller's request side over it, configured with ceiling.
type networkHarness struct {
	db     *state.DB
	a      *alloc.Allocator
	epoch  int64
	cfg    *config.WorkspacesConfig
	access *countingAccess
	req    *Requests
}

func newNetworkHarness(t *testing.T, ceiling workspace.Network) *networkHarness {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
		GoldenStore: netStore,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	cfg := &config.WorkspacesConfig{
		GoldenImages: []string{netImage}, MaxVCPU: 4, MaxMemory: 8 * config.GiB,
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: ceiling.Allow},
			PreviewPorts: ceiling.PreviewPorts},
	}

	access := &countingAccess{}

	req, err := NewRequests(a, cfg, WithWriteAccess(access))
	if err != nil {
		t.Fatalf("NewRequests: %v", err)
	}

	return &networkHarness{db: db, a: a, epoch: epoch, cfg: cfg, access: access, req: req}
}

// publish builds a golden of acme/test declaring network (nil for none) through the
// request side, and carries it through every step the controller takes until it is
// published with its host's fingerprint recorded.
func (h *networkHarness) publish(t *testing.T, network *workspace.Network) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{
		Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Network: network,
	}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := h.a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(ctx, b.ID, next, netHolder, netDeployment, workspace.GoldenEvidence{
			Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: netFingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(ctx, g.ID)
	}

	if err == nil {
		err = h.a.RecordNodeFingerprint(ctx, netHost, h.epoch, netImage, netFingerprint)
	}

	if err != nil {
		t.Fatalf("publish the golden: %v", err)
	}

	got, err := h.a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return got
}

// create asks for a workspace of acme/test from golden, naming network (nil for none).
func (h *networkHarness) create(t *testing.T, name, golden string, network *workspace.Network,
) (workspace.Workspace, error) {
	t.Helper()

	return h.req.Create(t.Context(), CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: netRepository, Name: name, GoldenID: golden,
		By: "test", Network: network,
	})
}

// recorded is the network the ledger recorded on workspace id.
func (h *networkHarness) recorded(t *testing.T, id string) workspace.Network {
	t.Helper()

	ws, err := h.a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	n, err := workspace.ParseNetwork(ws.Network)
	if err != nil {
		t.Fatalf("the recorded network %q does not read: %v", ws.Network, err)
	}

	return n
}

func sameNetwork(got, want workspace.Network) bool {
	return slices.Equal(got.Allow, want.Allow) && slices.Equal(got.PreviewPorts, want.PreviewPorts)
}

// ceiling is the configured network every harness here starts with.
var ceiling = workspace.Network{
	Allow: []string{"registry.npmjs.org", "*.example.com"}, PreviewPorts: []uint16{3000, 3001, 3002},
}

// A WORKSPACE CREATED FROM A GOLDEN THAT DECLARES A NETWORK, NAMING NONE OF ITS OWN, IS
// RECORDED WITH THE GOLDEN'S (#1013), not the configured one.
func TestAWorkspaceTakesItsGoldensDefaultNetwork(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	declared := workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}}
	g := h.publish(t, &declared)

	ws, err := h.create(t, "inherits", g.ID, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := h.recorded(t, ws.ID); !sameNetwork(got, declared) {
		t.Fatalf("a workspace naming no network was recorded with %+v, want its golden's %+v", got, declared)
	}

	// AND THE NEWEST GOLDEN, CHOSEN FOR A CREATE NAMING NONE, IS READ THE SAME WAY.
	ws, err = h.create(t, "newest", "", nil)
	if err != nil {
		t.Fatalf("Create naming no golden: %v", err)
	}

	if got := h.recorded(t, ws.ID); !sameNetwork(got, declared) {
		t.Fatalf("a workspace of the newest golden was recorded with %+v, want its golden's %+v", got, declared)
	}
}

// A REQUEST'S NETWORK REPLACES THE GOLDEN'S WHOLE, narrower or wider, so long as the
// configured one covers it: nothing of the golden's is merged in.
func TestARequestsNetworkReplacesTheGoldensWhole(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	g := h.publish(t, &workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}})

	for name, asked := range map[string]workspace.Network{
		"narrower": {Allow: []string{}, PreviewPorts: []uint16{}},
		"wider":    {Allow: []string{"*.example.com"}, PreviewPorts: []uint16{3001, 3002}},
	} {
		ws, err := h.create(t, name, g.ID, &asked)
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		if got := h.recorded(t, ws.ID); !sameNetwork(got, asked) {
			t.Fatalf("a %s request was recorded with %+v, want exactly its own %+v", name, got, asked)
		}
	}
}

// A GOLDEN THAT DECLARES NO NETWORK LEAVES ITS WORKSPACES THE CONFIGURED ONE, as before.
func TestAGoldenDeclaringNoNetworkLeavesTheConfiguredOne(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	g := h.publish(t, nil)

	if g.Network != "" {
		t.Fatalf("a golden built naming no network recorded %q", g.Network)
	}

	ws, err := h.create(t, "configured", g.ID, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := h.recorded(t, ws.ID); !sameNetwork(got, ceiling) {
		t.Fatalf("a workspace of a golden declaring none was recorded with %+v, want the configured %+v", got,
			ceiling)
	}
}

// A GOLDEN'S DEFAULT THE CONFIGURED NETWORK NO LONGER COVERS REFUSES THE CREATE, and records
// nothing: a narrowed configuration reaches every workspace created after it, and the
// golden's default is never narrowed in silence.
func TestAGoldensDefaultWiderThanTheConfigurationNowIsRefused(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	g := h.publish(t, &workspace.Network{Allow: []string{"*.example.com"}, PreviewPorts: []uint16{3001}})

	// THE CONFIGURATION NARROWED SINCE THE BUILD: its port is no longer named.
	h.cfg.Network.PreviewPorts = []uint16{3000}

	_, err := h.create(t, "refused", g.ID, nil)
	if !errors.Is(err, alloc.ErrWorkspaceRefused) || !errors.Is(err, ErrGoldenNetworkWider) {
		t.Fatalf("a create taking a default wider than the configuration answered %v, want ErrWorkspaceRefused "+
			"and ErrGoldenNetworkWider", err)
	}

	// THE GOLDEN'S DEFAULT WAS READ ONLY ONCE ITS OWNER WAS PROVED.
	if n := h.access.proved.Load(); n != 1 {
		t.Fatalf("a create refused for its golden's default proved its owner %d times, want once, before", n)
	}

	open, err := h.a.Workspaces(t.Context(), true, 10)
	if err != nil {
		t.Fatalf("Workspaces: %v", err)
	}

	if len(open) != 0 {
		t.Fatalf("a refused create recorded %d workspaces", len(open))
	}

	// A REQUEST NAMING ITS OWN, within the configuration as it is now, is not refused for
	// the golden's: its network replaces the golden's.
	asked := workspace.Network{Allow: []string{}, PreviewPorts: []uint16{3000}}

	ws, err := h.create(t, "own", g.ID, &asked)
	if err != nil {
		t.Fatalf("a create naming its own network within the configuration: %v", err)
	}

	if got := h.recorded(t, ws.ID); !sameNetwork(got, asked) {
		t.Fatalf("recorded %+v, want %+v", got, asked)
	}
}

// A GOLDEN'S DEFAULT NETWORK THE CONFIGURATION DOES NOT COVER, OR NO NODE COULD APPLY, IS
// REFUSED BEFORE GITHUB IS ASKED, and nothing is recorded or charged.
func TestAGoldensNetworkOutsideTheConfigurationIsRefusedBeforeGitHub(t *testing.T) {
	t.Parallel()

	for name, network := range map[string]workspace.Network{
		"an entry not covered": {Allow: []string{"evil.example.org"}, PreviewPorts: []uint16{}},
		"a port not named":     {Allow: []string{}, PreviewPorts: []uint16{8080}},
		"no node could apply":  {Allow: []string{"not a name!"}, PreviewPorts: []uint16{}},
		// A PORT NAMED TWICE, both covered: only the network's own check refuses it.
		"a port named twice": {Allow: []string{}, PreviewPorts: []uint16{3000, 3000}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newNetworkHarness(t, ceiling)

			_, err := h.req.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
				Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
				Network: &network,
			}, DeclarationRead{})
			if !errors.Is(err, alloc.ErrWorkspaceRefused) {
				t.Fatalf("BuildGolden answered %v, want ErrWorkspaceRefused", err)
			}

			if n := h.access.resolved.Load(); n != 0 {
				t.Fatalf("GitHub was asked %d times about a build refused for its network", n)
			}

			goldens, err := h.a.Goldens(t.Context(), true, 10)
			if err != nil {
				t.Fatalf("Goldens: %v", err)
			}

			if len(goldens) != 0 {
				t.Fatalf("a refused build recorded %d goldens", len(goldens))
			}
		})
	}
}

// A BUILD THE LEDGER WOULD REFUSE IS REFUSED BEFORE GITHUB IS ASKED: a scope GitHub could not
// name, nobody asking, or a golden that is no repository's.
func TestABuildTheLedgerWouldRefuseIsRefusedBeforeGitHub(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]alloc.GoldenBuildRequest{
		"a scope GitHub could not name": {Scope: "acme/web?", RequestedBy: "test"},
		"nobody asking":                 {Scope: netRepository, RequestedBy: " "},
		"a browser golden":              {Kind: workspace.GoldenBrowser, Scope: netRepository, RequestedBy: "test"},
	} {
		h := newNetworkHarness(t, ceiling)
		req.Image, req.VCPU, req.Memory = netImage, 2, 4*config.GiB

		if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, req, DeclarationRead{}); !errors.Is(err, alloc.ErrWorkspaceRefused) {
			t.Errorf("%s: AdmitGoldenBuild = %v, want ErrWorkspaceRefused", name, err)
		}

		if n := h.access.resolved.Load(); n != 0 {
			t.Errorf("%s: GitHub was asked %d times", name, n)
		}
	}
}

// A BUILD NOTHING CAN NAME THE REPOSITORY OF IS REFUSED: no target's workspaces App to ask.
func TestABuildWithNoWorkspacesAppIsRefused(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	_, err := AdmitGoldenBuild(t.Context(), h.cfg, nil, alloc.GoldenBuildRequest{
		Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	}, DeclarationRead{})
	if !errors.Is(err, alloc.ErrWorkspaceRefused) || !errors.Is(err, ErrNoWriteProof) {
		t.Fatalf("AdmitGoldenBuild with no workspaces App = %v, want ErrWorkspaceRefused and ErrNoWriteProof", err)
	}
}

// THE NETWORK ADMITTED IS THE ONE RECORDED: nothing the caller still holds changes it after
// the admission judged it.
func TestTheAdmittedNetworkIsTheOneRecorded(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	asked := &workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}}

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, alloc.GoldenBuildRequest{
		Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test", Network: asked,
	}, DeclarationRead{})
	if err != nil {
		t.Fatalf("AdmitGoldenBuild: %v", err)
	}

	asked.PreviewPorts[0], asked.Allow[0] = 8080, "evil.example.org"

	g, _, err := h.a.RequestGoldenBuild(t.Context(), admitted)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	got, err := workspace.ParseNetwork(g.Network)
	if err != nil || got.PreviewPorts[0] != 3000 || got.Allow[0] != "registry.npmjs.org" {
		t.Fatalf("the recorded network is %+v (%v), want the one admitted", got, err)
	}
}

// A CREATE'S OWN NETWORK OUTSIDE THE CONFIGURATION IS STILL REFUSED BEFORE GITHUB IS ASKED,
// whatever its golden declares.
func TestARequestsNetworkOutsideTheConfigurationIsRefusedBeforeGitHub(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	g := h.publish(t, &workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}})

	for name, asked := range map[string]workspace.Network{
		"a port not named":   {Allow: []string{}, PreviewPorts: []uint16{8080}},
		"a port named twice": {Allow: []string{}, PreviewPorts: []uint16{3000, 3000}},
	} {
		_, err := h.create(t, "outside", g.ID, &asked)
		if !errors.Is(err, alloc.ErrWorkspaceRefused) {
			t.Fatalf("%s: Create answered %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if n := h.access.proved.Load(); n != 0 {
		t.Fatalf("GitHub was asked %d times about a create refused for its network", n)
	}
}

// A GOLDEN'S DEFAULT THE LEDGER CANNOT READ IS COULD-NOT-TELL, never the configured network
// in its place and never a refusal: a create taking it answers the ledger's fault, and
// records nothing.
func TestAnUnreadableGoldenNetworkIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	g := h.publish(t, &workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}})

	// WHAT NO BILLET WRITES, staged as a ledger fault would leave it.
	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET network = '{"allow":' WHERE id = ?`, g.ID)

		return err
	}); err != nil {
		t.Fatalf("stage an unreadable network: %v", err)
	}

	_, err := h.create(t, "unread", g.ID, nil)
	if err == nil || errors.Is(err, alloc.ErrWorkspaceRefused) || errors.Is(err, ErrGoldenNetworkWider) {
		t.Fatalf("a create taking an unreadable default answered %v, want could-not-tell", err)
	}

	open, err := h.a.Workspaces(t.Context(), true, 10)
	if err != nil {
		t.Fatalf("Workspaces: %v", err)
	}

	if len(open) != 0 {
		t.Fatalf("a create that could not tell its network recorded %d workspaces", len(open))
	}

	for _, raw := range []string{"{", `{"allow":["registry.npmjs.org"]}`, `{"allow":["not a name!"],"preview_ports":[]}`} {
		_, err := h.req.resolveNetwork(nil, workspace.Golden{ID: "g1", Network: raw})
		if err == nil || errors.Is(err, alloc.ErrWorkspaceRefused) || errors.Is(err, ErrGoldenNetworkWider) {
			t.Errorf("a golden network %q resolved with %v, want could-not-tell", raw, err)
		}
	}
}

// A GOLDEN'S DEFAULT NETWORK CARRIES ITS LEVEL (#1320): a full one is admitted under a full
// configuration and recorded as full, and refused before GitHub is asked under a limited one,
// which it reaches further than.
func TestAGoldensLevelIsAdmittedAndRecorded(t *testing.T) {
	t.Parallel()

	full := &workspace.Network{Allow: []string{}, PreviewPorts: []uint16{3000}, Level: config.EgressFull}
	build := alloc.GoldenBuildRequest{
		Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test", Network: full,
	}

	limited := newNetworkHarness(t, ceiling)

	if _, err := AdmitGoldenBuild(t.Context(), limited.cfg, limited.access, build, DeclarationRead{}); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "reaches further than") {
		t.Errorf("a full golden under a limited configuration answered %v, want refused", err)
	}

	if n := limited.access.resolved.Load(); n != 0 {
		t.Errorf("a full golden under a limited configuration asked GitHub %d times", n)
	}

	h := newNetworkHarness(t, ceiling)
	h.cfg.Network.Level = config.EgressFull

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, build, DeclarationRead{})
	if err != nil {
		t.Fatalf("a full golden under a full configuration: %v", err)
	}

	g, _, err := h.a.RequestGoldenBuild(t.Context(), admitted)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if got, err := workspace.ParseNetwork(g.Network); err != nil || got.Level != config.EgressFull ||
		len(got.Allow) != 0 {
		t.Errorf("the golden recorded %+v (%v), want its level full", got, err)
	}
}

// A BUILD NAMES NO NETWORK EVERY WORKSPACE IS REFUSED (#1320, #1513): its tap is a bridge
// guest's, which no deny list or host-network refusal reaches, so at every level a prefix the
// deny list overlaps is refused, under a full ceiling one an internal range overlaps too, and one
// apart from both is not. Under a limited ceiling an internal prefix is the operator's list's to
// allow, a build's own refusals being #1454's.
func TestABuildNamesNoRefusedNetwork(t *testing.T) {
	t.Parallel()

	full := workspace.Network{Level: config.EgressFull}
	deny := []string{"203.0.113.7/32"}

	for egress, want := range map[string]string{
		"203.0.113.0/24": "overlaps 203.0.113.7/32",
		"10.9.0.0/16":    "overlaps 10.0.0.0/8",
		"0.0.0.0/1":      "overlaps 10.0.0.0/8",
	} {
		if err := buildWithinRefusals([]string{egress}, full, deny); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a build naming %s under a full ceiling answered %v, want refused saying %q", egress, err, want)
		}
	}

	if err := buildWithinRefusals([]string{"198.18.0.0/24", "registry.npmjs.org"}, full, deny); err != nil {
		t.Errorf("a build naming nothing refused answered %v", err)
	}

	limited := workspace.Network{Level: config.EgressLimited}

	// UNDER A LIMITED CEILING the deny list holds as well: its list may allow a network the deny
	// list carves a host out of.
	if err := buildWithinRefusals([]string{"203.0.113.0/24"}, limited, deny); err == nil ||
		!strings.Contains(err.Error(), "overlaps 203.0.113.7/32") {
		t.Errorf("a denied host inside a limited ceiling's network answered %v, want it refused", err)
	}

	if err := buildWithinRefusals([]string{"198.51.100.0/24", "10.9.0.0/16"}, limited, deny); err != nil {
		t.Errorf("a limited build naming nothing denied answered %v, want it left to its ceiling's list", err)
	}
}
