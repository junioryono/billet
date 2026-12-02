package config

import (
	"strings"
	"testing"
)

// homesBlock is a valid node.ceph with a homes block, the base the node's cases below
// edit by strings.Replace.
const homesBlock = cephBlock + `    homes:
      public_network: [10.20.0.0/24]
`

// withHomes is validConfig whose ceph block carries homesBlock with old replaced
// by replacement; the case fails if the replacement changed nothing.
func withHomes(t *testing.T, old, replacement string) string {
	t.Helper()

	block := homesBlock
	if old != "" {
		block = strings.Replace(homesBlock, old, replacement, 1)
		if block == homesBlock {
			t.Fatalf("the homes block has no %q, so this case patches nothing", old)
		}
	}

	return withCeph(t, block)
}

// goodCephFSHomes is server.workspaces.homes with the control plane's CephFS block, the
// base the control plane's cases below edit by strings.Replace.
const goodCephFSHomes = "homes:\n  backend: cephfs\n  cephfs:\n    fs: homes\n    group: billet\n"

// withCephFSHomes is a config whose workspaces carry goodCephFSHomes with old replaced by
// replacement; the case fails if the replacement changed nothing.
func withCephFSHomes(t *testing.T, old, replacement string) string {
	t.Helper()

	block := goodCephFSHomes
	if old != "" {
		block = strings.Replace(goodCephFSHomes, old, replacement, 1)
		if block == goodCephFSHomes {
			t.Fatalf("the cephfs block has no %q, so this case patches nothing", old)
		}
	}

	return workspacesYAML(goodWorkspaces + block)
}

// A NODE'S HOMES BLOCK IS ITS REACH AND NOTHING ELSE, and loads.
func TestANodesHomesBlockLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withHomes(t, "", "")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	h := cfg.Node.Ceph.Homes
	if h == nil || len(h.PublicNetwork) != 1 || h.PublicNetwork[0] != "10.20.0.0/24" {
		t.Fatalf("the homes block was not read: %+v", h)
	}
}

// THE PROVISIONING IDENTITY IS REFUSED ON A NODE (#1157), naming where it moved: a node
// holding it could create, read or revoke every owner's home. Each field the block once
// held is refused, and the advice is said once however many it still carries.
func TestANodeNamingTheProvisioningIdentityIsRefusedNamingWhereItMoved(t *testing.T) {
	t.Parallel()

	for _, field := range []string{"fs: homes", "group: billet", "user: billet-homes", "keyring_path: /k",
		"size: 1GiB"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withHomes(t, "      public_network:", "      "+field+"\n      public_network:")))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), "server.workspaces.homes.cephfs") {
				t.Errorf("the refusal does not name where it moved: %v", err)
			}
		})
	}

	_, err := Load(writeConfig(t, withHomes(t, "      public_network:",
		"      fs: homes\n      group: billet\n      public_network:")))
	if err == nil {
		t.Fatal("Load accepted two old fields")
	}

	if n := strings.Count(err.Error(), "holds only public_network now"); n != 1 {
		t.Errorf("the advice is said %d times, not once: %v", n, err)
	}
}

// EVERY REFUSAL OF A NODE'S REACH NAMES ITS FIELD; TestANodesHomesBlockLoads is the other
// direction.
func TestANodesHomesBlockBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, old, replacement, want string
	}{
		{"no network", "      public_network: [10.20.0.0/24]\n", "      public_network: []\n", "public_network is required"},
		{"not a prefix", "10.20.0.0/24", "10.20.0.0", "is not a prefix"},
		{"ipv6", "10.20.0.0/24", "fd00::/64", "not IPv4"},
		{"host bits", "10.20.0.0/24", "10.20.0.5/24", "host bits set"},
		{"too broad", "10.20.0.0/24", "10.0.0.0/7", "broader than a /8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withHomes(t, tc.old, tc.replacement)))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}
}

// THE BOUNDARIES OF A NODE'S REACH ARE ON THE ACCEPTED SIDE.
func TestANodesHomesBlockAtEachLimitLoads(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, old, replacement string }{
		{"a /8", "10.20.0.0/24", "10.0.0.0/8"},
		{"one address", "10.20.0.0/24", "10.20.0.5/32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := Load(writeConfig(t, withHomes(t, tc.old, tc.replacement))); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// A CONTROL PLANE'S CEPHFS BLOCK WITH ONLY WHAT IT REQUIRES LOADS, AND GETS ITS DEFAULTS.
func TestAMinimalCephFSHomesBlockLoadsWithItsDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withCephFSHomes(t, "", "")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	h := cfg.Server.Workspaces.Homes.CephFS
	if h == nil {
		t.Fatal("the cephfs block was dropped")
	}

	// THE PROVISIONING IDENTITY IS THE VOLUME'S AND THE GROUP'S OWN, never one two
	// deployments would share.
	if h.User != "billet-homes-homes-billet" || h.Group != "billet" || h.Size != DefaultCephHomeSize {
		t.Errorf("defaults: user %q group %q size %s, want billet-homes-homes-billet billet %s", h.User, h.Group,
			h.Size, DefaultCephHomeSize)
	}
}

// EVERY REFUSAL NAMES ITS FIELD, AND THE SAME FILE WITHOUT THE MISTAKE LOADS: the
// other direction of each guard is TestAMinimalCephFSHomesBlockLoadsWithItsDefaults and
// TestACephFSHomesBlockAtEachLimitLoads.
func TestACephFSHomesBlockBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	const field = "server.workspaces.homes.cephfs"

	for _, tc := range []struct {
		name, old, replacement, want string
	}{
		{"no cephfs block", "  cephfs:\n    fs: homes\n    group: billet\n", "", "its cephfs block is missing"},
		{"no fs", "    fs: homes\n", "", field + ".fs"},
		{"fs with a space", "fs: homes", `fs: "ho mes"`, field + ".fs"},
		{"fs with a comma", "fs: homes", `fs: "a,b"`, field + ".fs"},
		// ONE VOLUME'S KEY PREFIX MAY NOT BE THE START OF ANOTHER'S: homes- of homes-b-.
		{"fs with a dash", "fs: homes", "fs: homes-b", "neither '-' nor '_'"},
		{"group with an equals", "group: billet", "group: a=b", field + ".group"},
		// ONE GROUP'S KEY PREFIX MAY NOT BE THE START OF ANOTHER'S: billet- of billet-prod-.
		{"group with a dash", "group: billet", "group: billet-prod", "neither '-' nor '_'"},
		// NOR ONE NAMESPACE ANOTHER'S: group a with home b_x is group a_b with home x.
		{"group with an underscore", "group: billet", "group: billet_prod", "neither '-' nor '_'"},
		{"no group", "    group: billet\n", "", field + ".group is required"},
		{"admin", "fs: homes", "fs: homes\n    user: admin", "never the administrator"},
		{"client prefix", "fs: homes", "fs: homes\n    user: client.x", "`client.` prefix"},
		// THE SINGLE-HOST SHAPE: validConfig's node.ceph is the rbd identity `billet`.
		{"the rbd user", "fs: homes", "fs: homes\n    user: billet", "the same identity as node.ceph.user"},
		{"relative keyring", "fs: homes", "fs: homes\n    keyring_path: ceph.keyring", "relative"},
		{"relative conf", "fs: homes", "fs: homes\n    conf_path: ceph.conf", "relative"},
		{"too small", "fs: homes", "fs: homes\n    size: 32MiB", field + ".size"},
		{"an efs block beside it", "backend: cephfs\n", "backend: cephfs\n  efs: {region: us-west-2}\n",
			"an efs block is written beside it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, withCephFSHomes(t, tc.old, tc.replacement)))
			if err == nil {
				t.Fatal("Load accepted it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not say %q: %v", tc.want, err)
			}
		})
	}
}

// THE SINGLE-HOST SHAPE LOADS WITH NO EXTRA STEP (#1157): one file whose server provisions
// homes on cephfs and whose node, on the same machine, carries its guests to them, the
// provisioning identity apart from the node's rbd identity by default.
func TestASingleHostWithCephFSHomesLoads(t *testing.T) {
	t.Parallel()

	body := strings.Replace(withCephFSHomes(t, "", ""), cephBlock, homesBlock, 1)
	if !strings.Contains(body, "public_network") {
		t.Fatal("the node's ceph block was not given its homes, so this case patches nothing")
	}

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	server, node := cfg.Server.Workspaces.Homes.CephFS, cfg.Node.Ceph
	if server == nil || node.Homes == nil || server.User == node.User || cfg.HomesBackend() != HomesCephFS {
		t.Fatalf("the single-host shape loaded as server %+v, node %+v", server, node)
	}
}

// A CEPHFS BLOCK BESIDE AN EFS BACKEND IS REFUSED, so a deployment never reads one
// backend's block as the other's.
func TestACephFSBlockBesideAnEFSBackendIsRefused(t *testing.T) {
	t.Parallel()

	block := strings.Replace(goodEFSHomes, "homes:\n  backend: efs\n",
		"homes:\n  backend: efs\n  cephfs:\n    fs: homes\n    group: billet\n", 1)
	if block == goodEFSHomes {
		t.Fatal("the efs block changed, so this case patches nothing")
	}

	_, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+block)))
	if err == nil || !strings.Contains(err.Error(), "a cephfs block is written beside it") {
		t.Fatalf("Load: %v, want a refusal of the cephfs block", err)
	}
}

// THE BOUNDARIES OF EACH GUARD ARE ON THE ACCEPTED SIDE.
func TestACephFSHomesBlockAtEachLimitLoads(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, old, replacement string }{
		{"the smallest size", "fs: homes", "fs: homes\n    size: 64MiB"},
		{"dotted names", "fs: homes\n    group: billet", "fs: cephfs.homes1\n    group: billet.dep1"},
		{"its own identity", "fs: homes", "fs: homes\n    user: homes-provisioner"},
		{"absolute paths", "fs: homes", "fs: homes\n    conf_path: /etc/ceph/homes.conf\n    keyring_path: /etc/ceph/k"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := Load(writeConfig(t, withCephFSHomes(t, tc.old, tc.replacement))); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// PADDING INSIDE QUOTES IS TRIMMED AT LOAD AND REFUSED BY THE EXPORTED CHECK, which
// a caller that skipped Load reaches: the ceph client would be handed it verbatim.
func TestCheckCephFSHomesRefusesWhatLoadWouldHaveTrimmed(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withCephFSHomes(t, "fs: homes", `fs: "  homes  "`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.Workspaces.Homes.CephFS.FS != "homes" {
		t.Errorf("Load kept the padding: %q", cfg.Server.Workspaces.Homes.CephFS.FS)
	}

	h := *cfg.Server.Workspaces.Homes.CephFS
	h.FS = " homes"

	errs := CheckCephFSHomes(h, "")
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "leading or trailing whitespace") {
		t.Errorf("CheckCephFSHomes accepted padding: %v", errs)
	}
}

// AN IDENTITY CHECK THAT TAKES THE ZERO VALUE AS APPROVAL WOULD HAND THE CLIENT NO
// --id, AND THE CEPH CLIENT THEN PICKS client.admin.
func TestCheckCephFSHomesRefusesTheZeroValue(t *testing.T) {
	t.Parallel()

	errs := CheckCephFSHomes(CephFSHomesConfig{}, "")

	var all []string
	for _, err := range errs {
		all = append(all, err.Error())
	}

	joined := strings.Join(all, "\n")
	for _, want := range []string{"cephfs.fs", "cephfs.group is required", "never the administrator", "cephfs.size"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the zero value's refusal does not say %q:\n%s", want, joined)
		}
	}

	if errs := CheckCephHomes(CephHomesConfig{}); len(errs) == 0 ||
		!strings.Contains(errs[0].Error(), "public_network is required") {
		t.Errorf("a node's zero homes block is not refused for its network: %v", errs)
	}
}
