package host

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
)

const (
	checkFS    = "fs-0123456789abcdef0"
	checkFSARN = "arn:aws:elasticfilesystem:us-west-2:123456789012:file-system/" + checkFS
)

type checkEFS struct {
	fs        awsefs.FileSystem
	fsErr     error
	policy    string
	policyErr error
	targets   []awsefs.MountTarget
	points    []efshome.AccessPoint
}

func (c *checkEFS) DescribeFileSystem(context.Context, string) (awsefs.FileSystem, error) {
	return c.fs, c.fsErr
}

func (c *checkEFS) FileSystemPolicy(context.Context, string) (string, error) {
	return c.policy, c.policyErr
}

func (c *checkEFS) MountTargets(context.Context, string) ([]awsefs.MountTarget, error) {
	return c.targets, nil
}

func (c *checkEFS) AccessPoints(context.Context, string) ([]efshome.AccessPoint, error) {
	return c.points, nil
}

type checkSTS struct {
	err      error
	policy   string
	asked    bool
	duration time.Duration
}

func (s *checkSTS) AssumeRoleWithPolicy(_ context.Context, _, _, policy string, d time.Duration,
) (awssig.Credentials, time.Time, error) {
	s.asked, s.policy, s.duration = true, policy, d

	return awssig.Credentials{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "s", SessionToken: "t"},
		time.Now().Add(d), s.err
}

func goodCheckEFS(t *testing.T) *checkEFS {
	t.Helper()

	policy, err := efshome.DenyOnlyPolicy(checkFSARN)
	if err != nil {
		t.Fatal(err)
	}

	return &checkEFS{fs: awsefs.FileSystem{ID: checkFS, ARN: checkFSARN, Encrypted: true, LifeCycleState: "available"},
		policy: policy, targets: []awsefs.MountTarget{{IP: "10.2.1.10", AvailabilityZone: "us-west-2a",
			LifeCycleState: "available"}}}
}

func checkEFSConfig() config.EFSHomesConfig {
	return config.EFSHomesConfig{Region: "us-west-2", FileSystemID: checkFS,
		ClientRoleARN: "arn:aws:iam::123456789012:role/billet-homes-client"}
}

func TestAProvedEFSHomesFileSystemPasses(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	sts := &checkSTS{}
	if _, err := reportEFSHomes(t.Context(), cli.Env{Stdout: &out}, checkEFSConfig(), "d1", 0, false, goodCheckEFS(t),
		sts); err != nil {
		t.Fatalf("a proved file system failed: %v\n%s", err, out.String())
	}

	// THE CHECK'S MINT CAN MOUNT NOTHING AND WRITE NOTHING: read-only, on an access point
	// no file system has.
	if !sts.asked || strings.Contains(sts.policy, "ClientWrite") || !strings.Contains(sts.policy, checkProbeAccessPoint) {
		t.Errorf("the check minted under %q", sts.policy)
	}

	for _, want := range []string{"policy denies 5 ways in", "mount targets 10.2.1.10", "mints from"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, out.String())
		}
	}
}

func TestAnEFSHomesFileSystemBilletCannotProveFails(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*checkEFS, *checkSTS)
		want   string
	}{
		{"no policy", func(c *checkEFS, _ *checkSTS) { c.policy, c.policyErr = "", awsefs.ErrPolicyNotFound },
			"no policy"},
		{"a policy it cannot read", func(c *checkEFS, _ *checkSTS) { c.policyErr = errors.New("AccessDenied") },
			"could not read"},
		{"a denial missing", func(c *checkEFS, _ *checkSTS) {
			c.policy = strings.Replace(c.policy, `"elasticfilesystem:ClientRootAccess"]`, `"s3:GetObject"]`, 1)
		}, "BilletDenyRoot"},
		{"not encrypted", func(c *checkEFS, _ *checkSTS) { c.fs.Encrypted = false }, "not encrypted"},
		{"no ARN", func(c *checkEFS, _ *checkSTS) { c.fs.ARN = "" }, "without its own ARN"},
		{"another region's ARN", func(c *checkEFS, _ *checkSTS) {
			c.fs.ARN = strings.Replace(c.fs.ARN, ":us-west-2:", ":us-east-1:", 1)
		}, "without its own ARN"},
		{"no mount target", func(c *checkEFS, _ *checkSTS) { c.targets = nil }, "no available mount target"},
		{"an IPv6 mount target alone", func(c *checkEFS, _ *checkSTS) {
			c.targets = []awsefs.MountTarget{{IP: "fd00::1", LifeCycleState: "available"}}
		}, "no available mount target"},
		{"no file system", func(c *checkEFS, _ *checkSTS) { c.fsErr = awsefs.ErrFileSystemNotFound },
			"could not read"},
		{"a role it cannot assume", func(_ *checkEFS, s *checkSTS) { s.err = errors.New("AccessDenied") },
			"could not mint"},
		{"another deployment's access point", func(c *checkEFS, _ *checkSTS) {
			c.points = []efshome.AccessPoint{{ID: "fsap-00000000000000001", PosixUser: &efshome.PosixUser{UID: 1000000001},
				RootPath: "/homes/1/1", Tags: map[string]string{efshome.TagDeployment: "d2", efshome.TagHome: "1-1"}}}
		}, "not this deployment's home"},
		{"an access point forcing no uid", func(c *checkEFS, _ *checkSTS) {
			c.points = []efshome.AccessPoint{{ID: "fsap-00000000000000001",
				Tags: map[string]string{efshome.TagDeployment: "d1"}}}
		}, "forces no uid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			efs, sts := goodCheckEFS(t), &checkSTS{}
			tc.change(efs, sts)

			var out bytes.Buffer

			_, err := reportEFSHomes(t.Context(), cli.Env{Stdout: &out}, checkEFSConfig(), "d1", 0, false, efs, sts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one saying %q", err, tc.want)
			}
		})
	}
}

// DURING MAINTENANCE NOTHING IS ASKED, and the check says so.
func TestTheEFSHomesCheckAsksNothingDuringMaintenance(t *testing.T) {
	t.Parallel()

	efs := goodCheckEFS(t)
	efs.fsErr = errors.New("asked")

	var out bytes.Buffer

	if _, err := reportEFSHomes(t.Context(), cli.Env{Stdout: &out}, checkEFSConfig(), "d1", 0, true, efs, &checkSTS{}); err != nil ||
		!strings.Contains(out.String(), "not asked during maintenance") {
		t.Errorf("maintenance = %v, %q", err, out.String())
	}
}
