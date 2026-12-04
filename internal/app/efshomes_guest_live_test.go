package app

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// GuestEFSHomes is what TestLiveEFSHomesForAGuest writes for internal/e2e's
// TestRealFirecrackerAGuestMountsItsEFSHomeThroughItsNode (#1262): one owner's home minted
// twice as a workspace's start and its renewal mint it, each a delivery as the wire carries
// it, credential included.
type GuestEFSHomes struct {
	// Owner is the owner this mint chose, which the test holds each delivery to.
	Owner      nodeapi.HomeOwner      `json:"owner"`
	Deliveries []nodeapi.HomeDelivery `json:"deliveries"`
}

// guestEFSOrg is the organisation the e2e suite's owners are proved in.
const guestEFSOrg = 9919

// TestLiveEFSHomesForAGuest prepares internal/e2e's real EFS home test (#1262) against a
// real file system with a mount target: it writes billet's deny-only policy, makes the home
// of an owner made for this run alone (so the home is new) with EFSHomes and mints it
// twice, as a workspace's start and then its renewal do, which proves the file system, its
// policy, its access point and its mount target first. It writes both deliveries,
// credentials among them, to the file BILLET_LIVE_EFS_EXPORT names, made 0600 and new and
// its runner's, for its caller to hand to that test as root's alone and remove: never to
// its output, which a test log keeps; a file it could not write whole is removed. It
// removes nothing else: its caller made the file system and removes it, its access points
// and the homes' directories included, by id.
//
//	BILLET_LIVE_EFS_GUEST_MINT=1 BILLET_LIVE_EFS_REGION=us-west-2 \
//	BILLET_LIVE_EFS_FS=fs-... BILLET_LIVE_EFS_ROLE=arn:aws:iam::...:role/... \
//	BILLET_LIVE_EFS_EXPORT=/path/to/a/new/file \
//	go test -count=1 -run '^TestLiveEFSHomesForAGuest$' ./internal/app
func TestLiveEFSHomesForAGuest(t *testing.T) {
	if os.Getenv("BILLET_LIVE_EFS_GUEST_MINT") != "1" {
		t.Skip("BILLET_LIVE_EFS_GUEST_MINT is not 1; this test writes a real file system's policy and mints")
	}

	required := func(name string) string {
		t.Helper()

		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required", name)
		}

		return v
	}

	region, fsID, role := required("BILLET_LIVE_EFS_REGION"), required("BILLET_LIVE_EFS_FS"),
		required("BILLET_LIVE_EFS_ROLE")
	exportPath := required("BILLET_LIVE_EFS_EXPORT")
	creds := awscreds.Default()
	efs := awsefs.New(region, "", creds, nil)

	fs, err := efs.DescribeFileSystem(t.Context(), fsID)
	if err != nil {
		t.Fatalf("describe %s: %v", fsID, err)
	}

	policy, err := efshome.DenyOnlyPolicy(fs.ARN)
	if err != nil {
		t.Fatal(err)
	}

	if err := putEFSPolicy(t, region, fsID, policy); err != nil {
		t.Fatalf("write billet's policy: %v", err)
	}

	cfg := config.EFSHomesConfig{Region: region, FileSystemID: fsID, ClientRoleARN: role,
		UIDs: &config.UIDRange{First: 1000000000, Last: 1000000010}}

	h, err := NewEFSHomes(cfg, "live-"+strconv.FormatInt(time.Now().UnixNano(), 36), newHomesAllocator(t))
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	h.efs, h.sts = efs, awssts.New(region, "", creds, nil)

	// AN OWNER OF THIS RUN'S OWN, by a random id, so the home it reaches holds nothing of an
	// earlier run.
	n, err := rand.Int(rand.Reader, big.NewInt(1<<40))
	if err != nil {
		t.Fatal(err)
	}

	owner := agentauth.Owner{Org: guestEFSOrg, User: 1<<41 + n.Int64()}

	ws := workspace.Workspace{ID: strings.Repeat("cd", 16), OrganisationID: owner.Org, OwnerID: owner.User}

	out := GuestEFSHomes{Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User}}

	for i := range 2 {
		home, err := h.Home(t.Context(), ws, workspace.Compute{})
		if err != nil {
			t.Fatalf("mint the owner's home (%d): %v", i+1, err)
		}

		e := home.EFS
		if e == nil || len(e.MountTargets) == 0 {
			t.Fatalf("the owner's home (%d) names no mount target", i+1)
		}

		t.Logf("delivery %d: access point %s, uid %d, mount targets %v, expires %s", i+1, e.AccessPoint, e.UID,
			e.MountTargets, e.ExpiresAt.UTC().Format(time.RFC3339))

		// EACH DELIVERY THE CHOSEN OWNER'S, which the test checks again on its own side.
		if home.Owner != out.Owner {
			t.Fatalf("delivery %d names owner %d/%d, not the owner chosen", i+1, home.Owner.Org, home.Owner.User)
		}

		out.Deliveries = append(out.Deliveries, home)
	}

	// TWO CREDENTIALS, so the test tells its renewal's delivery from its start's.
	if out.Deliveries[0].EFS.AccessKeyID == out.Deliveries[1].EFS.AccessKeyID {
		t.Fatal("both mints answered one credential")
	}

	body, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(body)

	// IN A DIRECTORY ITS CALLER'S ALONE, so what an inherited permission of the directory's
	// would grant reaches no one else.
	dir, err := os.Lstat(filepath.Dir(exportPath))
	if err != nil {
		t.Fatalf("read the export's directory: %v", err)
	}

	if st, ok := dir.Sys().(*syscall.Stat_t); !ok || !dir.IsDir() || dir.Mode().Perm()&0o077 != 0 ||
		int(st.Uid) != os.Getuid() {
		t.Fatalf("the export's directory %s is not a directory its caller's alone (mode %v)",
			filepath.Dir(exportPath), dir.Mode())
	}

	// A NEW FILE, ITS CALLER'S ALONE: one already there may be anyone's.
	f, err := os.OpenFile(exportPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("make the export file: %v", err)
	}

	_, werr := f.Write(body)

	if err := errors.Join(werr, f.Close()); err != nil {
		// NOTHING PARTIAL IS LEFT: what was written holds credentials.
		if rerr := os.Remove(exportPath); rerr != nil {
			t.Errorf("remove the export file written in part: %v", rerr)
		}

		t.Fatalf("write the export file: %v", err)
	}
}
