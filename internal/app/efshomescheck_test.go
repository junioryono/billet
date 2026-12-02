package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// THE PROBE IS BILLET'S OWN CHECK ACCESS POINT, MADE ONCE AND KEPT, AND A CREDENTIAL THAT
// MAY MOUNT IT AND NEVER WRITE: rooted at the check's root, forcing the uid the ledger gave
// the owner nobody is, under the deployment's check token, the wire's whole probe, and never
// taken for an owner's home's credential.
func TestTheProbeIsTheCheckAccessPointMintedReadOnly(t *testing.T) {
	t.Parallel()

	h, efs, sts, a := testEFSHomes(t)

	probe, err := h.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	if err := probe.Check(); err != nil {
		t.Fatalf("the probe is one the wire refuses: %v", err)
	}

	uid, known, err := a.ReadEFSHomeUID(t.Context(), 0, 0)
	if err != nil || !known {
		t.Fatalf("the check access point's uid was not given: %v", err)
	}

	ap := efs.points[probe.EFS.AccessPoint]

	switch {
	case ap.RootPath != efshome.CheckRoot || ap.PosixUser == nil || ap.PosixUser.UID != uid || probe.EFS.UID != uid:
		t.Errorf("the check access point is %+v, at uid %d, want the check's root at %d", ap, probe.EFS.UID, uid)
	case ap.ClientToken != efshome.CheckClientToken("d1", efsTestFS):
		t.Errorf("the check access point was made under token %q", ap.ClientToken)
	case strings.Join(probe.EFS.MountTargets, ",") != "10.2.1.10,10.2.2.10":
		t.Errorf("the probe names mount targets %v", probe.EFS.MountTargets)
	}

	readOnly, err := efshome.SessionPolicy(efsTestFSARN, probe.EFS.AccessPointARN, true)
	if err != nil {
		t.Fatal(err)
	}

	if last := sts.policies[len(sts.policies)-1]; last != readOnly || sts.sessions[len(sts.sessions)-1] !=
		efshome.CheckSessionName {
		t.Errorf("the probe was minted under %q as %q, want the read-only policy as the check's session", last,
			sts.sessions[len(sts.sessions)-1])
	}

	// NEVER AN OWNER'S HOME'S CREDENTIAL.
	if err := h.Current(t.Context(), nodeapi.HomeDelivery{EFS: probe.EFS}); err == nil {
		t.Error("the probe's credential is taken for a home's")
	}

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint != probe.EFS.AccessPoint || efs.created != 1 {
		t.Errorf("a second probe made %d access points (%v), want the one kept", efs.created, err)
	}

	rec, found, err := a.ReadEFSHomeAccessPoint(t.Context(), efsTestFS, 0, 0)
	if err != nil || !found || rec.ID != probe.EFS.AccessPoint {
		t.Errorf("the ledger records the check access point as %+v (%v, %v)", rec, found, err)
	}

	// AN OWNER'S HOME IS STILL MADE BESIDE IT, at another uid.
	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || home.EFS.UID == uid {
		t.Errorf("an owner's home beside the check access point is %+v, %v", home.EFS, err)
	}
}

// A CHECK ACCESS POINT THAT IS NOT BILLET'S OWN IS REFUSED, AND ONE REMOVED IS MADE AGAIN:
// one at the check root forcing another uid drops the file system's proof, and one gone
// from EFS is made again under the same token and recorded over.
func TestACheckAccessPointThatIsNotTheChecksIsRefused(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	probe, err := h.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	efs.mu.Lock()
	delete(efs.points, probe.EFS.AccessPoint)
	efs.mu.Unlock()

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint == probe.EFS.AccessPoint {
		t.Fatalf("a removed check access point was not made again: %+v, %v", again, err)
	}

	efs.mu.Lock()
	ap := efs.points[again.EFS.AccessPoint]
	ap.PosixUser.UID++
	efs.points[again.EFS.AccessPoint] = ap
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil {
		t.Error("a check access point forcing another uid than the ledger's was probed with")
	}
}
