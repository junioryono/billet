package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/realsandbox"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// hostRun runs a host command in the host's network and mount namespaces, as the
// sandbox's rbd does: a device-mapper or loop command made in a namespace a test throws
// away would wait on udev events broadcast in the host's alone.
func hostRun(ctx context.Context, bin string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, "nsenter", append([]string{"--net=/proc/1/ns/net", "--mount=/proc/1/ns/mnt",
		"--", bin}, args...)...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// realRootPool is a loop-backed root pool and the provider over it, as a node with
// node.firecracker.root_pool assembles them, in a sandbox of the test's own.
type realRootPool struct {
	sandbox    realsandbox.Sandbox
	cephCfg    config.CephConfig
	client     *ceph.Client
	pool       *thinpool.Pool
	meta, data string
	stateDir   string
	prefix     string
	deployment string
	image      string
	kernel     string
}

// requireRealRootPool skips everywhere but a prepared Firecracker host with a holding
// golden generation and a Ceph cluster, and there runs the test in a sandbox of its own
// (internal/realsandbox), its pool a loop-backed one named for the sandbox (#707).
func requireRealRootPool(t *testing.T) (*realRootPool, bool) {
	t.Helper()

	if os.Getenv("BILLET_REAL_ROOTPOOL") != "1" {
		t.Skip("BILLET_REAL_ROOTPOOL=1 runs this against the host's device mapper, Ceph and Firecracker")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, and the pool's loop and device-mapper devices are made")
	}

	env := &realRootPool{
		image: os.Getenv("BILLET_TEST_GOLDEN_IMAGE"), kernel: os.Getenv("BILLET_TEST_KERNEL"),
		cephCfg: config.CephConfig{
			User: os.Getenv("BILLET_TEST_CEPH_USER"), KeyringPath: os.Getenv("BILLET_TEST_CEPH_KEYRING"),
			ImagePool: os.Getenv("BILLET_TEST_IMAGE_POOL"), CachePool: os.Getenv("BILLET_TEST_CACHE_POOL"),
		},
	}

	for name, value := range map[string]string{
		"BILLET_TEST_GOLDEN_IMAGE": env.image, "BILLET_TEST_KERNEL": env.kernel,
		"BILLET_TEST_IMAGE_POOL": env.cephCfg.ImagePool, "BILLET_TEST_CACHE_POOL": env.cephCfg.CachePool,
	} {
		if value == "" {
			t.Skipf("set %s to run this on a prepared Firecracker host", name)
		}
	}

	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no /dev/kvm: %v", err)
	}

	sandbox, ok := realsandbox.Enter(t)
	if !ok {
		return nil, false
	}

	env.sandbox = sandbox

	if sandbox.RBD == "" {
		t.Fatal("the sandbox has no rbd, and this host's ceph pools were named")
	}

	id := make([]byte, deploymentid.Length/2)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}

	env.deployment = hex.EncodeToString(id)
	env.prefix = ceph.OriginPrefixFor(env.deployment, "rootpool-"+sandbox.Tag())

	client, err := ceph.New(env.cephCfg, ceph.WithMapOwner("rp-"+sandbox.Tag()), ceph.WithBinary(sandbox.RBD))
	if err != nil {
		t.Fatalf("ceph.New: %v", err)
	}

	env.client = client
	env.stateDir = t.TempDir()

	return env, true
}

// loopDevice attaches a sparse file of size bytes as a loop device, detached at the
// test's end.
func (env *realRootPool) loopDevice(t *testing.T, name string, size int64) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}

	out, err := hostRun(t.Context(), "losetup", "--find", "--show", path)
	if err != nil {
		t.Fatal(err)
	}

	dev := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		if _, err := hostRun(context.WithoutCancel(t.Context()), "losetup", "-d", dev); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	return dev
}

// makePool makes the sandbox's pool: a metadata device and a sparse data device of
// dataSize bytes, formatted, named for the sandbox.
func (env *realRootPool) makePool(t *testing.T, dataSize int64) {
	t.Helper()

	env.meta = env.loopDevice(t, "meta", 256<<20)
	env.data = env.loopDevice(t, "data", dataSize)

	pool, err := thinpool.New("billet-st-"+env.sandbox.Tag()+"-roots", env.meta, env.data, hostRun)
	if err != nil {
		t.Fatal(err)
	}

	if err := pool.Format(t.Context()); err != nil {
		t.Fatalf("Format: %v", err)
	}

	t.Cleanup(func() {
		if _, err := hostRun(context.WithoutCancel(t.Context()), "dmsetup", "remove", "--retry", pool.Name); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	env.pool = pool
}

// provider is the Firecracker backend over disk, in the sandbox.
func (env *realRootPool) provider(t *testing.T, disk firecracker.RootDisk) *firecracker.Provider {
	t.Helper()

	p, err := firecracker.New(env.deployment, config.FirecrackerConfig{
		KernelImage: env.kernel, Bridge: env.sandbox.Bridge, ChrootBase: env.sandbox.ChrootBase,
		JailUIDMin: env.sandbox.JailUIDMin, JailUIDCount: env.sandbox.JailUIDCount,
	}, disk, firecracker.WithBootWait(30*time.Second), firecracker.WithLogger(slog.Default()))
	if err != nil {
		t.Fatalf("firecracker.New: %v", err)
	}

	return p
}

// launch launches one guest of the golden generation, destroyed at the test's end if
// the test has not.
func (env *realRootPool) launch(t *testing.T, p *firecracker.Provider) string {
	t.Helper()

	lease := make([]byte, 16)
	if _, err := rand.Read(lease); err != nil {
		t.Fatal(err)
	}

	name := provider.InstanceName(hex.EncodeToString(lease))

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()

		if _, err := p.Destroy(ctx, name); err != nil {
			t.Logf("cleanup: destroy %s: %v", name, err)
		}
	})

	inst, err := p.Launch(t.Context(), provider.Spec{
		Name: name, Image: env.image, VCPU: 2, Memory: config.GiB, Command: []string{"./run.sh"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration",
	})
	if err != nil {
		t.Fatalf("Launch %s: %v", name, err)
	}

	if !inst.Running {
		t.Fatalf("%s launched and is not running", name)
	}

	return name
}

// inStore says whether the cache pool holds an image of name, by rbd's own answer: a
// name it does not hold answers ENOENT, and anything else fails the test.
func (env *realRootPool) inStore(t *testing.T, name string) bool {
	t.Helper()

	args := []string{"--id", env.cephCfg.User, "info", env.cephCfg.CachePool + "/" + name}
	if env.cephCfg.KeyringPath != "" {
		args = append([]string{"--keyring", env.cephCfg.KeyringPath}, args...)
	}

	out, err := exec.CommandContext(t.Context(), env.sandbox.RBD, args...).CombinedOutput()
	if err == nil {
		return true
	}

	if strings.Contains(string(out), "No such file or directory") {
		return false
	}

	t.Fatalf("rbd info %s: %v: %s", name, err, out)

	return false
}

// writeSectors is how many sectors the block device dev has written, the seventh
// field of /sys/block/<name>/stat.
func writeSectors(t *testing.T, dev string) int64 {
	t.Helper()

	raw, err := os.ReadFile("/sys/block/" + filepath.Base(dev) + "/stat")
	if err != nil {
		t.Fatal(err)
	}

	fields := strings.Fields(string(raw))
	if len(fields) < 7 {
		t.Fatalf("%s's stat is %q", dev, raw)
	}

	n, err := strconv.ParseInt(fields[6], 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// mapped says whether the device-mapper device name exists.
func mapped(t *testing.T, name string) bool {
	t.Helper()

	_, err := hostRun(t.Context(), "dmsetup", "info", name)

	return err == nil
}

// A NODE'S ROOT DISKS ON A REAL POOL (#707, ADR-033), in a sandbox: guests of a real
// golden generation launch on thin volumes whose writes reach the pool's data device
// and never Ceph; a pool short of room for the next makes it an RBD clone in the cache
// pool, counted; a disk whose pool could not be proved launches every guest in Ceph;
// and every teardown leaves no device, record or image behind once the purge has run.
//
// OPT IN, AS ROOT, on a prepared Firecracker host: BILLET_REAL_ROOTPOOL=1, with
// BILLET_TEST_GOLDEN_IMAGE (image@generation), BILLET_TEST_KERNEL, BILLET_TEST_IMAGE_POOL,
// BILLET_TEST_CACHE_POOL and BILLET_TEST_CEPH_USER (and _KEYRING). Its data device is a
// sparse file a little larger than the generation, which a pool must have free for a
// volume of it.
func TestRealRootPoolKeepsRootDisksLocalAndFallsBackToCeph(t *testing.T) {
	env, ok := requireRealRootPool(t)
	if !ok {
		return
	}

	// THE DATA DEVICE: room for one volume of the generation and no more, once a
	// filler holds some of it.
	generationSize := env.generationSize(t)
	env.makePool(t, generationSize+(2<<30))

	disk, err := thinroot.New(slog.Default(), env.client, env.pool, env.stateDir, env.prefix, 85)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		// THE PURGES THE TEARDOWNS STARTED JOINED FIRST, then the purge again until the
		// pool holds nothing, before its devices go: a purge that found a volume briefly
		// held open (udev's probe) leaves it for the next.
		for deadline := time.Now().Add(3 * time.Minute); ; {
			disk.WaitPurges()

			if _, err := disk.PurgeTrash(ctx); err != nil {
				t.Logf("cleanup: purge: %v", err)
			}

			disk.WaitPurges()

			reg, err := thinpool.OpenRegistry(env.stateDir)
			if err != nil || len(reg.Volumes()) == 0 {
				break
			}

			if time.Now().After(deadline) {
				t.Logf("cleanup: the registry still holds %v; the pool's devices may be left", reg.Volumes())

				break
			}

			time.Sleep(2 * time.Second)
		}

		if _, err := disk.Reclaim(ctx); err != nil {
			t.Logf("cleanup: reclaim: %v", err)
		}
	})

	p := env.provider(t, disk)

	// ONE GUEST ON THE POOL: its root disk is a thin volume, and its writes reach the
	// pool's data device, never an image in the cache pool.
	written := writeSectors(t, env.data)
	onPool := env.launch(t, p)

	if !mapped(t, onPool) {
		t.Fatalf("%s's root disk is no device-mapper device", onPool)
	}

	if env.inStore(t, onPool) {
		t.Errorf("%s, launched on the pool, has an image in the cache pool", onPool)
	}

	// THE GUEST'S OWN WRITES, once it has booted: a launch answers about 100 ms after
	// its VMM starts (measured on the reference node, 2026-12-04), before the guest
	// has written anything, and what it writes reaches the data device once the host
	// writes its pages back, which sync asks for.
	deadline := time.Now().Add(90 * time.Second)
	for writeSectors(t, env.data) <= written {
		if time.Now().After(deadline) {
			t.Fatalf("the pool's data device took no writes in the 90 s after %s's launch", onPool)
		}

		if _, err := hostRun(t.Context(), "sync"); err != nil {
			t.Fatal(err)
		}

		time.Sleep(2 * time.Second)
	}

	// A POOL SHORT OF ROOM FOR ANOTHER VOLUME OF THE GENERATION: a filler thin volume
	// holds 2.5 GiB of the 2 GiB beyond one volume's size.
	env.fill(t, 5<<29)

	inCeph := env.launch(t, p)

	if !env.inStore(t, inCeph) || mapped(t, inCeph) {
		t.Errorf("%s, launched on a pool without room for it, is not an RBD clone", inCeph)
	}

	if f, ok, err := thinroot.ReadFallback(env.stateDir); err != nil || !ok || f.Reason != thinroot.FallbackFull ||
		f.Count != 1 {
		t.Errorf("the fallback record reads %+v, %v, %v", f, ok, err)
	}

	// A DISK WHOSE POOL COULD NOT BE PROVED: every launch in Ceph, recorded so.
	degradedDir := t.TempDir()

	named, err := thinpool.New(env.pool.Name, "/dev/disk/by-partlabel/billet-st-"+env.sandbox.Tag()+"-absent-meta",
		"/dev/disk/by-partlabel/billet-st-"+env.sandbox.Tag()+"-absent-data", hostRun)
	if err != nil {
		t.Fatal(err)
	}

	degraded, err := thinroot.NewDegraded(slog.Default(), env.client, named, degradedDir, env.prefix, 85,
		func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("the test's drive is absent") })
	if err != nil {
		t.Fatal(err)
	}

	unproved := env.launch(t, env.provider(t, degraded))

	if !env.inStore(t, unproved) {
		t.Errorf("%s, launched without a pool, is not an RBD clone", unproved)
	}

	if f, ok, err := thinroot.ReadFallback(degradedDir); err != nil || !ok || f.Reason != thinroot.FallbackUnavailable {
		t.Errorf("the degraded disk's fallback record reads %+v, %v, %v", f, ok, err)
	}

	// EVERY TEARDOWN, then the purge: nothing of any of the three is left.
	for _, name := range []string{onPool, inCeph} {
		if _, err := p.Destroy(t.Context(), name); err != nil {
			t.Fatalf("Destroy %s: %v", name, err)
		}
	}

	if _, err := env.provider(t, degraded).Destroy(t.Context(), unproved); err != nil {
		t.Fatalf("Destroy %s: %v", unproved, err)
	}

	// A TEARDOWN'S DISCARD STARTS A PURGE OF ITS OWN, which removes the pool's volume, its
	// blocks discarded, and releases its origin, with no sweep; then the sweep's purge
	// takes the store's trash.
	disk.WaitPurges()

	if reg, err := thinpool.OpenRegistry(env.stateDir); err != nil || len(reg.Volumes()) != 0 ||
		len(reg.Origins()) != 0 {
		t.Errorf("after the teardowns' purges the registry holds %v (%v)", reg, err)
	}

	if mapped(t, onPool) {
		t.Errorf("%s's thin volume is still a device after its purge", onPool)
	}

	if _, err := disk.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("the disk's purge: %v", err)
	}

	if _, err := degraded.PurgeTrash(t.Context()); err != nil {
		t.Logf("the degraded disk's purge answered %v (its pool is absent, as it should be)", err)
	}

	for _, name := range []string{inCeph, unproved} {
		if env.inStore(t, name) {
			t.Errorf("%s's RBD clone is still in the cache pool after its purge", name)
		}
	}
}

// generationSize is the golden generation's size in bytes.
func (env *realRootPool) generationSize(t *testing.T) int64 {
	t.Helper()

	image, _, _ := strings.Cut(env.image, "@")

	args := []string{"--id", env.cephCfg.User, "--format", "json", "info", env.cephCfg.ImagePool + "/" + image}
	if env.cephCfg.KeyringPath != "" {
		args = append([]string{"--keyring", env.cephCfg.KeyringPath}, args...)
	}

	out, err := exec.CommandContext(t.Context(), env.sandbox.RBD, args...).Output()
	if err != nil {
		t.Fatalf("rbd info %s: %v", image, err)
	}

	i := bytes.Index(out, []byte(`"size":`))
	if i < 0 {
		t.Fatalf("rbd info %s answered no size: %s", image, out)
	}

	digits := strings.TrimLeft(string(out[i+len(`"size":`):]), " ")
	end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' })
	size, err := strconv.ParseInt(digits[:end], 10, 64)
	if err != nil || size <= 0 {
		t.Fatalf("rbd info %s's size %q: %v", image, digits[:end], err)
	}

	return size
}

// fill writes size bytes into a filler thin volume of the pool, of an id no registry
// hands out, removed at the test's end.
func (env *realRootPool) fill(t *testing.T, size int64) {
	t.Helper()

	const fillerID = 16777000

	name := "billet-st-" + env.sandbox.Tag() + "-filler"
	pool := "/dev/mapper/" + env.pool.Name

	for _, args := range [][]string{
		{"dmsetup", "message", pool, "0", fmt.Sprintf("create_thin %d", fillerID)},
		{"dmsetup", "create", name, "--table", fmt.Sprintf("0 %d thin %s %d", size/512, pool, fillerID)},
		{"dd", "if=/dev/urandom", "of=/dev/mapper/" + name, "bs=4M", fmt.Sprintf("count=%d", size/(4<<20)),
			"oflag=direct", "status=none"},
	} {
		if _, err := hostRun(t.Context(), args[0], args[1:]...); err != nil {
			t.Fatalf("fill the pool: %v", err)
		}
	}

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if _, err := hostRun(ctx, "dmsetup", "remove", "--retry", name); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if _, err := hostRun(ctx, "dmsetup", "message", pool, "0", fmt.Sprintf("delete %d", fillerID)); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})
}
