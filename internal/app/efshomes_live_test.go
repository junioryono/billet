package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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

	h, err := NewEFSHomes(cfg, "live-"+strings.ToLower(t.Name()[len("TestLive"):]), newHomesAllocator(t))
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	h.efs, h.sts = efs, sts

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
	uid, err := h.ledger.EFSHomeUID(ctx, owner.Org, owner.User, cfg.EffectiveUIDs())
	if err != nil {
		t.Fatal(err)
	}

	_, err = efs.CreateAccessPoint(ctx, efshome.HomeSpec(fsID, owner, uid), efshome.ClientToken(h.deployment, owner),
		map[string]string{efshome.TagDeployment: h.deployment})

	var api *awsefs.APIError

	switch {
	case err == nil:
		t.Log("a create asked again under its client token answered 200 with the access point")
	case errors.As(err, &api):
		t.Logf("a create asked again under its client token answered %d %s, naming %q", api.Status, api.Code,
			api.AccessPointID)
	default:
		t.Fatalf("a create asked again: %v", err)
	}

	aps, err := efs.AccessPoints(ctx, fsID)
	if err != nil {
		t.Fatal(err)
	}

	if len(aps) != len(owners) {
		t.Fatalf("%d access points on the file system after two owners and a repeated create", len(aps))
	}

	// EACH OWNER'S CREDENTIAL, UNDER A SESSION POLICY NAMING THEIR ACCESS POINT ALONE.
	for _, owner := range owners {
		// NO NODE COULD BE SENT TO A FILE SYSTEM WITHOUT A MOUNT TARGET, so its home is
		// never made into a delivery.
		if _, err := h.Home(ctx, workspace.Workspace{ID: strings.Repeat("ab", 16), OrganisationID: owner.Org,
			OwnerID: owner.User}, workspace.Compute{}); err == nil || !strings.Contains(err.Error(), "mount target") {
			t.Fatalf("%s's home with no mount target = %v", owner, err)
		}

		session, err := efshome.SessionName(owner, strings.Repeat("ab", 16))
		if err != nil {
			t.Fatal(err)
		}

		cred, err := efshome.Mint(ctx, sts, efshome.MintRequest{RoleARN: role, AccessPointARN: points[owner],
			FileSystemID: fsID, SessionName: session})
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

	creds, err := awscreds.Default().Credentials(context.Background())
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

		return fmt.Errorf("%s: %s", resp.Status, body)
	}

	t.Logf("removed access point %s", id)

	return nil
}
