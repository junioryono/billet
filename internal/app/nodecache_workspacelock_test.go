package app

import (
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// EVERY CEPH CLIENT A FIRECRACKER NODE BUILDS PURGES A TRASHED CHECKOUT ONLY UNDER THE
// PROVIDER'S LOCK OF IT (#976): the root disk's and the cache store's clients both purge
// the cache pool's trash, and one built without the lock would leave such a checkout's
// mapping for ever, or, were it to unmap, race a discard asked again. A node that runs
// no Firecracker has no checkout, and no lock.
func TestEveryNodeCephClientPurgesUnderTheCheckoutsLock(t *testing.T) {
	t.Parallel()

	withFirecracker := &config.Config{Node: &config.NodeConfig{
		Firecracker: &config.FirecrackerConfig{ChrootBase: t.TempDir()},
	}}

	if got := WorkspaceVolumeLock(withFirecracker); len(got) != 1 {
		t.Errorf("a Firecracker node's ceph options carry %d checkout locks, want one", len(got))
	}

	if got := WorkspaceVolumeLock(&config.Config{Node: &config.NodeConfig{}}); len(got) != 0 {
		t.Errorf("a node with no Firecracker carries %d checkout locks, want none", len(got))
	}

	// THE ROOT DISKS' CLIENT CARRIES THE LOCK, AND A CLAIM OWNER (#1282), so the purge the
	// provider runs settles a builder's clone carrying its generations.
	withFirecracker.Node.Name = "node-1"
	if got := RootDiskStoreOptions(withFirecracker, "deployment-a"); len(got) != 2 {
		t.Errorf("a Firecracker node's root-disk ceph options are %d, want its checkout lock and its claim owner",
			len(got))
	}

	for file, want := range map[string]string{
		"node.go":      "ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)",
		"rootpool.go":  "ceph.New(*cfg.Node.Ceph, RootDiskStoreOptions(cfg, deployment)...)",
		"nodecache.go": "options = append(options, WorkspaceVolumeLock(cfg)...)",
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}

		if !strings.Contains(string(raw), want) {
			t.Errorf("%s builds a node's ceph client without the checkout lock (%q)", file, want)
		}
	}
}
