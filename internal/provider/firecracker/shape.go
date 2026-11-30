package firecracker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/junioryono/billet/internal/provider"
)

// guestShape is the size billet launched a guest at, recorded where only billet can
// write: beside the jail's root, never inside it.
//
// A CAPTURE NEEDS IT FROM A SOURCE THE GUEST DOES NOT CONTROL. The VMM writes the
// memory file, and a VMM that has been taken over could make it any size; the shape
// billet asked for is the bound the copy is held to, and the shape a restore must ask
// for again, because admission charges a microVM by its spec.
//
// AND WHAT IT BOOTED, for the same reason: a capture publishes the root disk as a
// golden's, so it flushes the host device that is that disk, and a restore picks
// the kernel the guest was verified against from the generation it booted. Both
// are read from here rather than from anything the guest can rename.
type guestShape struct {
	VCPUs  int   `json:"vcpus"`
	Memory int64 `json:"memory_bytes"`
	// Image is the exact generation the root disk was cloned from.
	Image string `json:"image,omitempty"`
	// Device is the host block device the root disk is mapped at.
	Device string `json:"device,omitempty"`
	// GoldenBuild says the guest was launched as a golden's build, told to hold for
	// its capture and given nothing per-lease, which is the only guest Capture takes.
	GoldenBuild bool `json:"golden_build,omitempty"`
	// DriveSlots is how many empty cache drive slots the guest's VMM was configured
	// with, recorded for a golden build, whose capture writes it into the golden's
	// record from here rather than from what this billet would declare now.
	DriveSlots int `json:"drive_slots,omitempty"`
	// RestoredFrom is the golden a restore started the guest from, which GoldenHolds
	// reports it as holding.
	RestoredFrom *restoredFrom `json:"restored_from,omitempty"`
}

// restoredFrom names the golden a restored guest was started from: the snapshot it
// was published as here, and the builder's lease that names it everywhere.
type restoredFrom struct {
	Snapshot string `json:"snapshot"`
	Builder  string `json:"builder"`
}

// driveSlots is how many non-root drives configure declares for spec's VMM: every
// cache slot, empty, for a guest that may attach a cache and for a golden build, whose
// forks attach through the golden's; otherwise one per pre-boot volume. The one rule,
// which configure, the jail's placeholders and the shape record all read.
func driveSlots(spec provider.Spec) int {
	if everySlot(spec) {
		return provider.MaxVolumes
	}

	return len(spec.Volumes)
}

// everySlot reports whether spec's VMM declares every cache slot (driveSlots).
func everySlot(spec provider.Spec) bool {
	return spec.CacheEndpoint != "" || spec.Workload == provider.WorkloadGoldenBuild
}

// goldenDriveSlots is driveSlots for a golden build, recorded in its shape for its
// capture, and nothing for any other guest.
func goldenDriveSlots(spec provider.Spec) int {
	if spec.Workload != provider.WorkloadGoldenBuild {
		return 0
	}

	return driveSlots(spec)
}

func (j jail) shapeFile() string { return filepath.Join(j.dir(), "billet-shape") }

// writeShape records the size a guest is launched at, what it is and, for a restore,
// the golden it came from, staged and renamed like the resource record, so it is
// whole or absent.
func (p *Provider) writeShape(j jail, spec provider.Spec, device string, from *restoredFrom) error {
	encoded, err := json.Marshal(guestShape{
		VCPUs: spec.VCPU, Memory: int64(spec.Memory), Image: spec.Image, Device: device,
		GoldenBuild: spec.Workload == provider.WorkloadGoldenBuild, RestoredFrom: from,
		DriveSlots: goldenDriveSlots(spec),
	})
	if err != nil {
		return fmt.Errorf("firecracker: encode the shape of %s: %w", j.id, err)
	}

	staged, err := os.CreateTemp(j.dir(), ".shape-")
	if err != nil {
		return fmt.Errorf("firecracker: stage the shape of %s: %w", j.id, err)
	}

	defer os.Remove(staged.Name())

	if _, err := staged.Write(append(encoded, '\n')); err != nil {
		return errors.Join(fmt.Errorf("firecracker: write the shape of %s: %w", j.id, err), staged.Close())
	}

	if err := p.syncFile(staged); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync the shape of %s: %w", j.id, err), staged.Close())
	}

	if err := staged.Close(); err != nil {
		return fmt.Errorf("firecracker: close the staged shape of %s: %w", j.id, err)
	}

	if err := os.Rename(staged.Name(), j.shapeFile()); err != nil {
		return fmt.Errorf("firecracker: record the shape of %s: %w", j.id, err)
	}

	if err := p.syncDir(j.dir()); err != nil {
		return fmt.Errorf("firecracker: sync the shape of %s: %w", j.id, err)
	}

	return nil
}

// shapeOf reads the size a guest was launched at.
func shapeOf(j jail) (guestShape, error) {
	raw, err := os.ReadFile(j.shapeFile())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return guestShape{}, fmt.Errorf("firecracker: %s was launched before billet recorded the size "+
				"of a guest, so nothing bounds what its capture may hold", j.id)
		}

		return guestShape{}, fmt.Errorf("firecracker: read the shape of %s: %w", j.id, err)
	}

	var shape guestShape
	if err := json.Unmarshal(raw, &shape); err != nil || shape.VCPUs <= 0 || shape.Memory <= 0 {
		return guestShape{}, fmt.Errorf("firecracker: %s does not hold a shape billet wrote", j.shapeFile())
	}

	return shape, nil
}
