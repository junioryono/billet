package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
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
	efsTestFS    = "fs-0123456789abcdef0"
	efsTestFSARN = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/" + efsTestFS
	efsTestRole  = "arn:aws:iam::123456789012:role/billet-homes-client"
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
	// policy is the file system's own policy, "" for none; describes counts its reads.
	policy    string
	describes int
	// creating answers every describe of an access point as still being made.
	creating bool
	// foreignToken answers every access point as made under another client token.
	foreignToken bool
	// named409 names the access point in a 409, as EFS does (measured 2026-12-02).
	named409 bool
	burned   map[string]string
	// listFails fails every listing of the access points, as a page cut short does.
	listFails bool
	// unlisted leaves out of every listing the access points it names, as a listing that
	// does not show one just made yet does.
	unlisted func(efshome.AccessPoint) bool
	// describesLeft, when not nil, is how many more describes answer; every one after it
	// fails.
	describesLeft *int
}

func newFakeEFS() *fakeEFS {
	policy, err := efshome.DenyOnlyPolicy(efsTestFSARN)
	if err != nil {
		panic(err)
	}

	return &fakeEFS{points: map[string]efshome.AccessPoint{}, policy: policy, targets: []awsefs.MountTarget{
		{ID: "fsmt-2", IP: "10.2.2.10", LifeCycleState: "available"},
		{ID: "fsmt-1", IP: "10.2.1.10", LifeCycleState: "available"},
		{ID: "fsmt-3", IP: "10.2.3.10", LifeCycleState: "creating"},
	}}
}

func (f *fakeEFS) answer(ap efshome.AccessPoint) efshome.AccessPoint {
	ap = f.answerListed(ap)

	if f.foreignToken {
		ap.ClientToken = "billet-someone-else"
	}

	return ap
}

// answerListed is answer as a listing says it: foreignToken is a describe's alone, so a
// test of what a describe answers is not refused by the listing before it.
func (f *fakeEFS) answerListed(ap efshome.AccessPoint) efshome.AccessPoint {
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

	if f.creating {
		ap.LifeCycleState = "creating"
	}

	return ap
}

func (f *fakeEFS) DescribeFileSystem(context.Context, string) (awsefs.FileSystem, error) {
	return awsefs.FileSystem{ID: efsTestFS, ARN: efsTestFSARN, Encrypted: true, LifeCycleState: "available"}, nil
}

func (f *fakeEFS) FileSystemPolicy(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.policy == "" {
		return "", &awsefs.APIError{Status: 404, Code: "PolicyNotFound"}
	}

	return f.policy, nil
}

func (f *fakeEFS) CreateAccessPoint(_ context.Context, spec efshome.Spec, token string, tags map[string]string,
) (efshome.AccessPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if id, ok := f.burned[token]; ok {
		return efshome.AccessPoint{}, &awsefs.APIError{Status: 409, Code: "AccessPointAlreadyExists",
			AccessPointID: id}
	}

	for _, ap := range f.points {
		if ap.ClientToken == token {
			e := &awsefs.APIError{Status: 409, Code: "AccessPointAlreadyExists"}
			if f.named409 {
				e.AccessPointID = ap.ID
			}

			return efshome.AccessPoint{}, e
		}
	}

	f.created++
	id := "fsap-" + strings.Repeat("0", 16) + string(rune('a'+f.created))
	ap := efshome.AccessPoint{
		ID: id, ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + id, FileSystemID: spec.FileSystemID,
		ClientToken: token, LifeCycleState: efshome.LifeCycleAvailable, Tags: tags,
		PosixUser: &efshome.PosixUser{UID: spec.UID, GID: spec.UID}, RootPath: spec.Root,
		CreationInfo: &efshome.CreationInfo{OwnerUID: spec.UID, OwnerGID: spec.UID, Permissions: efshome.HomeMode},
	}
	f.points[id] = ap

	if f.loseCreate {
		e := &awsefs.APIError{Status: 409, Code: "AccessPointAlreadyExists"}
		if f.named409 {
			e.AccessPointID = id
		}

		return efshome.AccessPoint{}, e
	}

	return f.answer(ap), nil
}

func (f *fakeEFS) DescribeAccessPoint(_ context.Context, id string) (efshome.AccessPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.describes++

	if f.describesLeft != nil {
		if *f.describesLeft <= 0 {
			return efshome.AccessPoint{}, errors.New("efs: the describe did not answer")
		}

		*f.describesLeft--
	}

	ap, ok := f.points[id]
	if !ok {
		return efshome.AccessPoint{}, &awsefs.APIError{Status: 404, Code: "AccessPointNotFound"}
	}

	return f.answer(ap), nil
}

func (f *fakeEFS) AccessPoints(context.Context, string) ([]efshome.AccessPoint, error) {
	f.mu.Lock()
	fails := f.listFails
	f.mu.Unlock()

	if fails {
		return nil, errors.New("efs: the second page did not answer")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	var out []efshome.AccessPoint
	for _, ap := range f.points {
		if f.unlisted != nil && f.unlisted(ap) {
			continue
		}

		out = append(out, f.answerListed(ap))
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

	// A KEY ID OF ITS OWN EACH MINT, as STS gives.
	return awssig.Credentials{AccessKeyID: fmt.Sprintf("ASIAEXAMPLEEXAMPLE%02d", len(s.policies)),
		SecretAccessKey: "s", SessionToken: "t"}, s.now().Add(d), nil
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

	want, err := efshome.SessionPolicy(efsTestFSARN, first.EFS.AccessPointARN, false)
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

// AS EFS ANSWERS (measured 2026-12-02): a create asked again names the access point its
// token made; and if EFS still binds a token to an access point removed since, the home
// is made again under the owner's next token.
func TestAHomeIsFoundByTheAccessPointA409NamesAndMadeAgainPastARemovedOne(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	efs.named409, efs.loseCreate = true, true

	clock := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return clock }

	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || efs.created != 1 {
		t.Fatalf("a create answered 409 naming its access point = %v, %d made", err, efs.created)
	}

	efs.mu.Lock()
	efs.loseCreate = false
	efs.burned = map[string]string{efs.points[home.EFS.AccessPoint].ClientToken: home.EFS.AccessPoint}
	delete(efs.points, home.EFS.AccessPoint)
	efs.mu.Unlock()

	// NOT YET LONG GONE: it might only not be visible yet, so nothing more is made.
	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil || efs.created != 1 {
		t.Fatalf("a token naming an access point just not found = %v, %d made; want could-not-tell", err, efs.created)
	}

	clock = clock.Add(goneSettle + time.Second)

	again, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || again.EFS.AccessPoint == home.EFS.AccessPoint || efs.created != 2 {
		t.Fatalf("a home whose token names a removed access point = %+v, %v; want made again", again.EFS, err)
	}

	efs.mu.Lock()
	token := efs.points[again.EFS.AccessPoint].ClientToken
	efs.mu.Unlock()

	if token != efshome.ClientToken(h.deployment, efsTestFS, agentauth.Owner{Org: 42, User: 7}, 1) {
		t.Errorf("the home made again carries token %q, want the owner's next generation", token)
	}
}

// A FILE SYSTEM AS FULL AS EFS ALLOWS REFUSES A NEW OWNER, SAYING SO.
func TestAFileSystemAtItsAccessPointLimitRefusesANewOwner(t *testing.T) {
	t.Parallel()

	h, _, _, _ := testEFSHomes(t)
	h.efs = &fullEFS{fakeEFS: newFakeEFS()}

	_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if !errors.Is(err, workspacectl.ErrHomeRefused) || !strings.Contains(err.Error(), "as many access points") {
		t.Fatalf("a file system at its limit = %v, want refused saying so", err)
	}
}

type fullEFS struct{ *fakeEFS }

func (*fullEFS) CreateAccessPoint(context.Context, efshome.Spec, string, map[string]string,
) (efshome.AccessPoint, error) {
	return efshome.AccessPoint{}, &awsefs.APIError{Status: 403, Code: "AccessPointLimitExceeded"}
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

// A LEDGER RESTORED FROM BEFORE AN OWNER WAS GIVEN A UID never gives it again: a new
// owner's uid avoids every uid an access point on the file system forces, and an owner
// whose access point survived (made under their own client token) is given its uid back.
func TestARestoredLedgerNeverGivesAUIDEFSStillHolds(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	// THE LEDGER FORGETS, as one restored from before it would; EFS keeps the access point.
	h.ledger = newHomesAllocator(t)

	stranger, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil || stranger.EFS.UID == 1000000000 {
		t.Fatalf("a new owner after the restore = %+v, %v; want a uid other than owner 42/7's", stranger.EFS, err)
	}

	back, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || back.EFS.UID != 1000000000 {
		t.Fatalf("the owner whose access point survived = %+v, %v; want their own uid back", back.EFS, err)
	}

	if efs.created != 2 {
		t.Errorf("%d access points made, want the stranger's alone besides the first", efs.created)
	}
}

// A FILE SYSTEM WHOSE POLICY WAS REMOVED AFTER IT WAS PROVED IS GIVEN NO NEW CREDENTIAL once
// its proof is old, and the start waits rather than ends: an operator mends the policy.
func TestNoCredentialIsMintedOnceThePolicyIsGone(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.policy = ""
	efs.mu.Unlock()

	now = now.Add(fileSystemProofLife + time.Second)

	_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err == nil || errors.Is(err, workspacectl.ErrHomeRefused) || !strings.Contains(err.Error(), "no policy") {
		t.Fatalf("a home on a file system with its policy gone = %v, want could-not-tell naming it", err)
	}

	if len(sts.policies) != 1 {
		t.Errorf("%d credentials minted, want none after the policy went", len(sts.policies))
	}
}

// A STATE THAT PASSES WAITS; AN ACCESS POINT MADE UNDER ANOTHER TOKEN IS REFUSED; AND EVERY
// ACCESS POINT MADE IS READ BACK BEFORE IT IS RECORDED.
func TestWhatAnAccessPointMustBeBeforeItIsRecorded(t *testing.T) {
	t.Parallel()

	h, efs, _, a := testEFSHomes(t)
	efs.creating = true

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil ||
		errors.Is(err, workspacectl.ErrHomeRefused) {
		t.Fatalf("an access point still being made = %v, want could-not-tell", err)
	}

	if _, found, err := a.ReadEFSHomeAccessPoint(t.Context(), efsTestFS, 42, 7); err != nil || found {
		t.Fatalf("an access point still being made was recorded (%v)", err)
	}

	efs.creating, efs.foreignToken = false, true

	// ANOTHER OWNER, whose create is answered at once and read back under another token.
	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Fatalf("an access point made under another token = %v, want refused", err)
	}

	efs.foreignToken = false
	before := efs.describes

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	if efs.describes == before {
		t.Error("an access point was recorded without being read back")
	}
}

// A CEPHFS HOME CARRIES ITS OWNER AND NOTHING THAT LAPSES.
func TestACephFSHomeCarriesItsOwnerAlone(t *testing.T) {
	t.Parallel()

	home, err := CephFSHomes{}.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || home.Backend != config.HomesCephFS || home.Owner != (nodeapi.HomeOwner{Org: 42, User: 7}) ||
		home.EFS != nil || (CephFSHomes{}).RenewAfter() != 0 {
		t.Fatalf("a cephfs home = %+v, %v", home, err)
	}

	if err := (nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &home}).Check(); err != nil {
		t.Errorf("the wire refuses a cephfs home: %v", err)
	}

	if _, err := (CephFSHomes{}).Home(t.Context(), ownedWorkspace(0, 7), workspace.Compute{}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Errorf("an owner without ids = %v, want refused", err)
	}
}

// AN OWNER'S UID AN ACCESS POINT NOT THEIRS ALREADY FORCES ON THIS FILE SYSTEM refuses their
// home here: given on another file system, it would make two owners one identity.
func TestAUIDAnotherAccessPointForcesHereRefusesTheHome(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	efs.mu.Lock()
	efs.points["fsap-00000000000000099"] = efshome.AccessPoint{ID: "fsap-00000000000000099", FileSystemID: efsTestFS,
		ClientToken:    efshome.ClientToken("d1", efsTestFS, agentauth.Owner{Org: 9, User: 9}, 0),
		LifeCycleState: "available",
		PosixUser:      &efshome.PosixUser{UID: 1000000005, GID: 1000000005}, RootPath: "/homes/9/9",
		Tags: map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: "9-9"}}
	efs.mu.Unlock()

	// THE OWNER'S UID WAS GIVEN ELSEWHERE, as on another file system.
	if _, err := h.ledger.EFSHomeUID(t.Context(), 42, 7, alloc.EFSUIDRequest{
		Range: config.UIDRange{First: 1000000005, Last: 1000000005 + 1}}); err != nil {
		t.Fatal(err)
	}

	_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if !errors.Is(err, workspacectl.ErrHomeRefused) || !strings.Contains(err.Error(), "already forces") {
		t.Fatalf("a home whose uid another access point forces = %v, want refused saying so", err)
	}

	if efs.created != 0 {
		t.Errorf("%d access points made for it", efs.created)
	}
}

// A CREATE ANSWERED AND NOT YET VISIBLE IS NOT A REMOVED ONE: nothing more is made.
func TestACreateNotYetVisibleMakesNoSecond(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	h.efs = &invisibleEFS{fakeEFS: efs}

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil ||
		errors.Is(err, workspacectl.ErrHomeRefused) {
		t.Fatalf("a create not yet visible = %v, want could-not-tell", err)
	}

	if efs.created != 1 {
		t.Errorf("%d access points made, want the one", efs.created)
	}
}

// invisibleEFS answers every access point it made as not found.
type invisibleEFS struct{ *fakeEFS }

func (*invisibleEFS) DescribeAccessPoint(context.Context, string) (efshome.AccessPoint, error) {
	return efshome.AccessPoint{}, &awsefs.APIError{Status: 404, Code: "AccessPointNotFound"}
}

// A FILE SYSTEM HOLDING AN ACCESS POINT THAT FORCES NO UID, OR ANOTHER DEPLOYMENT'S, IS NOT
// PROVED, and no credential is minted on it: a client through the first acts as its own
// uid, and another deployment allocates uids from a ledger of its own.
func TestAFileSystemWithAnAccessPointNotThisDeploymentsHomeIsNotProved(t *testing.T) {
	t.Parallel()

	for name, ap := range map[string]efshome.AccessPoint{
		"forcing no uid": {ID: "fsap-00000000000000098", FileSystemID: efsTestFS, LifeCycleState: "available",
			Tags: map[string]string{efshome.TagDeployment: "d1"}},
		"another deployment's": {ID: "fsap-00000000000000097", FileSystemID: efsTestFS, LifeCycleState: "available",
			PosixUser: &efshome.PosixUser{UID: 1000000009, GID: 1000000009}, RootPath: "/homes/9/9",
			Tags: map[string]string{efshome.TagDeployment: "d2", efshome.TagHome: "9-9"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, efs, sts, _ := testEFSHomes(t)

			efs.mu.Lock()
			efs.points[ap.ID] = ap
			efs.mu.Unlock()

			_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
			if err == nil || errors.Is(err, workspacectl.ErrHomeRefused) {
				t.Fatalf("a home on that file system = %v, want could-not-tell", err)
			}

			if len(sts.policies) != 0 || efs.created != 0 {
				t.Errorf("%d credentials minted and %d access points made on it", len(sts.policies), efs.created)
			}
		})
	}
}

// AN ACCESS POINT SURVIVING UNDER THE OWNER'S TOKEN IS ADOPTED, never made again beside it.
func TestASurvivingAccessPointIsAdoptedNotMadeAgain(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	first, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	// MADE UNDER THE OWNER'S SECOND GENERATION, as a home made again would be, so a create
	// under the first would make a second access point beside it rather than find it.
	efs.mu.Lock()
	ap := efs.points[first.EFS.AccessPoint]
	ap.ClientToken = efshome.ClientToken(h.deployment, efsTestFS, agentauth.Owner{Org: 42, User: 7}, 1)
	efs.points[ap.ID] = ap
	efs.mu.Unlock()

	// THE LEDGER FORGETS IT; EFS KEEPS IT.
	h.ledger = newHomesAllocator(t)

	again, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
	if err != nil || again.EFS.AccessPoint != first.EFS.AccessPoint || again.EFS.UID != first.EFS.UID {
		t.Fatalf("after the ledger forgot = %+v, %v; want the surviving access point and uid", again.EFS, err)
	}

	if efs.created != 1 {
		t.Errorf("%d access points made, want the one", efs.created)
	}
}

func TestTheAccessPointJudge(t *testing.T) {
	t.Parallel()

	const fs = efsTestFS

	point := func(id string, uid int64, deployment string, owner agentauth.Owner, gen int) efshome.AccessPoint {
		ap := efshome.AccessPoint{ID: id, Tags: map[string]string{}, RootPath: efshome.RootPath(owner),
			ClientToken: efshome.ClientToken(deployment, fs, owner, gen)}
		if uid > 0 {
			ap.PosixUser = &efshome.PosixUser{UID: uid, GID: uid}
		}

		if deployment != "" {
			ap.Tags[efshome.TagDeployment] = deployment
		}

		ap.Tags[efshome.TagHome] = efshome.HomeTag(owner)

		return ap
	}

	a, b := agentauth.Owner{Org: 1, User: 1}, agentauth.Owner{Org: 1, User: 2}

	forged := point("b", 1, "d1", a, 0)
	forged.ClientToken = "someone-elses"

	moved := point("b", 2, "d1", b, 0)
	moved.RootPath = efshome.RootPath(a)

	untaggedOwner := point("a", 1, "d1", a, 0)
	delete(untaggedOwner.Tags, efshome.TagHome)

	for _, tc := range []struct {
		name       string
		deployment string
		aps        []efshome.AccessPoint
		refused    bool
	}{
		{"two owners' homes", "d1", []efshome.AccessPoint{point("a", 1, "d1", a, 0), point("b", 2, "d1", b, 0)}, false},
		{"one owner's two generations on one uid", "d1",
			[]efshome.AccessPoint{point("a", 1, "d1", a, 0), point("b", 1, "d1", a, 1)}, false},
		{"two owners on one uid", "d1", []efshome.AccessPoint{point("a", 1, "d1", a, 0), point("b", 1, "d1", b, 0)}, true},
		{"a copied owner tag on one uid", "d1", []efshome.AccessPoint{point("a", 1, "d1", a, 0), forged}, true},
		{"rooted at another's home", "d1", []efshome.AccessPoint{moved}, true},
		{"no owner tag", "d1", []efshome.AccessPoint{untaggedOwner}, true},
		{"one forcing no uid", "d1", []efshome.AccessPoint{point("a", 0, "d1", a, 0)}, true},
		{"another deployment's", "d1", []efshome.AccessPoint{point("a", 1, "d2", a, 0)}, true},
		{"one untagged", "d1", []efshome.AccessPoint{point("a", 1, "", a, 0)}, true},
		{"one deployment's, named by none", "", []efshome.AccessPoint{point("a", 1, "d2", a, 0),
			point("b", 2, "d2", b, 0)}, false},
		{"two deployments', named by none", "", []efshome.AccessPoint{point("a", 1, "d2", a, 0),
			point("b", 2, "d3", b, 0)}, true},
	} {
		if got := len(JudgeEFSAccessPoints(tc.aps, tc.deployment, fs)) > 0; got != tc.refused {
			t.Errorf("%s: refused = %v, want %v", tc.name, got, tc.refused)
		}
	}
}

// TWO ACCESS POINTS UNDER AN OWNER'S TOKENS, FORCING DIFFERENT UIDS, ARE REFUSED BEFORE ANY
// UID IS GIVEN: which is theirs is the operator's to say, and a uid given now would outlive
// the answer.
func TestAnAmbiguousSurvivorIsRefusedBeforeAnyUIDIsGiven(t *testing.T) {
	t.Parallel()

	h, efs, _, a := testEFSHomes(t)
	owner := agentauth.Owner{Org: 42, User: 7}

	efs.mu.Lock()
	for gen, uid := range []int64{1000000003, 1000000004} {
		id := fmt.Sprintf("fsap-0000000000000009%d", gen)
		efs.points[id] = efshome.AccessPoint{ID: id, FileSystemID: efsTestFS, LifeCycleState: "available",
			ClientToken: efshome.ClientToken("d1", efsTestFS, owner, gen), RootPath: efshome.RootPath(owner),
			PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
			Tags:      map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: efshome.HomeTag(owner)}}
	}
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
		t.Fatal("a home with two survivors under the owner's tokens was made")
	}

	if uid, known, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || known {
		t.Errorf("the owner was given uid %d (%v, %v) though which survivor is theirs is not known", uid, known, err)
	}
}

// BILLET'S OWN CHECK ACCESS POINT IS NOT A STRANGER'S, AND ITS UID IS ITS ALONE: the judge
// passes it at the check's root under one of the check's tokens forcing config.EFSCheckUID,
// and refuses one there under another token or forcing another uid, and any owner's access
// point forcing the check's uid, whether or not the check's is in the same listing.
func TestTheCheckAccessPointPassesTheJudge(t *testing.T) {
	t.Parallel()

	uid := config.EFSCheckUID
	check := efshome.AccessPoint{ID: "fsap-00000000000000010", RootPath: efshome.CheckRoot,
		ClientToken: efshome.CheckClientToken("d1", efsTestFS), PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
		Tags: map[string]string{efshome.TagDeployment: "d1"}}

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{check}, "d1", efsTestFS); len(errs) > 0 {
		t.Fatalf("billet's own check access point was refused: %v", errs)
	}

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{check}, "", efsTestFS); len(errs) > 0 {
		t.Fatalf("billet's own check access point was refused with no deployment named: %v", errs)
	}

	later := check
	later.ClientToken = efshome.CheckClientTokenAt("d1", efsTestFS, 3)

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{later}, "d1", efsTestFS); len(errs) > 0 {
		t.Errorf("the check access point under a later token was refused: %v", errs)
	}

	forged := check
	forged.ClientToken = "someone-elses"

	elsewhere := check
	elsewhere.PosixUser = &efshome.PosixUser{UID: 1000000000, GID: 1000000000}

	owner := agentauth.Owner{Org: 42, User: 7}
	atCheckUID := efshome.AccessPoint{ID: "fsap-00000000000000011", RootPath: efshome.RootPath(owner),
		ClientToken: efshome.ClientToken("d1", efsTestFS, owner, 0), PosixUser: &efshome.PosixUser{UID: uid, GID: uid},
		Tags: map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: efshome.HomeTag(owner)}}

	for name, aps := range map[string][]efshome.AccessPoint{
		"one at the check's root under another token": {forged},
		"one at the check's root forcing another uid": {elsewhere},
		"an owner's forcing the check's uid, alone":   {atCheckUID},
		"an owner's forcing the check's uid, beside":  {check, atCheckUID},
	} {
		if errs := JudgeEFSAccessPoints(aps, "d1", efsTestFS); len(errs) == 0 {
			t.Errorf("%s passed", name)
		}
	}
}

// A SURVIVOR THAT IS NOT THE OWNER'S HOME AT ITS OWN UID IS REFUSED BEFORE ITS UID IS GIVEN.
func TestASurvivorIsProvedBeforeItsUIDIsGiven(t *testing.T) {
	t.Parallel()

	h, efs, _, a := testEFSHomes(t)
	owner := agentauth.Owner{Org: 42, User: 7}

	efs.mu.Lock()
	efs.points["fsap-00000000000000090"] = efshome.AccessPoint{ID: "fsap-00000000000000090", FileSystemID: efsTestFS,
		LifeCycleState: "available", ClientToken: efshome.ClientToken("d1", efsTestFS, owner, 0),
		RootPath: efshome.RootPath(owner), PosixUser: &efshome.PosixUser{UID: 1000000003, GID: 1000000003},
		// CREATED FOR ANOTHER UID THAN IT FORCES: not the owner's home at its own.
		CreationInfo: &efshome.CreationInfo{OwnerUID: 1000000004, OwnerGID: 1000000004, Permissions: "0700"},
		Tags:         map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: efshome.HomeTag(owner)}}
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
		t.Fatal("a home whose survivor is not the owner's home at its uid was made")
	}

	if uid, known, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || known {
		t.Errorf("the owner was given uid %d (%v, %v) from a survivor not proved", uid, known, err)
	}
}

// AN ACCESS POINT UNDER THE OWNER'S TOKEN THAT FORCES NO UID HOLDS THEIR HOME BEFORE ANY UID
// IS GIVEN: it is no home of this deployment's, so the file system is not proved, and every
// start waits as could-not-tell until an operator removes it.
func TestAnOwnersAccessPointForcingNoUIDRefusesBeforeAUIDIsGiven(t *testing.T) {
	t.Parallel()

	h, efs, _, a := testEFSHomes(t)
	owner := agentauth.Owner{Org: 42, User: 7}

	// PROVED FIRST, so the file system's proof is cached when the stray appears.
	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.points["fsap-00000000000000080"] = efshome.AccessPoint{ID: "fsap-00000000000000080", FileSystemID: efsTestFS,
		LifeCycleState: "available", ClientToken: efshome.ClientToken("d1", efsTestFS, owner, 0),
		RootPath: efshome.RootPath(owner),
		Tags:     map[string]string{efshome.TagDeployment: "d1", efshome.TagHome: efshome.HomeTag(owner)}}
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil ||
		!strings.Contains(err.Error(), "forces no uid") {
		t.Fatalf("a home whose access point forces no uid = %v, want held, saying so", err)
	}

	if uid, known, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || known {
		t.Errorf("the owner was given uid %d (%v, %v)", uid, known, err)
	}
}

// A FRESH LISTING THE JUDGE REFUSES DROPS THE CACHED PROOF: nothing is minted on what was
// proved before it.
func TestAListingTheJudgeRefusesDropsTheProof(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.points["fsap-00000000000000070"] = efshome.AccessPoint{ID: "fsap-00000000000000070", FileSystemID: efsTestFS,
		LifeCycleState: "available", Tags: map[string]string{efshome.TagDeployment: "d1"}}
	efs.mu.Unlock()

	minted := len(sts.policies)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 9), workspace.Compute{}); err == nil {
		t.Fatal("a home was made beside an access point forcing no uid")
	}

	if len(sts.policies) != minted {
		t.Errorf("%d credentials minted on a listing the judge refused", len(sts.policies)-minted)
	}

	h.mu.Lock()
	proved := !h.proved.at.IsZero()
	h.mu.Unlock()

	if proved {
		t.Error("the cached proof outlived a listing that contradicts it")
	}
}

func (h *EFSHomes) hasProof() bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	return !h.proved.at.IsZero()
}

// A LISTING CUT SHORT DROPS THE PROOF: what it showed before it failed may be what the
// judge refuses.
func TestAListingCutShortDropsTheProof(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.listFails = true
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 9), workspace.Compute{}); err == nil {
		t.Fatal("a new owner's home was made on a listing cut short")
	}

	if h.hasProof() {
		t.Error("the cached proof outlived a listing cut short")
	}
}

// AN ACCESS POINT DESCRIBED AS NO HOME OF THIS DEPLOYMENT'S HOLDS ITS HOME AND DROPS THE
// PROOF, though its fields are still the owner's home: no credential is minted for it.
func TestADescriptionTheJudgeRefusesHoldsTheHome(t *testing.T) {
	t.Parallel()

	h, efs, sts, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.widen = func(ap *efshome.AccessPoint) {
		ap.Tags = map[string]string{efshome.TagDeployment: "d2", efshome.TagHome: ap.Tags[efshome.TagHome]}
	}
	efs.mu.Unlock()

	minted := len(sts.policies)

	_, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err == nil || errors.Is(err, workspacectl.ErrHomeRefused) {
		t.Fatalf("a home whose access point is described as another deployment's = %v, want held", err)
	}

	if len(sts.policies) != minted {
		t.Errorf("%d credentials minted for an access point the judge refuses", len(sts.policies)-minted)
	}

	if h.hasProof() {
		t.Error("the cached proof outlived a description that contradicts it")
	}
}

// A HOME IS CURRENT ONLY UNDER THE PROOF IT WAS MINTED UNDER: one lapsed, dropped or
// replaced since makes it again.
func TestAHomeIsCurrentOnlyUnderTheProofItWasMintedUnder(t *testing.T) {
	t.Parallel()

	h, _, _, _ := testEFSHomes(t)

	home, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	if err := h.Current(t.Context(), home); err != nil {
		t.Fatalf("a home just minted is not current: %v", err)
	}

	h.dropProof()

	if err := h.Current(t.Context(), home); err == nil {
		t.Fatal("a home whose proof was dropped is current")
	}

	if _, err := h.proveFileSystem(t.Context()); err != nil {
		t.Fatalf("proveFileSystem: %v", err)
	}

	if err := h.Current(t.Context(), home); err == nil {
		t.Error("a home minted under a proof since replaced is current")
	}

	if err := h.Current(t.Context(), nodeapi.HomeDelivery{Backend: config.HomesEFS}); err == nil {
		t.Error("a home naming no access point is current")
	}
}

// A HOME IS BOUND TO THE MINT THAT MADE IT: another mint for the same access point under a
// newer proof does not make an older home current.
func TestAnotherMintDoesNotMakeAnOlderHomeCurrent(t *testing.T) {
	t.Parallel()

	h, _, _, _ := testEFSHomes(t)

	older, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	h.dropProof()

	newer, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	if older.EFS.AccessPoint != newer.EFS.AccessPoint || older.EFS.AccessKeyID == newer.EFS.AccessKeyID {
		t.Fatalf("the two mints are %s/%s and %s/%s, want one access point and two credentials",
			older.EFS.AccessPoint, older.EFS.AccessKeyID, newer.EFS.AccessPoint, newer.EFS.AccessKeyID)
	}

	if err := h.Current(t.Context(), newer); err != nil {
		t.Fatalf("the newer home is not current: %v", err)
	}

	if err := h.Current(t.Context(), older); err == nil {
		t.Error("a home minted under a proof since replaced is current beside a newer mint")
	}
}

// AN ACCESS POINT DESCRIBED AS ANOTHER DEPLOYMENT'S WHILE IT IS BEING DELETED IS JUDGED
// BEFORE ITS STATE IS: the proof goes.
func TestADeletingDescriptionTheJudgeRefusesDropsTheProof(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.mu.Lock()
	efs.widen = func(ap *efshome.AccessPoint) {
		ap.LifeCycleState = "deleting"
		ap.Tags = map[string]string{efshome.TagHome: ap.Tags[efshome.TagHome]}
	}
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err == nil {
		t.Fatal("a home was made on an access point being deleted")
	}

	if h.hasProof() {
		t.Error("the cached proof outlived a description the judge refuses")
	}
}

// AN ACCESS POINT STILL BEING MADE THAT IS ALREADY NO HOME OF THIS DEPLOYMENT'S DROPS THE
// PROOF, though the next description of it fails: the first one is judged before its wait.
func TestACreatingDescriptionTheJudgeRefusesDropsTheProof(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	// THE READ-BACK AFTER ITS CREATE ANSWERS, AND NOTHING AFTER.
	one := 1

	efs.mu.Lock()
	efs.creating = true
	efs.describesLeft = &one
	efs.widen = func(ap *efshome.AccessPoint) {
		if ap.Tags[efshome.TagHome] == efshome.HomeTag(agentauth.Owner{Org: 42, User: 9}) {
			ap.Tags = map[string]string{efshome.TagHome: ap.Tags[efshome.TagHome]}
		}
	}
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 9), workspace.Compute{}); err == nil {
		t.Fatal("a home was made on an access point still being made")
	}

	if h.hasProof() {
		t.Error("the cached proof outlived a description of a creating access point the judge refuses")
	}
}

// A HOME WHOSE PROOF HAS LAPSED IS NOT CURRENT, though nothing dropped or replaced it.
func TestAHomeWhoseProofLapsedIsNotCurrent(t *testing.T) {
	t.Parallel()

	h, _, _, _ := testEFSHomes(t)

	home, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	start := h.now()
	h.now = func() time.Time { return start.Add(fileSystemProofLife) }

	if err := h.Current(t.Context(), home); err == nil {
		t.Error("a home whose proof has lapsed is current")
	}
}

// BILLET'S OWN CHECK ACCESS POINT, AT config.EFSCheckUID, LEAVES THE FILE SYSTEM PROVED
// on a ledger that records nothing of it; at another uid it does not.
func TestTheCheckAccessPointAtItsUIDLeavesTheFileSystemProved(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	checkUID := config.EFSCheckUID

	check := efshome.AccessPoint{ID: "fsap-00000000000000060", FileSystemID: efsTestFS, LifeCycleState: "available",
		ClientToken: efshome.CheckClientToken("d1", efsTestFS), RootPath: efshome.CheckRoot,
		PosixUser: &efshome.PosixUser{UID: checkUID, GID: checkUID},
		Tags:      map[string]string{efshome.TagDeployment: "d1"}}

	efs.mu.Lock()
	efs.points[check.ID] = check
	efs.mu.Unlock()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err != nil {
		t.Fatalf("a file system holding billet's check access point at its uid: %v", err)
	}

	check.PosixUser = &efshome.PosixUser{UID: checkUID + 1, GID: checkUID + 1}

	efs.mu.Lock()
	efs.points[check.ID] = check
	efs.mu.Unlock()

	h.dropProof()

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 8), workspace.Compute{}); err == nil ||
		!strings.Contains(err.Error(), "the check's") {
		t.Errorf("a check access point at another uid = %v, want held, naming the uid", err)
	}
}
