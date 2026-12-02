package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
)

// TestLiveEFSHomesCheck runs billet check's EFS homes proof against a real file system
// (#1176). A file system with no policy of its own is refused for it (EFS answers
// PolicyNotFound, its default that admits any client); then billet's deny-only policy is
// written to it, and as AWS stores and renders it back it passes the judge, and the
// control plane mints from the client role under a session policy. The file system is
// made with no mount target, so the check then fails for that and nothing else.
//
// Its environment is internal/app's TestLiveEFSHomes's, and it runs first, on a file
// system made for it with no policy. It writes the file system's policy and nothing else.
func TestLiveEFSHomesCheck(t *testing.T) {
	if os.Getenv("BILLET_LIVE_EFS_HOMES") != "1" {
		t.Skip("BILLET_LIVE_EFS_HOMES is not 1; this test asks a real EFS file system and is opt-in")
	}

	cfg := config.EFSHomesConfig{Region: os.Getenv("BILLET_LIVE_EFS_REGION"),
		FileSystemID: os.Getenv("BILLET_LIVE_EFS_FS"), ClientRoleARN: os.Getenv("BILLET_LIVE_EFS_ROLE")}
	creds := awscreds.Default()
	efs := awsefs.New(cfg.Region, "", creds, nil)
	sts := awssts.New(cfg.Region, "", creds, nil)

	check := func() (string, error) {
		var out bytes.Buffer

		_, err := reportEFSHomes(t.Context(), cli.Env{Stdout: &out}, cfg, "", 0, false, efs, sts)
		t.Logf("billet check:\n%s%v", out.String(), err)

		return out.String(), err
	}

	if _, err := efs.FileSystemPolicy(t.Context(), cfg.FileSystemID); !errors.Is(err, awsefs.ErrPolicyNotFound) {
		t.Fatalf("the file system made for this test answered its policy with %v, want PolicyNotFound", err)
	}

	if _, err := check(); err == nil || !strings.Contains(err.Error(), "no policy") {
		t.Fatalf("a file system with no policy = %v, want refused for it", err)
	}

	fs, err := efs.DescribeFileSystem(t.Context(), cfg.FileSystemID)
	if err != nil {
		t.Fatal(err)
	}

	policy, err := efshome.DenyOnlyPolicy(fs.ARN)
	if err != nil {
		t.Fatal(err)
	}

	if err := putFileSystemPolicy(t, cfg.Region, cfg.FileSystemID, policy); err != nil {
		t.Fatalf("write billet's policy: %v", err)
	}

	stored, err := efs.FileSystemPolicy(t.Context(), cfg.FileSystemID)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("the policy as AWS renders it back:\n%s", stored)

	out, err := check()
	if err == nil || !strings.Contains(err.Error(), "no available mount target") ||
		strings.Contains(err.Error(), "policy") || strings.Contains(err.Error(), "could not mint") ||
		!strings.Contains(out, "policy denies 5 ways in") {
		t.Fatalf("the check on a file system with billet's policy and no mount target = %v", err)
	}
}

// putFileSystemPolicy writes a file system's policy: billet never writes one, so the test
// signs the one call itself.
func putFileSystemPolicy(t *testing.T, region, fs, policy string) error {
	t.Helper()

	creds, err := awscreds.Default().Credentials(t.Context())
	if err != nil {
		return err
	}

	body, err := json.Marshal(map[string]any{"Policy": policy})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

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

	answer, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return fmt.Errorf("%s, its body unread: %w", resp.Status, err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, answer)
	}

	return nil
}
