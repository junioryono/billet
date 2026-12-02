//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A CAPTURE'S GENERATION ON A REAL CLUSTER (#1267): taken on a builder's clone the
// kernel maps (its exclusive lock held), removed by its exact name without blocklisting
// the host's kernel client, found absent on the listing's proof, and an absent clone found
// absent on the pool's; and a second create of a generation the clone already has answers
// `(17) File exists`, which a publication leaves alone. Opt-in, as root, because it writes
// to a pool and maps a device: BILLET_REAL_CEPH_CAPTURE=1, with BILLET_CEPH_RBD naming the
// rbd command, BILLET_CEPH_CACHE_POOL the pool and BILLET_CEPH_USER the client, which may
// create and remove images in it.
func TestARealCapturesGenerationIsRemovedByItsExactName(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CAPTURE") != "1" {
		t.Skip("BILLET_REAL_CEPH_CAPTURE is unset; this test writes to a real Ceph pool and maps a device")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{User: os.Getenv("BILLET_CEPH_USER"), CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
		ImagePool: os.Getenv("BILLET_CEPH_CACHE_POOL")}

	rbd := func(args ...string) (string, error) {
		out, err := exec.CommandContext(t.Context(), bin, append([]string{"--id", cfg.User}, args...)...).
			CombinedOutput()

		return strings.TrimSpace(string(out)), err
	}

	must := func(args ...string) string {
		t.Helper()

		out, err := rbd(args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return out
	}

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	lease := make([]byte, 16)
	if _, err := rand.Read(lease); err != nil {
		t.Fatal(err)
	}

	name := "billet-" + hex.EncodeToString(lease)
	image := cfg.CachePool + "/" + name

	must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		for _, args := range [][]string{{"device", "unmap", image}, {"snap", "purge", image}, {"rm", image}} {
			if out, err := exec.CommandContext(ctx, bin, append([]string{"--id", cfg.User}, args...)...).
				CombinedOutput(); err != nil {
				t.Logf("cleanup: rbd %v: %v: %s", args, err, out)
			}
		}
	})

	// MAPPED AND WRITTEN, so the kernel client holds the clone's exclusive lock, as a
	// paused builder's does.
	device := must("device", "map", image)
	if err := os.WriteFile(device, make([]byte, 1<<20), 0); err != nil {
		t.Fatalf("write %s: %v", device, err)
	}

	generation := c.NameGeneration(time.Now())
	must("snap", "create", image+"@"+generation)

	// A SECOND CREATE OF IT is what isFileExists reads.
	if out, err := rbd("snap", "create", image+"@"+generation); err == nil ||
		!isFileExists(errorOf(out)) {
		t.Errorf("a second create of %s answered %v: %s, which isFileExists does not read as taken", generation,
			err, out)
	}

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Fatalf("RemoveRootGeneration of a generation the clone carries: %v", err)
	}

	var snaps []struct {
		Name string `json:"name"`
	}

	if err := json.Unmarshal([]byte(must("--format", "json", "snap", "ls", image)), &snaps); err != nil {
		t.Fatal(err)
	}

	if len(snaps) != 0 {
		t.Fatalf("the clone still carries %v", snaps)
	}

	// THE KERNEL CLIENT KEPT ITS DEVICE: still written to after the removal.
	if err := os.WriteFile(device, make([]byte, 1<<20), 0); err != nil {
		t.Errorf("the device is not writable after the generation's removal: %v", err)
	}

	// ABSENT, AND PROVED SO: the clone's listing, then the pool's for a clone not there.
	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Errorf("RemoveRootGeneration of a generation already gone: %v", err)
	}

	gone := "billet-" + strings.Repeat("0", 31) + "1"
	if err := c.RemoveRootGeneration(t.Context(), gone, generation); err != nil {
		t.Errorf("RemoveRootGeneration on a clone not in the pool: %v", err)
	}
}

// errorOf is rbd's answer as the error the client's runner would carry.
func errorOf(out string) error { return &rbdAnswer{out} }

type rbdAnswer struct{ out string }

func (a *rbdAnswer) Error() string { return a.out }
