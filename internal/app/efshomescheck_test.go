package app

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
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

// A LEDGER RESTORED FROM BEFORE THE CHECK ACCESS POINT WAS MADE ADOPTS ITS UID, as an
// owner's survivor's is: the access point EFS still holds at the check's root under this
// deployment's check token is billet's own, and every home goes on being made and minted
// rather than the file system's judge refusing it.
func TestARestoredLedgerAdoptsTheCheckAccessPointsUID(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	probe, err := h.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	// THE LEDGER RESTORED FROM BEFORE: no uid for the owner nobody is, no access point.
	restored := newHomesAllocator(t)
	h.ledger = restored
	h.dropProof()

	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil {
		t.Fatalf("an owner's home on a restored ledger: %v", err)
	}

	uid, known, err := restored.ReadEFSHomeUID(t.Context(), 0, 0)
	if err != nil || !known || uid != probe.EFS.UID {
		t.Errorf("the restored ledger gives the check uid %d (%v, %v), want the one EFS forces, %d", uid, known, err,
			probe.EFS.UID)
	}

	if home.EFS.UID == probe.EFS.UID {
		t.Error("an owner was given the check access point's uid")
	}

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint != probe.EFS.AccessPoint || efs.created != 2 {
		t.Errorf("the probe on a restored ledger is %+v (%v) after %d access points made, want the same check "+
			"access point and the owner's", again, err, efs.created)
	}
}

// A SURVIVOR AT THE CHECK ROOT THAT IS NOT PROVED BILLET'S CHECK ACCESS POINT GIVES ITS UID
// TO NOTHING: another deployment's, or one not available, leaves the ledger recording no
// uid for the check, and the file system refused as could-not-tell.
func TestAnUnprovedSurvivorAtTheCheckRootIsNotAdopted(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*efshome.AccessPoint){
		"another deployment's": func(ap *efshome.AccessPoint) { ap.Tags[efshome.TagDeployment] = "d2" },
		"one being deleted":    func(ap *efshome.AccessPoint) { ap.LifeCycleState = "deleting" },
	} {
		h, efs, _, _ := testEFSHomes(t)

		probe, err := h.Probe(t.Context())
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}

		efs.mu.Lock()
		ap := efs.points[probe.EFS.AccessPoint]
		ap.Tags = maps.Clone(ap.Tags)
		change(&ap)
		efs.points[probe.EFS.AccessPoint] = ap
		efs.mu.Unlock()

		restored := newHomesAllocator(t)
		h.ledger = restored
		h.dropProof()

		if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
			t.Errorf("%s: a home was made beside an unproved access point at the check root", name)
		}

		if uid, known, err := restored.ReadEFSHomeUID(t.Context(), 0, 0); err != nil || known {
			t.Errorf("%s: the ledger gave the check uid %d (%v) from an unproved survivor", name, uid, err)
		}
	}
}

// NOTHING IS MINTED FOR A CHECK ACCESS POINT A LISTING DOES NOT SHOW YET: the listing that
// would see another access point at its uid has not seen it, so the probe is asked again.
func TestACheckAccessPointNotListedYetIsAskedAgain(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	efs.mu.Lock()
	efs.unlisted = func(ap efshome.AccessPoint) bool { return ap.RootPath == efshome.CheckRoot }
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "not listed yet") ||
		len(sts.sessions) != 0 {
		t.Fatalf("a check access point not listed yet = %v after %d mints, want asked again before any", err,
			len(sts.sessions))
	}

	efs.mu.Lock()
	efs.unlisted = nil
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err != nil {
		t.Errorf("once listed the probe = %v", err)
	}
}

// A CHECK ACCESS POINT REMOVED OUTSIDE BILLET, WHOSE TOKEN EFS STILL BINDS, IS MADE AGAIN
// UNDER THE NEXT GENERATION once it has been gone long enough, and not before: a token that
// names an access point not found may only not be visible yet.
func TestARemovedCheckAccessPointIsMadeAgainUnderItsNextToken(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	clock := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return clock }

	probe, err := h.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	efs.mu.Lock()
	efs.burned = map[string]string{efs.points[probe.EFS.AccessPoint].ClientToken: probe.EFS.AccessPoint}
	delete(efs.points, probe.EFS.AccessPoint)
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil || efs.created != 1 {
		t.Fatalf("a check token naming an access point just not found = %v, %d made; want could-not-tell", err,
			efs.created)
	}

	clock = clock.Add(goneSettle + time.Second)

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint == probe.EFS.AccessPoint || efs.created != 2 {
		t.Fatalf("a check access point whose token names a removed one = %+v, %v; want made again", again, err)
	}

	efs.mu.Lock()
	token := efs.points[again.EFS.AccessPoint].ClientToken
	efs.mu.Unlock()

	if token != efshome.CheckClientTokenAt("d1", efsTestFS, 1) || again.EFS.UID != probe.EFS.UID {
		t.Errorf("the check made again carries token %q and uid %d, want the next generation at uid %d", token,
			again.EFS.UID, probe.EFS.UID)
	}
}

// THE CHECK ACCESS POINT IS NEVER MADE AT A UID AN OWNER'S HOME ALREADY FORCES: a uid the
// ledger gave the check before a restore, or on another file system, would make the
// check's credential act as that owner.
func TestTheCheckAccessPointIsNeverMadeAtAnOwnersUID(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	// THE LEDGER GIVES THE CHECK THE OWNER'S UID, as one restored from elsewhere might.
	restored := newHomesAllocator(t)
	if _, err := restored.EFSCheckUID(t.Context(), alloc.EFSUIDRequest{Range: h.cfg.EffectiveUIDs(),
		Prefer: home.EFS.UID, InUse: []int64{home.EFS.UID}}); err != nil {
		t.Fatalf("give the check the owner's uid: %v", err)
	}

	h.ledger = restored
	h.dropProof()

	if _, err := h.Probe(t.Context()); err == nil || efs.created != 1 {
		t.Fatalf("the check access point was made at owner %d's uid %d (%v, %d made)", 7, home.EFS.UID, err,
			efs.created)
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
