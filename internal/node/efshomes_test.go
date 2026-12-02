package node

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// efsWhere is where efsTestHomes says its homes are.
const efsWhere = "efs us-west-2 fs-0123456789abcdef0"

// efsTestTunnel is a tunnel that carries nothing: what is served is the test's to see.
type efsTestTunnel struct{ name string }

func (*efsTestTunnel) Carry(context.Context, net.Listener) error { return nil }

func (*efsTestTunnel) Carrying(net.Listener) bool { return true }

// efsTestHomes is an EFS attacher that answers an nfs home carried by a tunnel of the
// compute's own, and records what it was asked.
type efsTestHomes struct {
	mu        sync.Mutex
	tunnels   map[string]*efsTestTunnel
	attached  []agentauth.HomeRequest
	renewed   []string
	committed []string
	detached  []string
	// released are the tunnels a renewal made and let go of; commitErr fails every
	// commit, the made tunnel's among them.
	released  []string
	commitErr error
	// probed are the homes a probe was asked with, and probeAnswer what it answers.
	probed      []agentauth.EFSHome
	probeAnswer []nodeapi.HomeProbeTarget
	// noTunnel answers a home with no tunnel; renewErr fails every renewal.
	noTunnel bool
	renewErr error
}

func (h *efsTestHomes) Where(context.Context) (string, error) { return efsWhere, nil }

// Probe answers each mount target the home names with probeOutcome, or every target
// reached; probeAnswer, when set, answers in its place.
func (h *efsTestHomes) Probe(_ context.Context, home agentauth.EFSHome) ([]nodeapi.HomeProbeTarget, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.probed = append(h.probed, home)

	if h.probeAnswer != nil {
		return h.probeAnswer, nil
	}

	out := make([]nodeapi.HomeProbeTarget, 0, len(home.MountTargets))
	for _, t := range home.MountTargets {
		out = append(out, nodeapi.HomeProbeTarget{Target: t.String(), Outcome: nodeapi.ProbeReached})
	}

	return out, nil
}

func (h *efsTestHomes) answer(compute string) HomeAttachment {
	if h.tunnels == nil {
		h.tunnels = map[string]*efsTestTunnel{}
	}

	t := h.tunnels[compute]
	made := t == nil

	if made {
		t = &efsTestTunnel{name: compute}
		h.tunnels[compute] = t
	}

	att := HomeAttachment{Made: made, Release: func() error {
		h.mu.Lock()
		defer h.mu.Unlock()

		h.released = append(h.released, compute)
		delete(h.tunnels, compute)

		return nil
	}, Guest: agentauth.GuestHome{Kind: agentauth.HomeKindNFS,
		NFS: &agentauth.NFSHome{Port: agentauth.NFSPort, FileSystem: "fs-0123456789abcdef0",
			AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}}, Tunnel: t, Where: efsWhere}
	if h.noTunnel {
		att.Tunnel = nil
	}

	return att
}

func (h *efsTestHomes) Attach(_ context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.attached = append(h.attached, req)

	return h.answer(compute), nil
}

func (h *efsTestHomes) Renew(_ context.Context, compute string, _ agentauth.HomeRequest) (HomeAttachment, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.renewErr != nil {
		return HomeAttachment{}, h.renewErr
	}

	h.renewed = append(h.renewed, compute)

	att := h.answer(compute)

	// A RENEWAL IS STAGED, as the EFS attacher's is: a held tunnel's credential, and a made
	// one's expiry.
	att.Commit = func() error {
		h.mu.Lock()
		defer h.mu.Unlock()

		if h.commitErr != nil {
			return h.commitErr
		}

		h.committed = append(h.committed, compute)

		return nil
	}

	return att, nil
}

func (h *efsTestHomes) Detach(_ context.Context, compute string, _ agentauth.HomeRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.detached = append(h.detached, compute)
	delete(h.tunnels, compute)

	return nil
}

// forget is a node process restarted: it holds no tunnel.
func (h *efsTestHomes) forget() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.tunnels = nil
}

// homeServingHost is a launching host that serves running workspaces' nfs homes,
// recording what it was asked to serve.
type homeServingHost struct {
	*launchingHost

	served []string
	tunnel []provider.HomeTunnel
	home   []agentauth.GuestHome
	// serveErr refuses every serve.
	serveErr error
}

func (h *homeServingHost) ServeWorkspaceHome(_ context.Context, instance, workspace string, home agentauth.GuestHome,
	t provider.HomeTunnel,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.serveErr != nil {
		return h.serveErr
	}

	h.served = append(h.served, instance+" "+workspace)
	h.tunnel = append(h.tunnel, t)
	h.home = append(h.home, home)

	return nil
}

// efsRunner is a launching runner that attaches EFS homes through homes, its backend
// serving them, recording its homes in a directory of the test's.
func efsRunner(t *testing.T, homes HomeAttacher) (*Runner, *homeServingHost) {
	t.Helper()

	host := &homeServingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
		kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil,
		WithHomes(map[string]HomeAttacher{config.HomesEFS: homes}, filepath.Join(t.TempDir(), "homes"))), host
}

// anEFSHomeDelivery is an owner's EFS home as the plane delivers it, under a credential
// whose access key is key.
func anEFSHomeDelivery(key string) nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		EFS: &nodeapi.EFSHomeDelivery{FileSystem: "fs-0123456789abcdef0", Region: "us-west-2",
			AccessPoint: "fsap-0123456789abcdef0",
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" +
				"fsap-0123456789abcdef0",
			MountTargets: []string{"10.2.0.10", "10.2.1.10"}, UID: 1_000_000_001, AccessKeyID: key,
			SecretAccessKey: nodeapi.NewCredential("secretEXAMPLE"), SessionToken: nodeapi.NewCredential("tokenEXAMPLE"),
			ExpiresAt: time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)}}}
}

// aDeliverOf is a deliver to cmd's running workspace carrying deliveries.
func aDeliverOf(cmd nodeapi.WorkspaceCommand, deliveries ...nodeapi.WorkspaceDelivery) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: cmd.Compute, Workspace: cmd.Workspace, Repository: cmd.Repository,
		Provider: cmd.Provider, Deliveries: deliveries}
}

// A START CARRYING AN EFS HOME IS STARTED WITH AN NFS HOME ITS GUEST MOUNTS ON ITS OWN
// GATEWAY (#1178): the attacher is handed the access point, its mount targets and the
// credential as the plane sent them; the backend is handed the home and its tunnel; and
// the guest's egress reaches no storage network for it.
func TestAWorkspaceIsStartedWithItsOwnersEFSHome(t *testing.T) {
	t.Parallel()

	homes := &efsTestHomes{}
	r, host := efsRunner(t, homes)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
		t.Fatalf("a launch with an EFS home answered %+v (%s)", res.Workspace, res.Error)
	}

	if len(homes.attached) != 1 {
		t.Fatalf("the attacher was asked %d homes", len(homes.attached))
	}

	got := homes.attached[0].EFS

	switch {
	case got == nil:
		t.Fatal("the attacher was asked a home with no access point or credential")
	case got.AccessPoint != "fsap-0123456789abcdef0" || got.UID != 1_000_000_001 || got.AccessKeyID != "ASIAEXAMPLEEXAMPLE01" ||
		got.SecretAccessKey.Reveal() != "secretEXAMPLE" || got.SessionToken.Reveal() != "tokenEXAMPLE":
		t.Errorf("the attacher was asked %v, not the home the plane sent", got)
	case !slices.Equal(got.MountTargets, []netip.Addr{netip.MustParseAddr("10.2.0.10"),
		netip.MustParseAddr("10.2.1.10")}):
		t.Errorf("the attacher was asked mount targets %v, in another order than the plane's", got.MountTargets)
	}

	specs := host.specs()
	if len(specs) != 1 {
		t.Fatalf("launched %d specs", len(specs))
	}

	d := specs[0].Workspace.Deliveries

	switch {
	case d.Home == nil || d.Home.Kind != agentauth.HomeKindNFS || d.Home.NFS == nil:
		t.Errorf("the spec carries the home %v, not an nfs one", d.Home)
	case d.HomeTunnel != provider.HomeTunnel(homes.tunnels[cmd.Compute]):
		t.Errorf("the spec carries the tunnel %v, not the compute's", d.HomeTunnel)
	case len(specs[0].Egress.Storage()) > 0:
		t.Errorf("an nfs home gave the guest's egress the storage network %v", specs[0].Egress.Storage())
	}
}

// AN NFS HOME CARRIED BY NO TUNNEL IS NO HOME ITS GUEST COULD REACH, and the start is
// asked again rather than launched with it.
func TestAnNFSHomeWithNoTunnelStartsNothing(t *testing.T) {
	t.Parallel()

	r, host := efsRunner(t, &efsTestHomes{noTunnel: true})

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "carried by no tunnel") {
		t.Fatalf("a start whose nfs home has no tunnel answered %+v (%s), want it refused", res.Workspace, res.Error)
	}

	if specs := host.specs(); len(specs) != 0 {
		t.Errorf("the backend was asked %d starts", len(specs))
	}
}

// A DELIVER RENEWS A RUNNING COMPUTE'S EFS HOME AND HAS ITS BACKEND SERVE THE TUNNEL
// (#1177): after a start this node recorded, for the same owner, the attacher renews it
// and the backend is handed the compute's tunnel for the instance and its workspace.
func TestADeliverRenewsAnEFSHomeAndServesItsTunnel(t *testing.T) {
	t.Parallel()

	homes := &efsTestHomes{}
	r, host := efsRunner(t, homes)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
		t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
	}

	deliver := aDeliverOf(cmd, anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02"))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, deliver, false); !res.OK {
		t.Fatalf("a deliver renewing the home answered %+v (%s)", res.Workspace, res.Error)
	}

	if !slices.Equal(homes.renewed, []string{cmd.Compute}) || !slices.Equal(homes.committed, []string{cmd.Compute}) {
		t.Errorf("renewed %v and committed %v, want the compute's home once each", homes.renewed, homes.committed)
	}

	want := provider.InstanceName(cmd.Compute) + " " + cmd.Workspace
	if !slices.Equal(host.served, []string{want}) || host.tunnel[0] != provider.HomeTunnel(homes.tunnels[cmd.Compute]) ||
		host.home[0].NFS == nil || host.home[0].NFS.AccessPoint != "fsap-0123456789abcdef0" {
		t.Errorf("the backend served %v with %v, want the compute's tunnel for %s", host.served, host.tunnel, want)
	}
}

// A DELIVER GIVES NO HOME THIS NODE NEVER RECORDED GIVING: no record for the compute,
// another owner's home, a renewal that fails, and a node whose backend never renews are
// each refused, and nothing is served.
func TestADeliverGivesNoHomeThisNodeNeverGave(t *testing.T) {
	t.Parallel()

	t.Run("no record", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, aDeliverOf(aLaunch(),
			anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02")), false)
		if res.OK || !strings.Contains(res.Error, "never recorded giving it") {
			t.Errorf("a renewal with no record answered %+v (%s)", res.Workspace, res.Error)
		}

		if len(homes.renewed) > 0 || len(host.served) > 0 {
			t.Errorf("renewed %v and served %v for a compute this node gave nothing", homes.renewed, host.served)
		}
	})

	t.Run("another owner", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		cmd := aLaunch()
		cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
			t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
		}

		other := anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02")
		other.Home.Owner.User = 8

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, aDeliverOf(cmd, other), false)
		if res.OK || !strings.Contains(res.Error, "another owner's home") {
			t.Errorf("a renewal of another owner's home answered %+v (%s)", res.Workspace, res.Error)
		}

		if len(homes.renewed) > 0 || len(host.served) > 0 {
			t.Errorf("renewed %v and served %v for another owner's home", homes.renewed, host.served)
		}
	})

	t.Run("another node's record", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		if err := r.holdHomeRecords(); err != nil {
			t.Fatal(err)
		}

		cmd := aLaunch()
		foreign := `{"compute":"` + cmd.Compute + `","node":"other-host","backend":"efs","org":42,"user":7,` +
			`"where":"` + efsWhere + `"}`

		if err := os.WriteFile(filepath.Join(r.homeRecords, cmd.Compute+".json"), []byte(foreign), 0o600); err != nil {
			t.Fatal(err)
		}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, aDeliverOf(cmd,
			anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02")), false)
		if res.OK || !strings.Contains(res.Error, "another node recorded giving it") {
			t.Errorf("a renewal over another node's record answered %+v (%s)", res.Workspace, res.Error)
		}

		if len(homes.renewed) > 0 || len(host.served) > 0 {
			t.Errorf("renewed %v and served %v over another node's record", homes.renewed, host.served)
		}
	})

	// A TUNNEL A RENEWAL MADE, WHICH THE BACKEND REFUSED, IS LET GO; one the node already
	// carried the guest's home with is not.
	t.Run("a refused serve", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		cmd := aLaunch()
		cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
			t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
		}

		host.mu.Lock()
		host.serveErr = errors.New("its guest was recorded mounting another home")
		host.mu.Unlock()

		deliver := aDeliverOf(cmd, anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02"))

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, deliver, false); res.OK {
			t.Fatal("a refused serve was answered OK")
		}

		if len(homes.detached) != 0 || len(homes.committed) != 0 {
			t.Errorf("a refused serve of the tunnel the guest's home runs through let it go %v, or committed the "+
				"renewal %v", homes.detached, homes.committed)
		}

		homes.forget()

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, deliver, false); res.OK {
			t.Fatal("a refused serve was answered OK")
		}

		if !slices.Equal(homes.released, []string{cmd.Compute}) || len(homes.detached) != 0 {
			t.Errorf("a tunnel the renewal made and the backend refused was released %v and detached %v, want "+
				"released alone", homes.released, homes.detached)
		}
	})

	// A TUNNEL A RENEWAL MADE WHOSE COMMIT IS REFUSED IS LET GO, and the next renewal makes
	// another under a credential that works.
	t.Run("a refused commit", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		cmd := aLaunch()
		cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
			t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
		}

		homes.forget()

		homes.mu.Lock()
		homes.commitErr = errors.New("the home's credential expired before it was given")
		homes.mu.Unlock()

		deliver := aDeliverOf(cmd, anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02"))

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, deliver, false); res.OK ||
			!strings.Contains(res.Error, "expired") {
			t.Fatalf("a renewal whose commit was refused answered %+v (%s)", res.Workspace, res.Error)
		}

		if !slices.Equal(homes.released, []string{cmd.Compute}) {
			t.Errorf("the tunnel the renewal made was released %v, want once", homes.released)
		}

		homes.mu.Lock()
		homes.commitErr = nil
		homes.mu.Unlock()

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, deliver, false); !res.OK {
			t.Fatalf("the next renewal answered %+v (%s)", res.Workspace, res.Error)
		}

		if len(host.served) != 2 || !slices.Equal(homes.committed, []string{cmd.Compute}) {
			t.Errorf("served %v and committed %v, want the next renewal's tunnel served and committed", host.served,
				homes.committed)
		}
	})

	t.Run("a renewal that fails", func(t *testing.T) {
		t.Parallel()

		homes := &efsTestHomes{}
		r, host := efsRunner(t, homes)

		cmd := aLaunch()
		cmd.Deliveries = nodeapi.WorkspaceDeliveries{anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01")}

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
			t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
		}

		homes.mu.Lock()
		homes.renewErr = errors.New("the tunnel would not take the credential")
		homes.mu.Unlock()

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, aDeliverOf(cmd,
			anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02")), false)
		if res.OK || !strings.Contains(res.Error, "would not take the credential") {
			t.Errorf("a failed renewal answered %+v (%s)", res.Workspace, res.Error)
		}

		if len(host.served) > 0 {
			t.Errorf("served %v after the renewal failed", host.served)
		}
	})

	t.Run("a backend that never renews", func(t *testing.T) {
		t.Parallel()

		r, host := efsRunner(t, &recordingHomes{where: efsWhere})

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, aDeliverOf(aLaunch(),
			anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE02")), false)
		if res.OK || !strings.Contains(res.Error, "never renews a home") || !res.Workspace.NotAttempted {
			t.Errorf("a renewal on a backend that never renews answered %+v (%s), want it refused unattempted",
				res.Workspace, res.Error)
		}

		if len(host.served) > 0 {
			t.Errorf("served %v", host.served)
		}
	})
}
