//go:build linux

package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// AN ORIGIN ON A REAL CLUSTER: cloned once and mapped read-only, answered again
// without a second map, still reading its generation after the generation is
// reaped, refused release while a device-mapper target holds it, and released once
// nothing does. Opt-in, as root, because it writes to two pools and maps devices:
// BILLET_REAL_CEPH_ORIGIN=1, with BILLET_CEPH_RBD and BILLET_CEPH_CLI naming the rbd and ceph commands,
// BILLET_CEPH_IMAGE_POOL and BILLET_CEPH_CACHE_POOL the pools and BILLET_CEPH_USER
// the client, which may create and remove images in both.
func TestARealOrigin(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_ORIGIN") != "1" {
		t.Skip("BILLET_REAL_CEPH_ORIGIN is unset; this test writes to real Ceph pools and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{
		User:      os.Getenv("BILLET_CEPH_USER"),
		ImagePool: os.Getenv("BILLET_CEPH_IMAGE_POOL"),
		CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
	}

	rbd := func(args ...string) string {
		t.Helper()

		out, err := exec.CommandContext(t.Context(), bin, append([]string{"--id", cfg.User}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	c, err := New(cfg, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	golden := "billet-test-origin-golden"
	prefix := OriginPrefixFor("billet-test", strings.ToLower(rand.Text()))
	generation := golden + "@g1"

	// A generation of 64 MiB and 4 KiB of random bytes.
	rbd("create", cfg.ImagePool+"/"+golden, "--size", "65540K")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		for _, args := range [][]string{{"snap", "purge", cfg.ImagePool + "/" + golden}, {"rm", cfg.ImagePool + "/" + golden}} {
			if out, err := exec.CommandContext(ctx, bin, append([]string{"--id", cfg.User}, args...)...).CombinedOutput(); err != nil {
				t.Logf("cleanup: rbd %v: %v: %s", args, err, out)
			}
		}
	})

	want := make([]byte, 65540<<10)
	if _, err := rand.Read(want); err != nil {
		t.Fatal(err)
	}

	writer := rbd("device", "map", cfg.ImagePool+"/"+golden)
	if err := os.WriteFile(writer, want, 0); err != nil {
		t.Fatal(err)
	}

	rbd("device", "unmap", writer)
	rbd("snap", "create", cfg.ImagePool+"/"+generation)

	if refused, err := c.CreateOrigin(t.Context(), prefix, cfg.ImagePool); err == nil {
		t.Fatalf("a pool name was accepted as a generation and made %s", refused)
	}

	origin, err := c.CreateOrigin(t.Context(), prefix, generation)
	if err != nil {
		t.Fatalf("CreateOrigin: %v", err)
	}
	// A RELEASED ORIGIN IS IN THE TRASH, A CLONE CHILD OF THE GENERATION, so the
	// golden goes only after the purge has deleted it, which also proves the purge
	// takes an origin.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if err := c.ReleaseOrigin(ctx, origin); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if _, err := c.PurgeTrash(ctx); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if out, err := exec.CommandContext(ctx, bin, "--id", cfg.User, "trash", "ls", cfg.CachePool).CombinedOutput(); err != nil ||
			strings.Contains(string(out), origin) {
			t.Errorf("the purge left the released origin in the trash: %v: %s", err, out)
		}
	})

	held, err := c.MapOrigin(t.Context(), generation, origin)
	if err != nil {
		t.Fatalf("MapOrigin: %v", err)
	}
	device := held.Path

	if held.Size != int64(len(want)) {
		t.Errorf("the origin's size is %d, the generation's %d", held.Size, len(want))
	}

	// THE HOLD PINS THE DEVICE: the kernel refuses to unmap it while it is open.
	if err := c.ReleaseOrigin(t.Context(), origin); err == nil || !strings.Contains(err.Error(), "(16) Device or resource busy") {
		t.Errorf("releasing a held origin answered %v, not the kernel's busy", err)
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	readsTheGeneration := func(what string) {
		t.Helper()

		got, err := os.ReadFile(device)
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got[:len(want)], want) {
			t.Errorf("%s, the origin does not read the generation", what)
		}
	}
	readsTheGeneration("mapped")

	// THE KERNEL REFUSES THE WRITE, with EPERM on kernel 7.0, whether at the open or
	// the write; any other failure says nothing about read-only.
	if f, err := os.OpenFile(device, os.O_WRONLY, 0); err != nil {
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EROFS) && !errors.Is(err, syscall.EACCES) {
			t.Errorf("opening the origin to write failed for another reason: %v", err)
		}
	} else {
		_, werr := f.WriteAt(make([]byte, 4096), 0)
		if cerr := f.Close(); cerr != nil {
			t.Logf("close: %v", cerr)
		}
		if !errors.Is(werr, syscall.EPERM) && !errors.Is(werr, syscall.EROFS) {
			t.Errorf("a write to the read-only origin answered %v, not a refusal", werr)
		}
	}
	readsTheGeneration("after a refused write")

	again, err := c.MapOrigin(t.Context(), generation, origin)
	if err != nil || again.Path != device {
		t.Fatalf("mapping the mapped origin again answered %+v, %v; want %s", again, err, device)
	}

	if err := again.Close(); err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(rbd("device", "list"), origin); n != 1 {
		t.Errorf("the origin is mapped %d times", n)
	}

	// THE REAP: the generation's snapshot removed while the origin reads it.
	rbd("snap", "rm", cfg.ImagePool+"/"+generation)
	readsTheGeneration("after the reap")

	if afterReap, err := c.MapOrigin(t.Context(), generation, origin); err != nil {
		t.Errorf("an origin recording its generation was refused after the reap: %v", err)
	} else if err := afterReap.Close(); err != nil {
		t.Fatal(err)
	}

	if other, err := c.MapOrigin(t.Context(), golden+"@g2", origin); err == nil {
		t.Errorf("the origin was answered as another generation's: %+v", other)
		_ = other.Close()
	}

	// A HOLDER REFUSES THE RELEASE: a linear target over the origin, as a thin
	// volume holds it.
	holder := "billet-test-origin-holder"
	sectors := len(want) / 512
	if out, err := exec.CommandContext(t.Context(), "dmsetup", "create", holder, "--readonly", "--table",
		"0 "+strconv.Itoa(sectors)+" linear "+device+" 0").CombinedOutput(); err != nil {
		t.Fatalf("dmsetup create: %v: %s", err, out)
	}

	if err := c.ReleaseOrigin(t.Context(), origin); err == nil || !strings.Contains(err.Error(), "(16) Device or resource busy") {
		t.Errorf("releasing an origin a device-mapper target holds answered %v, not the kernel's busy", err)
	}

	if listed, err := c.Origins(t.Context(), prefix); err != nil || len(listed) != 1 || listed[0] != origin {
		t.Errorf("after the refused release the origins listed are %v, %v", listed, err)
	}
	readsTheGeneration("after the refused release")

	if out, err := exec.CommandContext(t.Context(), "dmsetup", "remove", "--retry", holder).CombinedOutput(); err != nil {
		t.Fatalf("dmsetup remove: %v: %s", err, out)
	}

	if err := c.ReleaseOrigin(t.Context(), origin); err != nil {
		t.Fatalf("ReleaseOrigin: %v", err)
	}

	if listed, err := c.Origins(t.Context(), prefix); err != nil || len(listed) != 0 {
		t.Errorf("after the release the origins listed are %v, %v", listed, err)
	}

	if strings.Contains(rbd("device", "list"), origin) {
		t.Error("the released origin is still mapped")
	}
}
