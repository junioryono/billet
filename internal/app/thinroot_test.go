package app

import (
	"context"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinroot"
)

// A THIN ROOT DISK IS A FIRECRACKER ROOT DISK, AND THE CEPH STORE IS WHAT IT ASKS,
// each by its methods, so the provider imports neither and this package, which wires
// them, is where it is proved.
var (
	_ firecracker.RootDisk = (*thinroot.Disk)(nil)
	_ thinroot.Store       = (*ceph.Client)(nil)
)

// A NODE'S START NEVER ACTIVATES A POOL ON A DRIVE IT CANNOT PROVE ITS OWN: the
// proof comes first, and a device the kernel does not list refuses before any
// device-mapper command runs.
func TestARootPoolOnADriveNotProvedItsOwnIsNeverActivated(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{Name: "n1", StateDir: t.TempDir(),
		Firecracker: &config.FirecrackerConfig{RootPool: &config.RootPoolConfig{
			Metadata: "/dev/disk/by-partlabel/billet-test-no-such-metadata",
			Data:     "/dev/disk/by-partlabel/billet-test-no-such-data", FillLimitPercent: 85,
		}}}}

	var ran []string
	run := func(_ context.Context, bin string, args ...string) ([]byte, error) {
		ran = append(ran, bin+" "+strings.Join(args, " "))

		return nil, nil
	}

	_, err := openRootPool(t.Context(), cfg, "deployment", nil, run)
	if err == nil || !strings.Contains(err.Error(), "not on a drive of its own") {
		t.Fatalf("a pool on devices that do not exist answered %v", err)
	}

	for _, c := range ran {
		if strings.HasPrefix(c, "dmsetup") {
			t.Errorf("an unproved pool reached device-mapper: %s", c)
		}
	}
}
