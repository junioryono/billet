package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	efsTestFS   = "fs-0123456789abcdef0"
	efsTestRole = "arn:aws:iam::123456789012:role/billet-homes-client"
)

// fakeEFS is EFS for the homes: access points by id, created as asked unless a test
// widens what it answers.
type fakeEFS struct {
	mu      sync.Mutex
	points  map[string]efshome.AccessPoint
	created int
	// widen changes every access point EFS answers, after it is made.
	widen func(*efshome.AccessPoint)
	// loseCreate answers a create as already made, naming nothing, after making it.
	loseCreate bool
	targets    []awsefs.MountTarget
}

func newFakeEFS() *fakeEFS {
	return &fakeEFS{points: map[string]efshome.AccessPoint{}, targets: []awsefs.MountTarget{
		{ID: "fsmt-2", IP: "10.2.2.10", LifeCycleState: "available"},
		{ID: "fsmt-1", IP: "10.2.1.10", LifeCycleState: "available"},
		{ID: "fsmt-3", IP: "10.2.3.10", LifeCycleState: "creating"},
	}}
}

func (f *fakeEFS) answer(ap efshome.AccessPoint) efshome.AccessPoint {
	// A COPY, so a widening changes what EFS answers this time and nothing it holds.
	if ap.PosixUser != nil {
		pu := *ap.PosixUser
		ap.PosixUser = &pu
	}

	if ap.CreationInfo != nil {
		ci := *ap.CreationInfo
		ap.CreationInfo = &ci
	}

	if f.widen != nil {
		f.widen(&ap)
	}

	return ap
}

func (f *fakeEFS) CreateAccessPoint(_ context.Context, spec efshome.Spec, token string, _ map[string]string,
) (efshome.AccessPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, ap := range f.points {
		if ap.ClientToken == token {
			return efshome.AccessPoint{}, &awsefs.APIError{Status: 409, Code: "AccessPointAlreadyExists"}
		}
	}

	f.created++
	id := "fsap-" + strings.Repeat("0", 16) + string(rune('a'+f.created))
	ap := efshome.AccessPoint{
		ID: id, ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + id, FileSystemID: spec.FileSystemID,
		ClientToken: token, LifeCycleState: efshome.LifeCycleAvailable,
		PosixUser: &efshome.PosixUser{UID: spec.UID, GID: spec.UID}, RootPath: spec.Root,
		CreationInfo: &efshome.CreationInfo{OwnerUID: spec.UID, OwnerGID: spec.UID, Permissions: efshome.HomeMode},
	}
	f.points[id] = ap

	if f.loseCreate {
		return efshome.AccessPoint{}, &awsefs.APIError{Status: 409, Code: "AccessPointAlreadyExists"}
	}

	return f.answer(ap), nil
}

func (f *fakeEFS) DescribeAccessPoint(_ context.Context, id string) (efshome.AccessPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ap, ok := f.points[id]
	if !ok {
		return efshome.AccessPoint{}, &awsefs.APIError{Status: 404, Code: "AccessPointNotFound"}
	}

	return f.answer(ap), nil
}

func (f *fakeEFS) AccessPoints(context.Context, string) ([]efshome.AccessPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []efshome.AccessPoint
	for _, ap := range f.points {
		out = append(out, f.answer(ap))
	}

	return out, nil
}

func (f *fakeEFS) MountTargets(context.Context, string) ([]awsefs.MountTarget, error) {
	return f.targets, nil
}

// fakeSTS answers every mint with an hour's credential, recording the policy asked.
type fakeSTS struct {
	now      func() time.Time
	policies []string
	sessions []string
}

func (s *fakeSTS) AssumeRoleWithPolicy(_ context.Context, _, session, policy string, d time.Duration,
) (awssig.Credentials, time.Time, error) {
	s.policies = append(s.policies, policy)
	s.sessions = append(s.sessions, session)

	return awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: "s", SessionToken: "t"},
		s.now().Add(d), nil
}

func testEFSHomes(t *testing.T) (*EFSHomes, *fakeEFS, *fakeSTS, *alloc.Allocator) {
	t.Helper()

	a := newHomesAllocator(t)
	efs := newFakeEFS()
	now := func() time.Time { return time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC) }
	sts := &fakeSTS{now: now}

	return &EFSHomes{
		cfg: config.EFSHomesConfig{Region: "us-west-2", FileSystemID: efsTestFS, ClientRoleARN: efsTestRole,
			UIDs: &config.UIDRange{First: 1000000000, Last: 1000000010}},
		deployment: "d1", ledger: a, efs: efs, sts: sts, now: now, settle: time.Second, poll: time.Millisecond,
	}, efs, sts, a
}

func newHomesAllocator(t *testing.T) *alloc.Allocator {
	t.Helper()

	_, a, _ := controllerWith(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})

	return a
}

func ownedWorkspace(org, user int64) workspace.Workspace {
	return workspace.Workspace{ID: strings.Repeat("ab", 16), OrganisationID: org, OwnerID: user, RepositoryID: 3}
}

// AN OWNER'S FIRST WORKSPACE MAKES THEIR HOME, PROVED AND RECORDED, and every later one
// uses it: one access point and one uid per owner, and a credential whose session policy
// names that access point alone.
func TestAnOwnersHomeIsMadeOnceAndEachStartIsMintedForIt(t *testing.T) {
	t.Parallel()

	h, efs, sts, a := testEFSHomes(t)

	first, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	// WHAT THE NODE IS SENT IS A HOME THE WIRE ACCEPTS.
	if err := (nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &first}).Check(); err != nil {
		t.Fatalf("the home made is one the wire refuses: %v", err)
	}

	if first.EFS.UID != 1000000000 || first.EFS.AccessPoint == "" ||
		strings.Join(first.EFS.MountTargets, ",") != "10.2.1.10,10.2.2.10" {
		t.Fatalf("the home is %+v", first.EFS)
	}

	again, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || again.EFS.AccessPoint != first.EFS.AccessPoint || again.EFS.UID != first.EFS.UID {
		t.Fatalf("the owner's second workspace = %+v, %v; want the same home", again.EFS, err)
	}

	other, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil || other.EFS.AccessPoint == first.EFS.AccessPoint || other.EFS.UID == first.EFS.UID {
		t.Fatalf("another owner's home = %+v, %v; want one of their own", other.EFS, err)
	}

	if efs.created != 2 {
		t.Errorf("%d access points made for two owners", efs.created)
	}

	rec, found, err := a.ReadEFSHomeAccessPoint(t.Context(), efsTestFS, 42, 7)
	if err != nil || !found || rec.ID != first.EFS.AccessPoint {
		t.Errorf("the ledger records %+v (%v, %v), want the proved access point", rec, found, err)
	}

	want, err := efshome.SessionPolicy("arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/"+efsTestFS,
		first.EFS.AccessPointARN, false)
	if err != nil {
		t.Fatal(err)
	}

	if len(sts.policies) != 3 || sts.policies[0] != want || !strings.HasPrefix(sts.sessions[0], "billet-42-7-") {
		t.Errorf("the mints asked %v as %v, want the owner's access point alone", sts.policies, sts.sessions)
	}
}

// AN ACCESS POINT THAT IS NOT EXACTLY THE OWNER'S HOME IS NEVER HANDED OUT, whether EFS
// answered it at its making or a later read.
func TestAWidenedAccessPointIsNeverHandedOut(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)
	efs.widen = func(ap *efshome.AccessPoint) { ap.CreationInfo.Permissions = "0755" }

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
		t.Fatal("a home whose root is 0755 was handed out")
	}

	efs.widen = nil

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("the same access point, proved: %v", err)
	}

	efs.widen = func(ap *efshome.AccessPoint) { ap.PosixUser.SecondaryGIDs = []int64{0} }

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
		t.Fatal("a recorded home widened since was handed out")
	}

	if len(sts.policies) != 1 {
		t.Errorf("%d credentials minted, want only the proved home's", len(sts.policies))
	}
}

// A CREATE WHOSE ANSWER WAS LOST IS FOUND BY ITS CLIENT TOKEN, and one removed outside
// billet is made again.
func TestALostCreateIsFoundAndARemovedHomeIsMadeAgain(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	efs.loseCreate = true

	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || efs.created != 1 {
		t.Fatalf("a create whose answer was lost = %v, %d made; want the one made found", err, efs.created)
	}

	efs.loseCreate = false

	efs.mu.Lock()
	delete(efs.points, home.EFS.AccessPoint)
	efs.mu.Unlock()

	again, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || again.EFS.AccessPoint == home.EFS.AccessPoint || efs.created != 2 {
		t.Fatalf("a home removed outside billet = %+v, %v; want made again", again.EFS, err)
	}
}

// AN OWNER WITHOUT GITHUB'S IDS, OR A FULL RANGE, IS REFUSED A HOME FOR GOOD; EFS NOT
// ANSWERING IS NOT A REFUSAL.
func TestWhatRefusesAHomeAndWhatOnlyDelaysOne(t *testing.T) {
	t.Parallel()

	h, _, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(0, 7), workspace.Compute{}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Errorf("an owner without ids = %v, want refused", err)
	}

	h.cfg.UIDs = &config.UIDRange{First: 1000000000, Last: 1000000001}

	for user := range int64(2) {
		if _, err := h.Home(t.Context(), ownedWorkspace(1, user+1), workspace.Compute{}); err != nil {
			t.Fatalf("the range's owner %d: %v", user+1, err)
		}
	}

	if _, err := h.Home(t.Context(), ownedWorkspace(1, 3), workspace.Compute{}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Errorf("an owner past a full range = %v, want refused", err)
	}

	h.efs = &failingEFS{fakeEFS: newFakeEFS()}
	h.cfg.UIDs = &config.UIDRange{First: 1000000000, Last: 1000000010}

	if _, err := h.Home(t.Context(), ownedWorkspace(9, 9), workspace.Compute{}); err == nil ||
		errors.Is(err, workspacectl.ErrHomeRefused) {
		t.Errorf("EFS not answering = %v, want could-not-tell", err)
	}
}

type failingEFS struct{ *fakeEFS }

func (*failingEFS) CreateAccessPoint(context.Context, efshome.Spec, string, map[string]string,
) (efshome.AccessPoint, error) {
	return efshome.AccessPoint{}, errors.New("awsefs: the request failed before EFS answered")
}
