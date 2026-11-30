package config

import (
	"strings"
	"testing"
)

// homesBlock is a valid node.ceph with a homes block, the base every case below
// edits by strings.Replace.
const homesBlock = cephBlock + `    homes:
      fs: homes
      group: billet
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

// A HOMES BLOCK WITH ONLY WHAT IT REQUIRES LOADS, AND GETS ITS DEFAULTS.
func TestAMinimalHomesBlockLoadsWithItsDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withHomes(t, "", "")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	h := cfg.Node.Ceph.Homes
	if h == nil {
		t.Fatal("the homes block was dropped")
	}

	// THE PROVISIONING IDENTITY IS THE VOLUME'S AND THE GROUP'S OWN, never one two
	// deployments would share.
	if h.User != "billet-homes-homes-billet" || h.Group != "billet" || h.Size != DefaultCephHomeSize {
		t.Errorf("defaults: user %q group %q size %s, want billet-homes-homes-billet billet %s", h.User, h.Group,
			h.Size, DefaultCephHomeSize)
	}
}

// EVERY REFUSAL NAMES ITS FIELD, AND THE SAME FILE WITHOUT THE MISTAKE LOADS: the
// other direction of each guard is TestAMinimalHomesBlockLoadsWithItsDefaults and
// the accepted cases here.
func TestAHomesBlockBilletCannotUseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, old, replacement, want string
	}{
		{"no fs", "      fs: homes\n", "", "node.ceph.homes.fs"},
		{"fs with a space", "fs: homes", `fs: "ho mes"`, "node.ceph.homes.fs"},
		{"fs with a comma", "fs: homes", `fs: "a,b"`, "node.ceph.homes.fs"},
		// ONE VOLUME'S KEY PREFIX MAY NOT BE THE START OF ANOTHER'S: homes- of homes-b-.
		{"fs with a dash", "fs: homes", "fs: homes-b", "neither '-' nor '_'"},
		{"group with an equals", "group: billet", "group: a=b", "node.ceph.homes.group"},
		// ONE GROUP'S KEY PREFIX MAY NOT BE THE START OF ANOTHER'S: billet- of billet-prod-.
		{"group with a dash", "group: billet", "group: billet-prod", "neither '-' nor '_'"},
		// NOR ONE NAMESPACE ANOTHER'S: group a with home b_x is group a_b with home x.
		{"group with an underscore", "group: billet", "group: billet_prod", "neither '-' nor '_'"},
		{"no group", "      group: billet\n", "", "node.ceph.homes.group is required"},
		{"admin", "fs: homes", "fs: homes\n      user: admin", "never the administrator"},
		{"client prefix", "fs: homes", "fs: homes\n      user: client.x", "`client.` prefix"},
		{"the rbd user", "fs: homes", "fs: homes\n      user: billet", "the same identity as node.ceph.user"},
		{"relative keyring", "fs: homes", "fs: homes\n      keyring_path: ceph.keyring", "relative"},
		{"too small", "fs: homes", "fs: homes\n      size: 32MiB", "node.ceph.homes.size"},
		{"no network", "      public_network: [10.20.0.0/24]\n", "", "public_network is required"},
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

// THE BOUNDARIES OF EACH GUARD ARE ON THE ACCEPTED SIDE.
func TestAHomesBlockAtEachLimitLoads(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, old, replacement string }{
		{"the smallest size", "fs: homes", "fs: homes\n      size: 64MiB"},
		{"a /8", "10.20.0.0/24", "10.0.0.0/8"},
		{"one address", "10.20.0.0/24", "10.20.0.5/32"},
		{"dotted names", "fs: homes\n      group: billet", "fs: cephfs.homes1\n      group: billet.dep1"},
		{"its own identity", "fs: homes", "fs: homes\n      user: homes-provisioner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := Load(writeConfig(t, withHomes(t, tc.old, tc.replacement))); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// PADDING INSIDE QUOTES IS TRIMMED AT LOAD AND REFUSED BY THE EXPORTED CHECK, which
// a caller that skipped Load reaches: the ceph client would be handed it verbatim.
func TestCheckCephHomesRefusesWhatLoadWouldHaveTrimmed(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withHomes(t, "fs: homes", `fs: "  homes  "`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Node.Ceph.Homes.FS != "homes" {
		t.Errorf("Load kept the padding: %q", cfg.Node.Ceph.Homes.FS)
	}

	h := *cfg.Node.Ceph.Homes
	h.FS = " homes"

	errs := CheckCephHomes(h, "billet")
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "leading or trailing whitespace") {
		t.Errorf("CheckCephHomes accepted padding: %v", errs)
	}
}

// AN IDENTITY CHECK THAT TAKES THE ZERO VALUE AS APPROVAL WOULD HAND THE CLIENT NO
// --id, AND THE CEPH CLIENT THEN PICKS client.admin.
func TestCheckCephHomesRefusesTheZeroValue(t *testing.T) {
	t.Parallel()

	errs := CheckCephHomes(CephHomesConfig{}, "billet")

	var all []string
	for _, err := range errs {
		all = append(all, err.Error())
	}

	joined := strings.Join(all, "\n")
	for _, want := range []string{"homes.fs", "homes.group is required", "never the administrator", "homes.size",
		"public_network is required"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the zero value's refusal does not say %q:\n%s", want, joined)
		}
	}
}
