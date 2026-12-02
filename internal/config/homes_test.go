package config

import (
	"strings"
	"testing"
)

// goodEFSHomes is a homes block as server.workspaces holds it.
const goodEFSHomes = "homes:\n  backend: efs\n  efs:\n    region: us-west-2\n    file_system_id: fs-0123456789abcdef0\n" +
	"    client_role_arn: arn:aws:iam::123456789012:role/billet-homes-client\n"

// withEFSHomes is a config that runs workspaces with block appended to its workspaces
// section.
func withEFSHomes(t *testing.T, block string) string {
	t.Helper()

	return workspacesYAML(goodWorkspaces + block)
}

func TestAnEFSHomesBlockLoadsWithTheDefaultRange(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withEFSHomes(t, goodEFSHomes)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	e := cfg.Server.Workspaces.Homes.EFS
	if e == nil || e.FileSystemID != "fs-0123456789abcdef0" || e.Region != "us-west-2" {
		t.Fatalf("the efs block was not read: %+v", e)
	}

	if got := e.EffectiveUIDs(); got != DefaultEFSHomeUIDs {
		t.Errorf("the range is %+v, not the default %+v", got, DefaultEFSHomeUIDs)
	}
}

// THE DEFAULT RANGE IS CLEAR OF THE GUEST IMAGE'S OWN IDS, which is what the overlap rule
// below holds a configured one to: a default that failed it would refuse every deployment
// that wrote none.
func TestTheDefaultRangeIsClearOfTheGuestImagesIDs(t *testing.T) {
	t.Parallel()

	if errs := checkUIDRange(DefaultEFSHomeUIDs); len(errs) > 0 {
		t.Fatalf("the default range is refused: %v", errs)
	}
}

func TestAnEFSHomesBlockBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	good := goodEFSHomes

	for _, tc := range []struct{ name, block, want string }{
		{"no backend", "homes: {}\n", "server.workspaces.homes.backend \"\" is not a homes backend"},
		{"another backend", strings.Replace(good, "backend: efs", "backend: nfs", 1), "is not a homes backend"},
		{"efs without its block", "homes:\n  backend: efs\n", "its efs block is missing"},
		{"cephfs with an efs block", strings.Replace(good, "backend: efs", "backend: cephfs", 1),
			"an efs block is written beside it"},
		{"no region", strings.Replace(good, "region: us-west-2", "region: uswest2", 1), "server.workspaces.homes.efs.region"},
		{"a file system id that is not one", strings.Replace(good, "fs-0123456789abcdef0", "fs-XYZ", 1),
			"server.workspaces.homes.efs.file_system_id"},
		{"an access point named as the file system",
			strings.Replace(good, "fs-0123456789abcdef0", "fsap-0123456789abcdef0", 1),
			"server.workspaces.homes.efs.file_system_id"},
		{"a user's ARN for the role", strings.Replace(good, ":role/", ":user/", 1),
			"server.workspaces.homes.efs.client_role_arn"},
		{"a role in another partition", strings.Replace(good, "arn:aws:iam", "arn:aws-cn:iam", 1),
			"aws-cn partition"},
		{"a plaintext endpoint", good + "    efs_endpoint: http://efs.example\n", "must use https"},
		{"an sts endpoint with a path", good + "    sts_endpoint: https://sts.example/v1\n", "no path"},
		{"a range including root", good + "    uid_range: {first: 0, last: 2000000000}\n", "never 0"},
		{"a range past 2^31", good + "    uid_range: {first: 1000000000, last: 2147483648}\n", "below 2^31"},
		{"a range backwards", good + "    uid_range: {first: 1000000001, last: 1000000000}\n", "holds no uid"},
		{"a range holding the check's uid", good + "    uid_range: {first: 1500000000, last: 2100000000}\n",
			"the uid billet's own check access point forces"},
		{"a range of the check's uid alone", good + "    uid_range: {first: 2000000000, last: 2000000000}\n",
			"the uid billet's own check access point forces"},
		{"a range over the guest's users", good + "    uid_range: {first: 1000, last: 50000}\n",
			"overlaps 0 to 65535"},
		{"a range over the guest's subordinate ids", good + "    uid_range: {first: 70000, last: 200000}\n",
			"overlaps 100000 to 600165535"},
		{"a range touching the subordinate ids' last", good + "    uid_range: {first: 600165535, last: 700000000}\n",
			"overlaps 100000 to 600165535"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withEFSHomes(t, tc.block)))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}
}

// THE OVERLAP RULE'S OTHER DIRECTION: a range just past the subordinate ids, and one
// between the users and the subordinate ids, both load.
func TestARangeClearOfTheGuestImagesIDsLoads(t *testing.T) {
	t.Parallel()

	for _, r := range []string{"{first: 600165536, last: 600165537}", "{first: 65536, last: 99999}",
		"{first: 1000000000, last: 1000000000}", "{first: 2000000001, last: 2100000000}"} {
		if _, err := Load(writeConfig(t, withEFSHomes(t, goodEFSHomes+"    uid_range: "+r+"\n"))); err != nil {
			t.Errorf("%s was refused: %v", r, err)
		}
	}
}

func TestACephFSHomesBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withEFSHomes(t, goodCephFSHomes)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if h := cfg.Server.Workspaces.Homes; h == nil || h.Backend != HomesCephFS || h.EFS != nil || h.CephFS == nil {
		t.Fatalf("the homes block was not read: %+v", h)
	}
}
