package app

import (
	"context"

	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// FirecrackerRootDisk is a site's Ceph client as a Firecracker node's root disk: the
// client itself, and its listing of goldens in the provider's words, which only this
// package, knowing both, can translate (a provider and a store may not import each
// other).
func FirecrackerRootDisk(client *ceph.Client) firecracker.RootDisk {
	return cephRootDisk{client}
}

// cephRootDisk is the Ceph client, every method promoted, with GoldenDisks beside.
type cephRootDisk struct{ *ceph.Client }

// THE CAPABILITIES A FIRECRACKER NODE ASKS ITS DISK FOR, proved here where the two
// meet: a drift on either side would leave a node that cannot capture or share a
// golden and says only that its disk keeps none.
var (
	_ firecracker.GoldenRootDisk  = cephRootDisk{}
	_ firecracker.GoldenFileStore = cephRootDisk{}
)

// GoldenDisks lists the cache pool's goldens.
func (d cephRootDisk) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	goldens, err := d.ListGoldens(ctx)
	if err != nil {
		return nil, err
	}

	return goldenDisksOf(goldens), nil
}

// goldenDisksOf is the store's goldens in the provider's words.
func goldenDisksOf(goldens []ceph.Golden) []provider.GoldenDisk {
	disks := make([]provider.GoldenDisk, 0, len(goldens))

	for _, g := range goldens {
		disks = append(disks, provider.GoldenDisk{
			Builder: g.Builder, Deployment: g.Meta["deployment"], Node: g.Meta["node"],
			Snapshot: g.Meta["snapshot"], Scope: g.Meta["scope"],
			Generations: g.Generations, Children: g.Children, Disk: g.Disk, Shared: g.Shared, Files: g.Files,
		})
	}

	return disks
}
