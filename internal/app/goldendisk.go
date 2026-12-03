package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
// golden, or give a workspace its checkout, and says only that its disk keeps none.
var (
	_ firecracker.GoldenRootDisk   = cephRootDisk{}
	_ firecracker.GoldenFileStore  = cephRootDisk{}
	_ firecracker.WorkspaceVolumes = cephRootDisk{}
	_ firecracker.RootStores       = cephRootDisk{}
)

// ReclaimGolden reclaims builder's golden, answering the store's refusal of one still
// open as the provider's ErrGoldenInUse, so a caller can tell ask-again from could-not-
// tell without knowing the store.
func (d cephRootDisk) ReclaimGolden(ctx context.Context, builder, deployment string) error {
	return reclaimRefusal(d.Client.ReclaimGolden(ctx, builder, deployment))
}

// reclaimRefusal is the store's refusal of a golden still in use, or of a name a
// reclaim retired, by a reclaim or a publication, or a publication's generation found
// already taken (#1267), in the provider's words.
func reclaimRefusal(err error) error {
	switch {
	case errors.Is(err, ceph.ErrGenerationTaken):
		return fmt.Errorf("%w: %w", firecracker.ErrGenerationTaken, err)
	case errors.Is(err, ceph.ErrGoldenRetired):
		return fmt.Errorf("%w: %w", provider.ErrGoldenRetired, err)
	case errors.Is(err, ceph.ErrGoldenOpen):
		return fmt.Errorf("%w: %w", provider.ErrGoldenInUse, err)
	default:
		return err
	}
}

// PublishRoot publishes a builder's root disk as its golden, a name a reclaim retired
// answered as the provider's ErrGoldenRetired.
func (d cephRootDisk) PublishRoot(ctx context.Context, name, golden, generation string,
	meta map[string]string,
) (string, error) {
	ref, err := d.Client.PublishRoot(ctx, name, golden, generation, meta)

	return ref, reclaimRefusal(err)
}

// GoldenNameFree answers whether golden may be published, a name a reclaim retired
// answered as the provider's ErrGoldenRetired.
func (d cephRootDisk) GoldenNameFree(ctx context.Context, golden string) error {
	return reclaimRefusal(d.Client.GoldenNameFree(ctx, golden))
}

// GenerationComponents are the components billet installed into ref (image@generation),
// sorted: none for a generation that records none (#1230).
func (d cephRootDisk) GenerationComponents(ctx context.Context, ref string) ([]string, error) {
	image, generation, ok := strings.Cut(ref, "@")
	if !ok {
		return nil, fmt.Errorf("the guest's image %q names no generation", ref)
	}

	record, found, err := d.Components(ctx, image, generation)
	if err != nil || !found {
		return []string{}, err
	}

	names := make([]string, 0, len(record.Installed))
	for name := range record.Installed {
		names = append(names, name)
	}

	slices.Sort(names)

	return names, nil
}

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
			Read: g.Read,
		})
	}

	return disks
}
