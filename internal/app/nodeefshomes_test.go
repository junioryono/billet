package app

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efstunnel"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspacenet"
)

// nodeEFS is a node's node.efs_homes, the file system efsRequest names.
var nodeEFS = config.NodeEFSHomesConfig{Region: "us-west-2", FileSystemID: "fs-0123456789abcdef0"}

// efsRequest is an owner's EFS home at access point ap with uid, under a credential
// whose access key is key.
func efsRequest(ap string, uid int64, key string) agentauth.HomeRequest {
	return agentauth.HomeRequest{Backend: config.HomesEFS, Owner: agentauth.Owner{Org: 42, User: 7},
		EFS: &agentauth.EFSHome{FileSystem: nodeEFS.FileSystemID, Region: nodeEFS.Region, AccessPoint: ap,
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + ap,
			MountTargets:   []netip.Addr{netip.MustParseAddr("10.2.0.10")}, UID: uid, AccessKeyID: key,
			SecretAccessKey: "secretEXAMPLEEXAMPLE", SessionToken: "tokenEXAMPLE",
			ExpiresAt: time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)}}
}

// nodeEFSHomesAt4 is node.efs_homes' attacher at a fixed instant, an hour before efsRequest's
// credentials expire.
func nodeEFSHomesAt4() *efsHomes {
	e := newEFSHomes(nodeEFS)
	e.now = func() time.Time { return time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC) }

	return e
}

const (
	apA = "fsap-0123456789abcdef0"
	apB = "fsap-00000000000000000"
)

// AN EFS HOME IS ATTACHED AS AN NFS HOME ITS GUEST MOUNTS WITH NO CREDENTIAL, carried by
// a tunnel of the compute's own, at the place the node's config names, which Where says
// before and after.
func TestAnEFSHomeIsAttachedAsATunnelledNFSHome(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	where, err := e.Where(t.Context())
	if err != nil || where != nodeEFS.EFSHomesWhere() {
		t.Fatalf("Where = %q, %v; want %q", where, err, nodeEFS.EFSHomesWhere())
	}

	att, err := e.Attach(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01"))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	want := agentauth.NFSHome{Port: agentauth.NFSPort, FileSystem: nodeEFS.FileSystemID, AccessPoint: apA,
		UID: 1_000_000_001}

	switch {
	case att.Guest.Kind != agentauth.HomeKindNFS || att.Guest.NFS == nil || *att.Guest.NFS != want:
		t.Errorf("the guest's home is %v, want the nfs home %v", att.Guest, want)
	case att.Guest.Ceph != nil || len(att.Storage) > 0:
		t.Errorf("the nfs home carries a cephfs document or a storage network: %v %v", att.Guest, att.Storage)
	case att.Tunnel == nil:
		t.Error("the nfs home is carried by no tunnel")
	case att.Where != where:
		t.Errorf("the home was given at %q, and Where says %q", att.Where, where)
	}

	// WHAT THE GUEST IS HANDED CARRIES NOTHING OF THE CREDENTIAL, nor could it.
	if err := att.Guest.Validate(); err != nil {
		t.Errorf("the guest's home is not one it mounts: %v", err)
	}
}

// A HOME THE NODE'S CONFIG DOES NOT NAME IS REFUSED BEFORE ANY TUNNEL IS MADE: another
// file system, another region, another backend, or one with no access point.
func TestAnEFSHomeOnAnotherFileSystemIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*agentauth.HomeRequest){
		"another file system": func(r *agentauth.HomeRequest) { r.EFS.FileSystem = "fs-00000000000000000" },
		"another region":      func(r *agentauth.HomeRequest) { r.EFS.Region = "us-east-1" },
		"another backend":     func(r *agentauth.HomeRequest) { r.Backend = config.HomesCephFS },
		"no access point":     func(r *agentauth.HomeRequest) { r.EFS = nil },
		"no credential":       func(r *agentauth.HomeRequest) { r.EFS.SessionToken = "" },
	} {
		e := nodeEFSHomesAt4()
		req := efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01")
		change(&req)

		if _, err := e.Attach(t.Context(), "compute-1", req); err == nil {
			t.Errorf("%s: attached", name)
		}

		if len(e.tunnels) != 0 {
			t.Errorf("%s: a tunnel was made for a home that was refused", name)
		}
	}
}

// A COMPUTE'S TUNNEL IS RENEWED, NEVER REPOINTED: a start asked again or a renewal naming
// its access point and uid keeps the one tunnel and gives it the new credential; one
// naming another access point or another uid is refused and changes nothing.
func TestAComputesTunnelIsRenewedAndNeverRepointed(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	first, err := e.Attach(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01"))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	if !first.Made {
		t.Error("the attach that made the compute's tunnel does not say so")
	}

	// SERVED, AS ITS BACKEND SERVES IT: a tunnel carrying a guest's home is the one never
	// pointed elsewhere.
	carryOn(t, first.Tunnel)

	// A START ASKED AGAIN GIVES THE TUNNEL ITS CREDENTIAL AT ONCE.
	again, err := e.Attach(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE02"))
	if err != nil {
		t.Fatalf("a start asked again: %v", err)
	}

	if again.Tunnel != first.Tunnel || again.Made || again.Commit != nil {
		t.Error("a start asked again made a second tunnel for one compute, says it did, or staged its credential")
	}

	if got := e.tunnels["compute-1"].tunnel.AccessKeyID(); got != "ASIAEXAMPLEEXAMPLE02" {
		t.Errorf("a start asked again left the tunnel the credential %s", got)
	}

	// A RENEWAL STAGES ITS CREDENTIAL, which the tunnel carries only once it is committed:
	// one the node's backend refused changes nothing.
	renewed, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE03"))
	if err != nil {
		t.Fatalf("a renewal: %v", err)
	}

	if renewed.Tunnel != first.Tunnel || renewed.Made || renewed.Commit == nil {
		t.Fatal("a renewal made a second tunnel, says it did, or staged nothing")
	}

	if got := e.tunnels["compute-1"].tunnel.AccessKeyID(); got != "ASIAEXAMPLEEXAMPLE02" {
		t.Errorf("a renewal not yet committed gave the tunnel its credential %s", got)
	}

	if err := renewed.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// A RENEWAL NAMING ANOTHER MOUNT TARGET RETARGETS THE TUNNEL, which the tunnel's own
	// test holds to dialling it.
	moved := efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE03")
	moved.EFS.MountTargets = []netip.Addr{netip.MustParseAddr("10.2.9.9")}

	staged, err := e.Renew(t.Context(), "compute-1", moved)
	if err != nil {
		t.Fatalf("a renewal naming another mount target: %v", err)
	}

	if err := staged.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if got := e.tunnels["compute-1"].tunnel.Targets(); !slices.Equal(got, moved.EFS.MountTargets) {
		t.Errorf("the tunnel dials %v after a renewal naming %v", got, moved.EFS.MountTargets)
	}

	// THE LAST CREDENTIAL IS THE ONE THE NEXT CONNECTION IS MADE UNDER.
	if got := e.tunnels["compute-1"].tunnel.AccessKeyID(); got != "ASIAEXAMPLEEXAMPLE03" {
		t.Errorf("the tunnel holds the credential %s, not the renewal's", got)
	}

	for name, req := range map[string]agentauth.HomeRequest{
		"another access point": efsRequest(apB, 1_000_000_001, "ASIAEXAMPLEEXAMPLE04"),
		"another uid":          efsRequest(apA, 1_000_000_002, "ASIAEXAMPLEEXAMPLE04"),
	} {
		if _, err := e.Renew(t.Context(), "compute-1", req); err == nil || !strings.Contains(err.Error(),
			"never pointed elsewhere") {
			t.Errorf("a renewal naming %s answered %v, want it refused", name, err)
		}

		if e.tunnels["compute-1"].tunnel != first.Tunnel {
			t.Errorf("a renewal naming %s replaced the compute's tunnel", name)
		}

		if got := e.tunnels["compute-1"].tunnel.AccessKeyID(); got != "ASIAEXAMPLEEXAMPLE03" {
			t.Errorf("a renewal naming %s gave the tunnel its credential %s", name, got)
		}
	}

	// ANOTHER COMPUTE OF THE SAME OWNER HAS A TUNNEL OF ITS OWN.
	other, err := e.Attach(t.Context(), "compute-2", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE05"))
	if err != nil {
		t.Fatalf("Attach compute-2: %v", err)
	}

	if other.Tunnel == first.Tunnel {
		t.Error("two computes share one tunnel")
	}
}

// carryOn hands tun a loopback listener, as a backend serves a home, closed with the test.
func carryOn(t *testing.T, tun interface {
	Carry(ctx context.Context, ln net.Listener) error
},
) {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}
}

// NFS'S PORT IS ONE NUMBER, as the guest mounts on, the namespace admits and listens on, and
// the tunnel dials: three leaves that import nothing of one another each name it.
func TestNFSsPortIsOneNumber(t *testing.T) {
	t.Parallel()

	if agentauth.NFSPort != workspacenet.HomePort || workspacenet.HomePort != efstunnel.Port {
		t.Errorf("NFS's port is %d to the guest, %d to the namespace and %d to the tunnel", agentauth.NFSPort,
			workspacenet.HomePort, efstunnel.Port)
	}
}

// A TUNNEL THAT REACHES NO GUEST GIVES WAY TO THE HOME THAT IS THE GUEST'S: one made for a
// home its backend refused, never served, is let go and another made, where one carrying
// a listener is never pointed elsewhere.
func TestAnIdleTunnelGivesWayToTheRightHome(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	wrong, err := e.Attach(t.Context(), "compute-1", efsRequest(apB, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01"))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	right, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE02"))
	if err != nil {
		t.Fatalf("a renewal of the right home after an idle tunnel to another: %v", err)
	}

	if !right.Made || right.Tunnel == wrong.Tunnel || e.tunnels["compute-1"].accessPoint != apA {
		t.Fatal("the idle tunnel to another home was not let go and another made")
	}

	var lc net.ListenConfig

	stale, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = stale.Close() })

	if err := wrong.Tunnel.Carry(t.Context(), stale); !errors.Is(err, efstunnel.ErrClosed) {
		t.Errorf("the tunnel let go of carried a listener: %v", err)
	}

	carryOn(t, right.Tunnel)

	if _, err := e.Renew(t.Context(), "compute-1", efsRequest(apB, 1_000_000_001, "ASIAEXAMPLEEXAMPLE03")); err == nil {
		t.Error("a tunnel carrying a listener was pointed at another home")
	}
}

// A RENEWAL COMMITTED ONCE ITS CREDENTIAL HAS EXPIRED CHANGES NOTHING.
func TestARenewalCommittedPastItsExpiryChangesNothing(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	if _, err := e.Attach(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01")); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	moved := efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE02")
	moved.EFS.MountTargets = []netip.Addr{netip.MustParseAddr("10.2.9.9")}

	staged, err := e.Renew(t.Context(), "compute-1", moved)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}

	e.now = func() time.Time { return time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC) }

	if err := staged.Commit(); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("a commit at the credential's expiry answered %v", err)
	}

	tun := e.tunnels["compute-1"].tunnel
	if tun.AccessKeyID() != "ASIAEXAMPLEEXAMPLE01" || !slices.Equal(tun.Targets(),
		[]netip.Addr{netip.MustParseAddr("10.2.0.10")}) {
		t.Errorf("an expired commit left the tunnel %s at %v", tun.AccessKeyID(), tun.Targets())
	}
}

// A RENEWAL'S NEW TUNNEL IS REFUSED AT ITS COMMIT ONCE ITS CREDENTIAL HAS EXPIRED: a node
// restarted under a running guest lets it go rather than carry the home under it.
func TestARenewalsNewTunnelIsRefusedPastItsExpiry(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	made, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01"))
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}

	if !made.Made || made.Commit == nil {
		t.Fatal("a renewal that made the tunnel staged nothing to check at its commit")
	}

	if err := made.Commit(); err != nil {
		t.Errorf("a commit within the credential's hour answered %v", err)
	}

	e.now = func() time.Time { return time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC) }

	if err := made.Commit(); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("a commit at the credential's expiry answered %v", err)
	}

	// LET GO BY ITS OWN RELEASE, which takes this tunnel and no other from the compute.
	if err := made.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if _, held := e.tunnels["compute-1"]; held {
		t.Error("a released tunnel is still the compute's")
	}

	e.now = func() time.Time { return time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC) }

	next, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE02"))
	if err != nil || !next.Made {
		t.Fatalf("the next renewal after a release made no tunnel: %v", err)
	}

	if err := made.Release(); err != nil {
		t.Fatalf("Release again: %v", err)
	}

	if got := e.tunnels["compute-1"]; got == nil || got.tunnel != next.Tunnel {
		t.Error("an earlier tunnel's release took the compute's newer one")
	}
}

// A NODE PROBES ONLY ITS OWN FILE SYSTEM, UNDER A CREDENTIAL STILL ACCEPTED: another file
// system or region, and an expired credential, are refused before any tunnel is made.
func TestANodesProbeIsOfItsOwnFileSystemAlone(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	for name, change := range map[string]func(*agentauth.EFSHome){
		"another file system": func(h *agentauth.EFSHome) { h.FileSystem = "fs-00000000000000000" },
		"another region":      func(h *agentauth.EFSHome) { h.Region = "us-east-1" },
		"an expired credential": func(h *agentauth.EFSHome) {
			h.ExpiresAt = time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
		},
		"no session token": func(h *agentauth.EFSHome) { h.SessionToken = "" },
	} {
		home := *efsRequest(apA, 1_000_000_000, "ASIAEXAMPLEEXAMPLE01").EFS
		change(&home)

		if got, err := e.Probe(t.Context(), home); err == nil {
			t.Errorf("a probe with %s answered %v", name, got)
		}
	}
}

// A TUNNEL'S PROBE REASONS ARE THE WIRE'S OUTCOMES, one for one, and anything else is a
// refusal, never a reach.
func TestAProbesReasonIsItsWireOutcome(t *testing.T) {
	t.Parallel()

	for reason, want := range map[string]string{
		"": nodeapi.ProbeReached, efstunnel.ProbeUnreachable: nodeapi.ProbeUnreachable,
		efstunnel.ProbeTLS: nodeapi.ProbeTLS, efstunnel.ProbeRefused: nodeapi.ProbeRefused,
		efstunnel.ProbeTimeout: nodeapi.ProbeTimeout, "something new": nodeapi.ProbeRefused,
	} {
		if got := probeOutcome(reason); got != want {
			t.Errorf("reason %q is outcome %q, want %q", reason, got, want)
		}
	}
}

// A CREDENTIAL STS NO LONGER ACCEPTS IS REFUSED BEFORE ANY TUNNEL IS MADE OR CHANGED: a
// delivery that arrived late replaces nothing that works.
func TestAnExpiredCredentialIsRefused(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	if _, err := e.Attach(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01")); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	e.now = func() time.Time { return time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC) }

	if _, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE02")); err == nil ||
		!strings.Contains(err.Error(), "expired") {
		t.Errorf("a renewal at its credential's expiry answered %v", err)
	}

	if _, err := e.Attach(t.Context(), "compute-2", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE03")); err == nil {
		t.Error("an attach under an expired credential made a tunnel")
	}

	if len(e.tunnels) != 1 || e.tunnels["compute-1"].tunnel.AccessKeyID() != "ASIAEXAMPLEEXAMPLE01" {
		t.Error("an expired credential changed or made a tunnel")
	}
}

// A RENEWAL THIS PROCESS HOLDS NO TUNNEL FOR MAKES ONE: a node restarted under a running
// guest has the plane's redelivery as its only way back to the guest's home.
func TestARenewalAfterARestartMakesTheTunnel(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()

	att, err := e.Renew(t.Context(), "compute-1", efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01"))
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}

	if att.Tunnel == nil || e.tunnels["compute-1"] == nil {
		t.Fatal("the renewal made no tunnel")
	}
}

// A DETACH CLOSES THE COMPUTE'S TUNNEL, which stops what it serves, and forgets it; a
// detach of a compute this process holds none for is nil, since nothing here carries it.
func TestADetachClosesTheComputesTunnel(t *testing.T) {
	t.Parallel()

	e := nodeEFSHomesAt4()
	req := efsRequest(apA, 1_000_000_001, "ASIAEXAMPLEEXAMPLE01")

	att, err := e.Attach(t.Context(), "compute-1", req)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// CARRYING, AS THE PROVIDER HANDS IT ITS LISTENER, before the detach.
	if err := att.Tunnel.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	if err := e.Detach(t.Context(), "compute-1", agentauth.HomeRequest{Backend: req.Backend, Owner: req.Owner}); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	d := net.Dialer{Timeout: 5 * time.Second}

	if c, err := d.DialContext(t.Context(), "tcp4", ln.Addr().String()); err == nil {
		_ = c.Close()

		t.Error("the tunnel's listener still accepts after its home was detached")
	}

	// AND IT CARRIES NOTHING MORE: a stale serve of it is refused.
	if err := att.Tunnel.Carry(t.Context(), ln); !errors.Is(err, efstunnel.ErrClosed) {
		t.Errorf("a detached tunnel's Carry answered %v, want efstunnel.ErrClosed", err)
	}

	if _, held := e.tunnels["compute-1"]; held {
		t.Error("a detached compute's tunnel is still held")
	}

	if err := e.Detach(t.Context(), "compute-9", req); err != nil {
		t.Errorf("a detach of a compute this process holds no tunnel for answered %v", err)
	}
}

// A NODE WHOSE CONFIG NAMES AN EFS FILE SYSTEM ATTACHES EFS HOMES AND SAYS SO AT
// REGISTRATION; one that names none says nothing of efs.
func TestANodeNamingAnEFSFileSystemSaysItAttachesEFSHomes(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{EFSHomes: &nodeEFS}}

	homes, err := NodeHomes(cfg, "deployment")
	if err != nil {
		t.Fatalf("NodeHomes: %v", err)
	}

	if _, ok := homes[config.HomesEFS].(*efsHomes); !ok {
		t.Fatalf("the node's homes are %v, with no EFS attacher", homes)
	}

	capability := WorkspaceCapabilityWithHomes(&nodeapi.WorkspaceCapability{Runs: true}, homes)
	if len(capability.Homes) != 1 || capability.Homes[0].Kind != config.HomesEFS {
		t.Errorf("the registration says %v of homes, want efs alone", capability.Homes)
	}

	none, err := NodeHomes(&config.Config{Node: &config.NodeConfig{}}, "deployment")
	if err != nil || len(none) != 0 {
		t.Errorf("a node naming no homes attaches %v, %v", none, err)
	}
}
