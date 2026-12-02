package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/workspace"
)

// TestLiveEFSHomes measures #1176 and #1177 against a real EFS file system: the control
// plane's EFSHomes, over billet's own EFS and STS clients, makes two owners' homes,
// proves each access point as EFS describes it, finds a create asked again by its client
// token, and mints each owner a credential STS accepts under a session policy naming
// that owner's access point alone. internal/ops/host's TestLiveEFSHomesCheck judges the
// same file system's policy as AWS renders it.
//
// It runs against resources its caller made and removes only the access points it made,
// by id. The caller makes, in a development account: an encrypted file system with
// billet's deny-only policy (efshome.DenyOnlyPolicy) and no mount target, and a role
// the caller may assume whose identity policy allows ClientMount and ClientWrite through
// any access point of it. The caller's credential is in the environment
// (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN):
//
//	BILLET_LIVE_EFS_HOMES=1 BILLET_LIVE_EFS_REGION=us-west-2 \
//	BILLET_LIVE_EFS_FS=fs-... BILLET_LIVE_EFS_ROLE=arn:aws:iam::...:role/... \
//	go test -count=1 -run '^TestLiveEFSHomes$' -v ./internal/app
func TestLiveEFSHomes(t *testing.T) {
	if os.Getenv("BILLET_LIVE_EFS_HOMES") != "1" {
		t.Skip("BILLET_LIVE_EFS_HOMES is not 1; this test makes access points on a real EFS file system and is " +
			"opt-in")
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
	creds := awscreds.Default()
	efs := awsefs.New(region, "", creds, nil)
	sts := awssts.New(region, "", creds, nil)

	cfg := config.EFSHomesConfig{Region: region, FileSystemID: fsID, ClientRoleARN: role,
		UIDs: &config.UIDRange{First: 1000000000, Last: 1000000010}}

	// A DEPLOYMENT OF THIS RUN'S OWN, so its client tokens are this run's and no other
	// run's access point is ever found by one, or removed.
	deployment := "live-" + strconv.FormatInt(time.Now().UnixNano(), 36)

	h, err := NewEFSHomes(cfg, deployment, newHomesAllocator(t))
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	h.efs, h.sts = efs, sts

	fs, err := efs.DescribeFileSystem(t.Context(), fsID)
	if err != nil {
		t.Fatalf("describe %s: %v", fsID, err)
	}

	var made []string

	t.Cleanup(func() {
		for _, id := range made {
			if err := deleteAccessPoint(t, region, id); err != nil {
				t.Errorf("remove access point %s: %v", id, err)
			}
		}
	})

	ctx := t.Context()

	owners := []agentauth.Owner{{Org: 4242, User: 1}, {Org: 4242, User: 2}}
	points := map[agentauth.Owner]string{}

	for _, owner := range owners {
		ap, uid, err := h.Ensure(ctx, owner)
		if err != nil {
			t.Fatalf("Ensure %s: %v", owner, err)
		}

		made = append(made, ap.ID)
		points[owner] = ap.ARN

		described, err := efs.DescribeAccessPoint(ctx, ap.ID)
		if err != nil {
			t.Fatalf("describe %s: %v", ap.ID, err)
		}

		if err := efshome.HomeSpec(fsID, owner, uid).Prove(described); err != nil {
			t.Fatalf("%s's access point as EFS describes it: %v", owner, err)
		}

		t.Logf("%s: access point %s, uid %d, root %s", owner, ap.ID, uid, described.RootPath)
	}

	if points[owners[0]] == points[owners[1]] {
		t.Fatal("two owners were given one access point")
	}

	// A CREATE ASKED AGAIN UNDER THE SAME TOKEN: what EFS answers is measured and logged,
	// and whatever it is, Ensure finds the one access point.
	owner := owners[0]
	uid, known, err := h.ledger.ReadEFSHomeUID(ctx, owner.Org, owner.User)
	if err != nil || !known {
		t.Fatalf("owner %s's uid = %d, %v, %v", owner, uid, known, err)
	}

	_, err = efs.CreateAccessPoint(ctx, efshome.HomeSpec(fsID, owner, uid), efshome.ClientToken(h.deployment, fsID, owner, 0),
		map[string]string{efshome.TagDeployment: h.deployment})

	// MEASURED 2026-12-02: 409 AccessPointAlreadyExists naming the access point the token
	// made. Anything else (a refusal of another kind) is not that measurement.
	var api *awsefs.APIError
	if !errors.As(err, &api) || api.Status != 409 || api.Code != awsefs.ErrAlreadyExists.Code ||
		api.AccessPointID != made[0] {
		t.Fatalf("a create asked again under its client token = %v, want 409 AccessPointAlreadyExists naming %s",
			err, made[0])
	}

	t.Logf("a create asked again under its client token answered %d %s, naming %q", api.Status, api.Code,
		api.AccessPointID)

	aps, err := efs.AccessPoints(ctx, fsID)
	if err != nil {
		t.Fatal(err)
	}

	ours := 0

	for _, ap := range aps {
		if ap.Tags[efshome.TagDeployment] == deployment {
			ours++
		}
	}

	if ours != len(owners) {
		t.Fatalf("%d of this run's access points on the file system after two owners and a repeated create", ours)
	}

	// EACH OWNER'S CREDENTIAL, UNDER A SESSION POLICY NAMING THEIR ACCESS POINT ALONE.
	for _, owner := range owners {
		// NO NODE COULD BE SENT TO A FILE SYSTEM WITHOUT A MOUNT TARGET, so its home is
		// never made into a delivery.
		if _, err := h.Home(ctx, workspace.Workspace{ID: strings.Repeat("ab", 16), OrganisationID: owner.Org,
			OwnerID: owner.User}, workspace.Compute{}); err == nil {
			t.Fatalf("%s's home on a file system with no mount target was made", owner)
		}

		session, err := efshome.SessionName(owner, strings.Repeat("ab", 16))
		if err != nil {
			t.Fatal(err)
		}

		cred, err := efshome.Mint(ctx, sts, efshome.MintRequest{RoleARN: role, AccessPointARN: points[owner],
			FileSystemARN: fs.ARN, SessionName: session})
		if err != nil {
			t.Fatalf("mint for %s: %v", owner, err)
		}

		if left := time.Until(cred.Expiration); left < 55*time.Minute || left > 65*time.Minute {
			t.Errorf("%s's credential expires in %s, want about an hour", owner, left)
		}
	}
}

// deleteAccessPoint removes an access point the test made, by id: billet's own client
// never deletes one, so the test signs the one call itself.
func deleteAccessPoint(t *testing.T, region, id string) error {
	t.Helper()

	// ITS OWN BOUND, NEVER t.Context(): a cleanup runs after the test's context is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()

	creds, err := awscreds.Default().Credentials(ctx)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		awsefs.Endpoint(region)+"/2015-02-01/access-points/"+id, http.NoBody)
	if err != nil {
		return err
	}

	if err := awssig.Sign(req, nil, creds, region, "elasticfilesystem", time.Now()); err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return fmt.Errorf("%s, its body unread: %w", resp.Status, err)
		}

		return fmt.Errorf("%s: %s", resp.Status, body)
	}

	t.Logf("removed access point %s", id)

	return nil
}
