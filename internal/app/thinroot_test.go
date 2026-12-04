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
	_ firecracker.RootDisk              = (*thinroot.Disk)(nil)
	_ firecracker.RecordingRootDisk     = (*thinroot.Disk)(nil)
	_ firecracker.RecordedRootDiscarder = (*thinroot.Disk)(nil)
	_ thinroot.Store                    = (*ceph.Client)(nil)
)

// clonesOnly is a store whose clones and origin listing are all a degraded disk asks
// for here; anything else it is asked panics the test.
type clonesOnly struct {
	thinroot.Store
	cloned []string
}

func (s *clonesOnly) CloneRoot(_ context.Context, image, name string, _ config.ByteSize) (string, error) {
	s.cloned = append(s.cloned, name+"@"+image)

	return "/dev/rbd0", nil
}

func (*clonesOnly) Origins(context.Context, string) ([]string, error) { return nil, nil }

func (*clonesOnly) StoreID(context.Context) (string, error) { return "ceph:fsid/billet-cache", nil }

// A NODE'S START NEVER ACTIVATES A POOL ON A DRIVE IT CANNOT PROVE ITS OWN, AND KEEPS
// ITS CAPACITY WITHOUT IT (#707): the proof comes first, a device the kernel does not
// list refuses before any device-mapper command runs, and the node starts with its
// root disks made in the site's store, the reason recorded.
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

	if _, err := provePool(t.Context(), cfg.Node.Firecracker.RootPool, run); err == nil ||
		!strings.Contains(err.Error(), "not on a drive of its own") {
		t.Fatalf("a pool on devices that do not exist was proved: %v", err)
	}

	store := &clonesOnly{}

	disk, err := openRootPool(t.Context(), cfg, "deployment", store, run)
	if err != nil {
		t.Fatalf("a node whose pool cannot be proved did not start: %v", err)
	}

	const name = "billet-0123456789abcdef0123456789abcdef"
	var recorded string

	device, err := disk.CloneRootRecording(t.Context(), "ubuntu-2404-x64@g1", name, 0, func(store string) error {
		recorded = store

		return nil
	})
	if err != nil || device != "/dev/rbd0" || len(store.cloned) != 1 || recorded != "ceph:fsid/billet-cache" {
		t.Errorf("a launch on a node without its pool answered %q, %v; the store made %v, recorded as %q", device, err,
			store.cloned, recorded)
	}

	if f, ok, err := thinroot.ReadFallback(cfg.Node.StateDir); err != nil || !ok || f.Reason != thinroot.FallbackUnavailable {
		t.Errorf("the record reads %+v, %v, %v", f, ok, err)
	}

	for _, c := range ran {
		if strings.HasPrefix(c, "dmsetup") {
			t.Errorf("an unproved pool reached device-mapper: %s", c)
		}
	}
}
