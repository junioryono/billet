package app

import (
	"bytes"
	"context"
	"encoding/json"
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

// TestLiveEFSHomeForTunnel prepares internal/efstunnel's TestLiveAnOwnersHomeIsTheirsAlone
// (#1178) against a real file system with a mount target: it writes billet's deny-only
// policy, makes two owners' homes with EFSHomes, and mints owner A's home as a workspace's
// start does, which proves the file system, its policy, its access points and its mount
// target first. It writes what the tunnel's test reads as shell export lines, A's
// credential among them, to the file BILLET_LIVE_EFS_EXPORT names, made 0600 and new, for
// its caller to source into that test's environment and remove: never to its output, which
// a test log keeps. It removes nothing: its caller made the file system and removes it,
// its access points included, by id.
//
//	BILLET_LIVE_EFS_TUNNEL_MINT=1 BILLET_LIVE_EFS_REGION=us-west-2 \
//	BILLET_LIVE_EFS_FS=fs-... BILLET_LIVE_EFS_ROLE=arn:aws:iam::...:role/... \
//	BILLET_LIVE_EFS_EXPORT=/path/to/a/new/file \
//	go test -count=1 -run '^TestLiveEFSHomeForTunnel$' ./internal/app
func TestLiveEFSHomeForTunnel(t *testing.T) {
	if os.Getenv("BILLET_LIVE_EFS_TUNNEL_MINT") != "1" {
		t.Skip("BILLET_LIVE_EFS_TUNNEL_MINT is not 1; this test writes a real file system's policy and mints")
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

	a, b := agentauth.Owner{Org: 4242, User: 1}, agentauth.Owner{Org: 4242, User: 2}

	apB, _, err := h.Ensure(t.Context(), b)
	if err != nil {
		t.Fatalf("owner B's home: %v", err)
	}

	home, err := h.Home(t.Context(), workspace.Workspace{ID: strings.Repeat("ab", 16), OrganisationID: a.Org,
		OwnerID: a.User}, workspace.Compute{})
	if err != nil {
		t.Fatalf("owner A's home: %v", err)
	}

	e := home.EFS
	if e == nil || len(e.MountTargets) == 0 {
		t.Fatalf("owner A's home names no mount target: %+v", home)
	}

	t.Logf("owner A: access point %s, uid %d; owner B: access point %s; mount targets %v", e.AccessPoint, e.UID,
		apB.ID, e.MountTargets)

	var exports strings.Builder

	for _, kv := range [][2]string{
		{"BILLET_EFS_FS", e.FileSystem}, {"BILLET_EFS_REGION", e.Region}, {"BILLET_EFS_TARGET", e.MountTargets[0]},
		{"BILLET_EFS_AP_A", e.AccessPoint}, {"BILLET_EFS_AP_B", apB.ID}, {"BILLET_EFS_UID_A", strconv.FormatInt(e.UID, 10)},
		{"BILLET_EFS_A_KEY_ID", e.AccessKeyID}, {"BILLET_EFS_A_SECRET", e.SecretAccessKey.Reveal()},
		{"BILLET_EFS_A_TOKEN", e.SessionToken.Reveal()},
	} {
		fmt.Fprintf(&exports, "export %s=%q\n", kv[0], kv[1])
	}

	// A NEW FILE, ITS CALLER'S ALONE: one already there may be anyone's.
	f, err := os.OpenFile(exportPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("make the export file: %v", err)
	}

	_, werr := f.WriteString(exports.String())

	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatalf("write the export file: %v", err)
	}
}

// putEFSPolicy writes a file system's policy: billet never writes one, so the test signs
// the one call itself.
func putEFSPolicy(t *testing.T, region, fs, policy string) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	creds, err := awscreds.Default().Credentials(ctx)
	if err != nil {
		return err
	}

	body, err := json.Marshal(map[string]any{"Policy": policy})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		awsefs.Endpoint(region)+"/2015-02-01/file-systems/"+fs+"/policy", bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(body))

	if err := awssig.Sign(req, body, creds, region, "elasticfilesystem", time.Now()); err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		answer, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return fmt.Errorf("%s, its body unread: %w", resp.Status, err)
		}

		return fmt.Errorf("%s: %s", resp.Status, answer)
	}

	return nil
}
