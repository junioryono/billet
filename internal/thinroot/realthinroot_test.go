//go:build linux

package thinroot

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
)

// A REAL ROOT DISK ON A REAL POOL OVER A REAL ORIGIN: an ext4 generation on Ceph, a
// root disk of twice its size made from it, checked and grown as the Firecracker
// provider does before a boot, mounted, read and written; a second root disk of the
// same generation reading the same origin and not the first's write; and both
// discarded, the origin released with the last and deleted by the purge. Opt-in, as
// root: BILLET_REAL_THINROOT=1 with the Ceph variables TestARealOrigin reads.
func TestARealThinRoot(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINROOT") != "1" {
		t.Skip("BILLET_REAL_THINROOT is unset; this test maps devices and writes to real Ceph pools")
	}

	ctx := t.Context()
	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{
		User:      os.Getenv("BILLET_CEPH_USER"),
		ImagePool: os.Getenv("BILLET_CEPH_IMAGE_POOL"),
		CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
	}

	run := func(name string, args ...string) string {
		t.Helper()

		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}

		return strings.TrimSpace(string(out))
	}
	rbd := func(args ...string) string { return run(bin, append([]string{"--id", cfg.User}, args...)...) }
	cleanup := func(name string, args ...string) {
		if out, err := exec.CommandContext(context.WithoutCancel(ctx), name, args...).CombinedOutput(); err != nil {
			t.Logf("cleanup: %s %v: %v: %s", name, args, err, out)
		}
	}

	store, err := ceph.New(cfg, ceph.WithBinary(bin), ceph.WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatal(err)
	}

	// THE GENERATION: a 256 MiB ext4 filesystem holding one file.
	golden := "billet-test-thinroot-golden"
	generation := golden + "@g1"
	rbd("create", cfg.ImagePool+"/"+golden, "--size", "256M")
	t.Cleanup(func() {
		cleanup(bin, "--id", cfg.User, "snap", "purge", cfg.ImagePool+"/"+golden)
		cleanup(bin, "--id", cfg.User, "rm", cfg.ImagePool+"/"+golden)
	})

	marker := []byte(rand.Text())
	mnt := t.TempDir()
	writer := rbd("device", "map", cfg.ImagePool+"/"+golden)
	run("mkfs.ext4", "-q", writer)
	run("mount", writer, mnt)
	if err := os.WriteFile(filepath.Join(mnt, "golden"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	run("umount", mnt)
	rbd("device", "unmap", writer)
	rbd("snap", "create", cfg.ImagePool+"/"+generation)

	// THE POOL: loop devices, the metadata zeroed and formatted once.
	dir := t.TempDir()
	loop := func(name string, size int64) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
		dev := run("losetup", "--find", "--show", path)
		t.Cleanup(func() { cleanup("losetup", "-d", dev) })

		return dev
	}
	meta := loop("meta", 64<<20)
	data := loop("data", 1<<30)

	// THE MESSAGE IN THE ERROR, which is how the pool tells an absent device.
	execRun := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		var stderr bytes.Buffer

		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stderr = &stderr

		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}

		return out, nil
	}
	poolName := "billet-test-thinroot-" + strings.ToLower(rand.Text()[:8])
	pool, err := thinpool.New(poolName, meta, data, execRun)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Format(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup("dmsetup", "remove", "--retry", poolName) })

	prefix := ceph.OriginPrefixFor("billet-test", strings.ToLower(rand.Text()))
	disk, err := New(slog.New(slog.DiscardHandler), store, pool, t.TempDir(), prefix, 85)
	if err != nil {
		t.Fatal(err)
	}

	names := []string{"billet-test-thinroot-a", "billet-test-thinroot-b"}

	// ONE CLEANUP, IN ORDER, before the pool's device goes: each volume discarded, the
	// purges those discards started joined, then the disk's purge, which removes the
	// discarded volumes and releases their origin, then the store's trash.
	t.Cleanup(func() {
		for _, name := range names {
			if err := disk.DiscardRoot(context.WithoutCancel(ctx), name); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}

		disk.passes.Wait()

		if _, err := disk.PurgeTrash(context.WithoutCancel(ctx)); err != nil {
			t.Logf("cleanup: %v", err)
		}
		if _, err := disk.Reclaim(context.WithoutCancel(ctx)); err != nil {
			t.Logf("cleanup: %v", err)
		}
		if _, err := store.PurgeTrash(context.WithoutCancel(ctx)); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	a, err := disk.CloneRoot(ctx, generation, names[0], 512*config.MiB)
	if err != nil {
		t.Fatalf("CloneRoot: %v", err)
	}

	if got := run("blockdev", "--getsize64", a); got != "536870912" {
		t.Errorf("the root disk is %s bytes, want twice the generation's", got)
	}

	// AS THE PROVIDER DOES BEFORE A BOOT: check, then grow the filesystem to the disk.
	run("e2fsck", "-f", "-p", a)
	run("resize2fs", a)
	run("mount", a, mnt)
	got, err := os.ReadFile(filepath.Join(mnt, "golden"))
	if err != nil || !bytes.Equal(got, marker) {
		t.Errorf("the root disk does not hold the generation's file: %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(mnt, "job"), []byte("a's write"), 0o600); err != nil {
		t.Fatal(err)
	}
	// GROWN PAST THE GENERATION'S 256 MiB: 486,100,992 bytes on kernel 7.0's ext4.
	var statfs syscall.Statfs_t
	if err := syscall.Statfs(mnt, &statfs); err != nil {
		t.Fatal(err)
	}
	if size := int64(statfs.Blocks) * statfs.Bsize; size < 400<<20 {
		t.Errorf("the grown filesystem holds %d bytes, not the root disk's", size)
	}
	run("umount", mnt)

	b, err := disk.CloneRoot(ctx, generation, names[1], 0)
	if err != nil {
		t.Fatalf("CloneRoot of a second root disk: %v", err)
	}

	run("mount", "-o", "ro,noload", b, mnt)
	if _, err := os.Stat(filepath.Join(mnt, "job")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second root disk holds the first's write, or cannot say: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(mnt, "golden")); err != nil || !bytes.Equal(got, marker) {
		t.Errorf("the second root disk does not hold the generation's file: %q, %v", got, err)
	}
	run("umount", mnt)

	origins, err := store.Origins(ctx, prefix)
	if err != nil || len(origins) != 1 {
		t.Fatalf("two root disks of one generation read origins %v, %v", origins, err)
	}

	for _, name := range names {
		if err := disk.DiscardRoot(ctx, name); err != nil {
			t.Fatalf("DiscardRoot %s: %v", name, err)
		}
	}

	// A DISCARD MARKS; THE PURGE REMOVES (#707): the purges the discards started joined,
	// then the disk's own, which removes what they left: the volumes, their blocks
	// discarded, then the origin no volume reads.
	disk.passes.Wait()

	// THE DISCARDS' OWN PURGES REMOVED THE VOLUMES, before any sweep.
	if reg, err := thinpool.OpenRegistry(disk.dir); err != nil || len(reg.Volumes()) != 0 {
		t.Errorf("after the discards' purges the registry holds %v (%v)", reg, err)
	}

	if _, err := disk.PurgeTrash(ctx); err != nil {
		t.Fatalf("the disk's PurgeTrash: %v", err)
	}

	if left, err := store.Origins(ctx, prefix); err != nil || len(left) != 0 {
		t.Errorf("after the last discard the origins are %v, %v", left, err)
	}

	if strings.Contains(run("dmsetup", "ls"), "billet-test-thinroot-a") {
		t.Error("a discarded root disk is still a device")
	}

	if strings.Contains(rbd("device", "list"), origins[0]) {
		t.Error("the released origin is still mapped")
	}

	// THE PURGE DELETES THE RELEASED ORIGIN: it is in the trash, a clone child of the
	// generation, until then.
	if _, err := store.PurgeTrash(ctx); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}

	if trash := rbd("trash", "ls", cfg.CachePool); strings.Contains(trash, origins[0]) {
		t.Errorf("the purge left the released origin in the trash: %s", trash)
	}
}
