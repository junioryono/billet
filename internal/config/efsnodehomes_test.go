package config

import (
	"strings"
	"testing"
)

// goodNodeEFSHomes is a node.efs_homes block naming goodEFSHomes' file system.
const goodNodeEFSHomes = "  efs_homes:\n    region: us-west-2\n    file_system_id: fs-0123456789abcdef0\n"

// withNodeEFSHomes is base with block after its node's ceph block; the case fails if base
// has no ceph block to follow.
func withNodeEFSHomes(t *testing.T, base, block string) string {
	t.Helper()

	out := strings.Replace(base, cephBlock, cephBlock+block, 1)
	if out == base {
		t.Fatal("the config has no node ceph block to put node.efs_homes after")
	}

	return out
}

// A NODE NAMING ITS DEPLOYMENT'S FILE SYSTEM LOADS, alone and beside the server's homes,
// and says where its homes are by the region and file system it names.
func TestANodesEFSHomesLoad(t *testing.T) {
	t.Parallel()

	for name, base := range map[string]string{
		"alone":                   validConfig,
		"beside the server's own": withEFSHomes(t, goodEFSHomes),
	} {
		cfg, err := Load(writeConfig(t, withNodeEFSHomes(t, base, goodNodeEFSHomes)))
		if err != nil {
			t.Fatalf("%s: Load: %v", name, err)
		}

		h := cfg.Node.EFSHomes
		if h == nil || h.FileSystemID != "fs-0123456789abcdef0" || h.Region != "us-west-2" {
			t.Fatalf("%s: node.efs_homes was not read: %+v", name, h)
		}

		if got := h.EFSHomesWhere(); got != "efs us-west-2 fs-0123456789abcdef0" {
			t.Errorf("%s: where its homes are is %q", name, got)
		}
	}
}

// A NODE.EFS_HOMES BILLET COULD NOT USE IS REFUSED, NAMING ITS FIELD: a file system or
// region that is not one, a backend that runs no workspace, and a file system other than
// the one its deployment's homes are on.
func TestANodesEFSHomesBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, config, want string }{
		{"no region", withNodeEFSHomes(t, validConfig, strings.Replace(goodNodeEFSHomes, "us-west-2", "uswest2", 1)),
			"node.efs_homes.region"},
		{"no file system", withNodeEFSHomes(t, validConfig, strings.Replace(goodNodeEFSHomes, "fs-0123456789abcdef0",
			"fsap-0123456789abcdef0", 1)), "node.efs_homes.file_system_id"},
		{"a docker node", strings.Replace(withNodeEFSHomes(t, validConfig, goodNodeEFSHomes),
			"  provider: firecracker\n  state_dir", "  provider: docker\n  state_dir", 1),
			"node.efs_homes needs node.provider: firecracker"},
		{"another file system than the server's", withNodeEFSHomes(t, withEFSHomes(t, goodEFSHomes),
			strings.Replace(goodNodeEFSHomes, "fs-0123456789abcdef0", "fs-00000000000000000", 1)),
			"a node carries homes to its deployment's file system"},
		{"another region than the server's", withNodeEFSHomes(t, withEFSHomes(t, goodEFSHomes),
			strings.Replace(goodNodeEFSHomes, "us-west-2", "us-east-1", 1)),
			"a node carries homes to its deployment's file system"},
	} {
		_, err := Load(writeConfig(t, tc.config))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load answered %v, want it refused saying %q", tc.name, err, tc.want)
		}
	}
}
