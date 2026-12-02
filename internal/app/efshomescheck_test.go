package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// THE PROBE IS BILLET'S OWN CHECK ACCESS POINT, MADE ONCE AND KEPT, AND A CREDENTIAL THAT
// MAY MOUNT IT AND NEVER WRITE: rooted at the check's root, forcing config.EFSCheckUID,
// under the deployment's check token, the wire's whole probe, and never taken for an
// owner's home's credential; and the ledger records nothing of it.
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

	uid := config.EFSCheckUID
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

	// NOTHING OF IT IN THE LEDGER: no owner 0/0, no access point recorded for one.
	if got, known, err := a.ReadEFSHomeUID(t.Context(), 0, 0); err != nil || known {
		t.Errorf("the ledger records uid %d (%v) for the check", got, err)
	}

	if rec, found, err := a.ReadEFSHomeAccessPoint(t.Context(), efsTestFS, 0, 0); err != nil || found {
		t.Errorf("the ledger records the check access point as %+v (%v)", rec, err)
	}

	// AN OWNER'S HOME IS STILL MADE BESIDE IT, at another uid.
	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || home.EFS.UID == uid {
		t.Errorf("an owner's home beside the check access point is %+v, %v", home.EFS, err)
	}
}

// A LEDGER RESTORED FROM ANY TIME HAS NOTHING TO DISAGREE WITH EFS ABOUT: the check access
// point EFS holds is found by its root and token, and every home goes on being made.
func TestARestoredLedgerFindsTheCheckAccessPointOnEFS(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	probe, err := h.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	h.ledger = newHomesAllocator(t)
	h.dropProof()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("an owner's home on a restored ledger: %v", err)
	}

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint != probe.EFS.AccessPoint || efs.created != 2 {
		t.Errorf("the probe on a restored ledger is %+v (%v) after %d access points made, want the same check "+
			"access point and the owner's", again, err, efs.created)
	}
}

// NOTHING IS MINTED BESIDE AN OWNER'S ACCESS POINT FORCING THE CHECK'S UID, though the
// listing that shows it does not show the check's: the check's credential would act as
// that owner.
func TestNothingIsMintedBesideAnOwnerAtTheChecksUID(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	owner := agentauth.Owner{Org: 42, User: 7}
	uid := config.EFSCheckUID

	efs.mu.Lock()
	efs.points["fsap-00000000000000070"] = efshome.AccessPoint{ID: "fsap-00000000000000070", FileSystemID: efsTestFS,
		LifeCycleState: "available", ClientToken: efshome.ClientToken("d1", efsTestFS, owner, 0),
		RootPath: efshome.RootPath(owner), PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
		Tags: map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: efshome.HomeTag(owner)}}
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil || len(sts.sessions) != 0 || efs.created != 0 {
		t.Fatalf("a probe beside an owner at the check's uid = %v after %d mints and %d made, want refused before "+
			"either", err, len(sts.sessions), efs.created)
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

	// THE FILE SYSTEM PROVED AGAIN, as it is once its proof's life passes.
	h.dropProof()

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

	if token != efshome.CheckClientTokenAt("d1", efsTestFS, 1) || again.EFS.UID != config.EFSCheckUID {
		t.Errorf("the check made again carries token %q and uid %d, want the next generation at uid %d", token,
			again.EFS.UID, config.EFSCheckUID)
	}
}

// A CHECK ACCESS POINT THAT IS NOT BILLET'S OWN IS REFUSED, AND ONE REMOVED IS MADE AGAIN:
// one gone from EFS is made again, and one at the check root forcing another uid is
// probed with by nothing.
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

	// THE PROOF STILL NAMES IT: the probe that finds it gone mints nothing and drops the
	// proof, and the next lists again and makes it.
	if _, err := h.Probe(t.Context()); err == nil {
		t.Fatal("a probe of a check access point removed since its listing was minted")
	}

	again, err := h.Probe(t.Context())
	if err != nil || again.EFS.AccessPoint == probe.EFS.AccessPoint {
		t.Fatalf("a removed check access point was not made again: %+v, %v", again, err)
	}

	efs.mu.Lock()
	ap := efs.points[again.EFS.AccessPoint]
	ap.PosixUser.UID++
	efs.points[again.EFS.AccessPoint] = ap
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "forces uid") {
		t.Errorf("a check access point forcing another uid than the check's = %v, want refused naming it", err)
	}
}

// TWO ACCESS POINTS AT THE CHECK ROOT UNDER ITS TOKENS ARE THE OPERATOR'S TO TELL APART:
// nothing is minted, and nothing more is made.
func TestTwoCheckAccessPointsAreTheOperatorsToTellApart(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	if _, err := h.Probe(t.Context()); err != nil {
		t.Fatalf("Probe: %v", err)
	}

	uid := config.EFSCheckUID

	efs.mu.Lock()
	efs.points["fsap-00000000000000071"] = efshome.AccessPoint{ID: "fsap-00000000000000071", FileSystemID: efsTestFS,
		LifeCycleState: "available", ClientToken: efshome.CheckClientTokenAt("d1", efsTestFS, 2),
		RootPath: efshome.CheckRoot, PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
		Tags: map[string]string{efshome.TagDeployment: "d1"}}
	efs.mu.Unlock()

	// THE FILE SYSTEM PROVED AGAIN, as it is once its proof's life passes.
	h.dropProof()

	minted := len(sts.sessions)

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "operator's to say") ||
		len(sts.sessions) != minted || efs.created != 1 {
		t.Errorf("two check access points = %v after %d more mints and %d made", err, len(sts.sessions)-minted,
			efs.created)
	}
}

// givenCheckUID is a ledger that gives config.EFSCheckUID to an owner, as one a range main
// once accepted may have.
type givenCheckUID struct{ efsHomesLedger }

func (givenCheckUID) EFSHomeUIDGiven(_ context.Context, uid int64) (bool, error) {
	return uid == config.EFSCheckUID, nil
}

// NO PROBE IS MINTED WHILE THE LEDGER GIVES THE CHECK'S UID TO AN OWNER: the check's
// credential would be that owner's identity wherever their files survive.
func TestNoProbeIsMintedWhileAnOwnerHoldsTheChecksUID(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)
	h.ledger = givenCheckUID{h.ledger}

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "to an owner") ||
		len(sts.sessions) != 0 || efs.created != 0 {
		t.Errorf("a probe while an owner holds the check's uid = %v after %d mints and %d made", err,
			len(sts.sessions), efs.created)
	}
}

// revealingEFS lists what it hides once a create is asked, as a listing that lagged and
// caught up does.
type revealingEFS struct{ *fakeEFS }

func (r revealingEFS) CreateAccessPoint(ctx context.Context, spec efshome.Spec, token string, tags map[string]string,
) (efshome.AccessPoint, error) {
	r.mu.Lock()
	r.unlisted = nil
	r.mu.Unlock()

	return r.fakeEFS.CreateAccessPoint(ctx, spec, token, tags)
}

// THE LISTING JUST BEFORE THE MINT IS HELD TO THE CHECK ACCESS POINT ALONE: one that lagged
// sent the probe to make it, and the listing after shows two, which is the operator's to
// tell apart, so nothing is minted.
func TestTheListingBeforeTheMintShowsTheCheckAlone(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	if _, err := h.Probe(t.Context()); err != nil {
		t.Fatalf("Probe: %v", err)
	}

	uid := config.EFSCheckUID

	efs.mu.Lock()
	efs.points["fsap-00000000000000072"] = efshome.AccessPoint{ID: "fsap-00000000000000072", FileSystemID: efsTestFS,
		LifeCycleState: "available", ClientToken: efshome.CheckClientTokenAt("d1", efsTestFS, 2),
		RootPath: efshome.CheckRoot, PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
		Tags: map[string]string{efshome.TagDeployment: "d1"}}
	efs.unlisted = func(ap efshome.AccessPoint) bool { return ap.RootPath == efshome.CheckRoot }
	efs.mu.Unlock()

	h.efs = revealingEFS{efs}
	h.dropProof()

	minted := len(sts.sessions)

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "operator's to say") ||
		len(sts.sessions) != minted {
		t.Errorf("a probe whose last listing shows two check access points = %v after %d more mints", err,
			len(sts.sessions)-minted)
	}
}

// ownerAtCheckUID is a ledger that gave owner 42/7 the check's uid, under a range main
// once accepted.
type ownerAtCheckUID struct{ efsHomesLedger }

func (o ownerAtCheckUID) ReadEFSHomeUID(ctx context.Context, org, user int64) (int64, bool, error) {
	if org == 42 && user == 7 {
		return config.EFSCheckUID, true, nil
	}

	return o.efsHomesLedger.ReadEFSHomeUID(ctx, org, user)
}

// AN OWNER GIVEN THE CHECK'S UID IS REFUSED ALONE, before anything is made: an access
// point at it would be refused by the judge, and every home on the file system with it.
func TestAnOwnerGivenTheChecksUIDIsRefusedAlone(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	h.ledger = ownerAtCheckUID{h.ledger}

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); !errors.Is(err,
		workspacectl.ErrHomeRefused) || efs.created != 0 {
		t.Fatalf("the owner at the check's uid = %v after %d made, want refused before any", err, efs.created)
	}

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Errorf("another owner's home beside them: %v", err)
	}
}

// A CHECK ACCESS POINT JUST MADE THAT THE LISTING BEFORE THE MINT DOES NOT SHOW YET IS
// ASKED AGAIN, never minted for on a listing that saw nothing.
func TestACheckAccessPointNotListedBeforeTheMintIsAskedAgain(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	efs.mu.Lock()
	efs.unlisted = func(ap efshome.AccessPoint) bool { return ap.RootPath == efshome.CheckRoot }
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "does not list") ||
		len(sts.sessions) != 0 || h.hasProof() {
		t.Fatalf("a probe whose last listing shows no check access point = %v after %d mints", err,
			len(sts.sessions))
	}

	efs.mu.Lock()
	efs.unlisted = nil
	efs.mu.Unlock()

	if _, err := h.Probe(t.Context()); err != nil || efs.created != 1 {
		t.Errorf("once listed the probe = %v after %d made", err, efs.created)
	}
}
