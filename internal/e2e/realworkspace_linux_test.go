//go:build linux

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/realsandbox"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// realWorkspaceHost is what a real Firecracker node needs to run workspaces, read from
// the environment the provider's own real tests read, inside the sandbox it runs in.
type realWorkspaceHost struct {
	image, kernel, pool string
	ceph                config.CephConfig
	sandbox             realsandbox.Sandbox
	// built is the egress host of the stack built last: a node's process owns its
	// network namespace's egress tables until it ends (ADR-049), so the next is built
	// only once that one is closed, as a restarted node's predecessor has ended.
	built *atomic.Pointer[egress.Host]
	// egressDir is the one node's egress state directory, which every stack built
	// for it reuses, as a restarted node finds its predecessor's records.
	egressDir string
}

// requireRealWorkspaceHost skips everywhere but a prepared Firecracker host with a
// holding golden generation, a Ceph cluster and a range for workspaces' veths; and there
// runs the test in a sandbox of its own (internal/realsandbox): its bridge and dnsmasq,
// chroot base, jail uids, workspace veths and namespaces, never beside a production node
// in the host's network namespace (#1254, #1257). It answers false in the outer run, whose
// caller returns at once: its test has run inside, and passed, failed or skipped there.
func requireRealWorkspaceHost(t *testing.T) (realWorkspaceHost, bool) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, mknods device nodes and makes namespaces")
	}

	env := realWorkspaceHost{
		image: os.Getenv("BILLET_TEST_GOLDEN_IMAGE"), kernel: os.Getenv("BILLET_TEST_KERNEL"),
		pool: os.Getenv("BILLET_TEST_WORKSPACE_NETWORK"),
		ceph: config.CephConfig{
			User: os.Getenv("BILLET_TEST_CEPH_USER"), KeyringPath: os.Getenv("BILLET_TEST_CEPH_KEYRING"),
			ImagePool: os.Getenv("BILLET_TEST_IMAGE_POOL"), CachePool: os.Getenv("BILLET_TEST_CACHE_POOL"),
		},
		built: &atomic.Pointer[egress.Host]{},
	}

	for name, value := range map[string]string{
		"BILLET_TEST_GOLDEN_IMAGE": env.image, "BILLET_TEST_KERNEL": env.kernel,
		"BILLET_TEST_WORKSPACE_NETWORK": env.pool, "BILLET_TEST_IMAGE_POOL": env.ceph.ImagePool,
		"BILLET_TEST_CACHE_POOL": env.ceph.CachePool,
	} {
		if value == "" {
			t.Skipf("set %s to run this on a prepared Firecracker host", name)
		}
	}

	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no /dev/kvm: %v", err)
	}

	// EVERYTHING ABOVE SKIPS BEFORE ANY SANDBOX IS MADE.
	sandbox, ok := realsandbox.Enter(t)
	if !ok {
		return realWorkspaceHost{}, false
	}

	env.sandbox = sandbox
	env.egressDir = t.TempDir()

	if env.sandbox.RBD == "" {
		t.Fatal("the sandbox has no rbd, and this host's ceph pools were named")
	}

	return env, true
}

// build is the stack's Firecracker backend over the real Ceph client, assembled as a
// node assembles it (app.FirecrackerRootDisk), its egress host prepared as a node's
// start prepares it. A stack built again after a restart builds another over the same
// host, as a restarted node process does.
func (env realWorkspaceHost) build(t *testing.T, deployment string) provider.Provider {
	t.Helper()

	client, err := ceph.New(env.ceph, ceph.WithMapOwner("e2e-"+deployment[:8]), ceph.WithBinary(env.sandbox.RBD))
	if err != nil {
		t.Fatalf("ceph.New: %v", err)
	}

	// THE LAST STACK'S NODE HAS ENDED, as a restarted node's predecessor has: its egress
	// host lets the sandbox's tables go before this one takes them.
	if last := env.built.Load(); last != nil {
		last.Close()
	}

	host := egress.NewHost(env.egressDir, slog.Default())
	t.Cleanup(host.Close)
	env.built.Store(host)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a workspace's list: %v", err)
	}

	p, err := firecracker.New(deployment, config.FirecrackerConfig{
		KernelImage: env.kernel, Bridge: env.sandbox.Bridge, WorkspaceNetwork: env.pool, WorkspaceVolume: config.GiB,
		ChrootBase: env.sandbox.ChrootBase, JailUIDMin: env.sandbox.JailUIDMin, JailUIDCount: env.sandbox.JailUIDCount,
	}, app.FirecrackerRootDisk(client), firecracker.WithBootWait(30*time.Second), firecracker.WithEgress(host),
		firecracker.WithLogger(slog.Default()))
	if err != nil {
		t.Fatalf("firecracker.New: %v", err)
	}

	return p
}

// rbdJSON runs rbd as the test's client and decodes its JSON answer.
func (env realWorkspaceHost) rbdJSON(t *testing.T, into any, args ...string) {
	t.Helper()

	full := append([]string{"--id", env.ceph.User, "--format", "json"}, args...)
	if env.ceph.KeyringPath != "" {
		full = append([]string{"--keyring", env.ceph.KeyringPath}, full...)
	}

	out, err := exec.CommandContext(t.Context(), env.sandbox.RBD, full...).Output()
	if err != nil {
		t.Fatalf("rbd %v: %v", args, err)
	}

	if err := json.Unmarshal(out, into); err != nil {
		t.Fatalf("decode rbd %v: %v", args, err)
	}
}

// volumeDevice is the host device the workspace's volume is mapped at here, "" for none.
func (env realWorkspaceHost) volumeDevice(t *testing.T, volume string) string {
	t.Helper()

	var rows []struct{ Pool, Name, Snap, Device string }

	env.rbdJSON(t, &rows, "device", "list")

	for _, row := range rows {
		if row.Pool == env.ceph.CachePool && row.Name == volume && row.Snap == "-" {
			return row.Device
		}
	}

	return ""
}

// volumeListed reports whether the cache pool lists the volume, which a discarded one
// it does not.
func (env realWorkspaceHost) volumeListed(t *testing.T, volume string) bool {
	t.Helper()

	var names []string

	env.rbdJSON(t, &names, "ls", env.ceph.CachePool)

	return slices.Contains(names, volume)
}

// tidy runs rbd as the test's client for a cleanup, on ctx, and logs a failure: one
// whose subject is already gone is the ordinary case, and a cleanup never fails a test.
func (env realWorkspaceHost) tidy(t *testing.T, ctx context.Context, args ...string) {
	t.Helper()

	// NEVER BLOCKLISTING THE HOST'S KERNEL CLIENT, which the node's own guests share: a
	// lock a cleanup breaks is broken without it, as the store's own commands do.
	full := append([]string{"--id", env.ceph.User, "--rbd_blocklist_on_break_lock", "false"}, args...)
	if env.ceph.KeyringPath != "" {
		full = append([]string{"--keyring", env.ceph.KeyringPath}, full...)
	}

	if out, err := exec.CommandContext(ctx, env.sandbox.RBD, full...).CombinedOutput(); err != nil {
		t.Logf("cleanup: rbd %v: %v (%s)", args, err, bytes.TrimSpace(out[max(0, len(out)-200):]))
	}
}

// purgeTrashed deletes what the cache pool's trash holds under name, which a discard
// moved there and a node's purge would delete in its own time.
func (env realWorkspaceHost) purgeTrashed(t *testing.T, ctx context.Context, name string) {
	t.Helper()

	full := []string{"--id", env.ceph.User, "--format", "json", "trash", "ls", env.ceph.CachePool}
	if env.ceph.KeyringPath != "" {
		full = append([]string{"--keyring", env.ceph.KeyringPath}, full...)
	}

	out, err := exec.CommandContext(ctx, env.sandbox.RBD, full...).Output()
	if err != nil {
		return
	}

	var entries []struct{ ID, Name string }
	if json.Unmarshal(out, &entries) != nil {
		return
	}

	for _, e := range entries {
		if e.Name == name {
			env.tidy(t, ctx, "trash", "rm", env.ceph.CachePool+"/"+e.ID)
		}
	}
}

// removeGolden removes what a golden built here left: its disk (golden-<builder>) with
// its generations, the state and memory it shared beside it, and the snapshot it was
// published as under the sandbox's chroot base.
func (env realWorkspaceHost) removeGolden(t *testing.T, g workspace.Golden) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
	defer cancel()

	disk := env.ceph.CachePool + "/golden-" + g.BuilderCompute

	env.tidy(t, ctx, "snap", "purge", disk)

	for _, image := range []string{disk, disk + "-state", disk + "-memory"} {
		env.tidy(t, ctx, "rm", image)
	}

	// UNDER THE SANDBOX'S CHROOT BASE, where its provider published it, never a
	// production node's.
	if g.Snapshot != "" && !strings.ContainsAny(g.Snapshot, "/.") {
		if err := os.RemoveAll(filepath.Join(env.sandbox.ChrootBase, "billet-snapshots", g.Snapshot)); err != nil {
			t.Errorf("remove the golden's published snapshot: %v", err)
		}
	}
}

// listFails is a provider whose next fails Lists fail, a host whose backend could not
// be read, counting those in failed. It carries the provider contract alone, so a node
// over it serves no workspace and keeps none: what it may do is list and destroy.
type listFails struct {
	provider.Provider

	fails, failed atomic.Int64
}

func (l *listFails) List(ctx context.Context) ([]*provider.Instance, error) {
	for n := l.fails.Load(); n > 0; n = l.fails.Load() {
		if l.fails.CompareAndSwap(n, n-1) {
			l.failed.Add(1)

			return nil, errors.New("the host could not be listed")
		}
	}

	return l.Provider.List(ctx)
}

// checkoutMounted reports whether the guest mounted its checkout: the device's ext4
// superblock, read through the host's page cache, where the VMM's writes are before a
// detach writes them back, carries the agent's label and a mount count of at least one,
// which mkfs leaves at zero and only a mount raises. The agent mounts it only at the
// checkout-dir its host named, /work/<owner>/<name>, and nowhere else (#517), so a
// mount is a mount there; ext4's "Last mounted on" is answered too, for the log, and
// proves nothing, since ext4 records it at a file's first open, not at the mount.
func checkoutMounted(t *testing.T, device string) (bool, string) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "dumpe2fs", "-h", device).Output()
	if err != nil {
		return false, ""
	}

	label, mounts, on := "", -1, ""

	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}

		switch strings.TrimSpace(key) {
		case "Filesystem volume name":
			label = strings.TrimSpace(value)
		case "Mount count":
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				mounts = n
			}
		case "Last mounted on":
			on = strings.TrimSpace(value)
		}
	}

	return label == "billet-checkout" && mounts >= 1, on
}

// A WORKSPACE FROM A GOLDEN, THROUGH THE CONTROL PLANE, ON A REAL FIRECRACKER HOST (#976):
// a golden built and captured through the plane, a workspace created from it whose
// guest mounts a checkout of its own, kept past the lease TTL and across a restart of
// the whole stack, and destroyed only on request, its capacity released only on the
// backend's proof, its checkout let go of and then discarded.
//
// It skips wherever requireRealWorkspaceHost does. Its golden generation's agent must
// carry the workspace branch (scripts/build-guest-image.sh); every image, volume, jail
// and snapshot it makes is named for it and removed.
func TestRealFirecrackerWorkspaceLivesUntilItsOwnerDestroysIt(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	const ttl = 2 * time.Second

	// EVERYTHING THE TEST MADE GOES AFTER THE STACK'S OWN TEARDOWN, so this is registered
	// before the stack (cleanups run in reverse): a workspace VMM still running is
	// destroyed through the last provider built, which unmaps its checkout and discards
	// its root disk, and only then are the volume, the trashed root disk and the golden
	// removed, the golden last, since a trashed clone of it links its generation.
	var (
		current         provider.Provider
		compute, volume string
		golden          workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()

		if current != nil && compute != "" {
			if _, err := current.Destroy(ctx, provider.InstanceName(compute)); err != nil {
				t.Logf("cleanup: destroy the workspace's VMM: %v", err)
			}
		}

		if volume != "" {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
		}

		if compute != "" {
			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	opts := []stackOpt{
		overTheWire, withBackend(config.ProviderFirecracker, build), withLeaseTTL(ttl),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}},
					PreviewPorts: []uint16{8080}},
			}
		}),
	}

	s := newStack(t, opts...)
	stop := s.run(t)

	ctl := s.scheduler.Workspaces()
	began := time.Now()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	// THE CLEANUP KNOWS THE GOLDEN FROM ITS BUILD, refreshed while it is waited for, so a
	// capture that published its disk and stalled is still removed.
	golden = g

	// WHERE A BUILD STANDS IS LOGGED AS IT MOVES, so one that never publishes says where it
	// stopped.
	var seen string

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got
		now := string(got.State)

		if got.BuilderCompute != "" {
			cmp, err := s.alloc.WorkspaceCompute(t.Context(), got.BuilderCompute)
			now += fmt.Sprintf(", builder %s on %q: %s %q (%v)", got.BuilderCompute, cmp.Node, cmp.Phase, cmp.Detail, err)
		}

		if now != seen {
			t.Logf("golden %s: %s", got.ID, now)
			seen = now
		}

		// A FAILED BUILD NEVER PUBLISHES: its reason is above.
		if got.State == workspace.GoldenFailed {
			t.Fatalf("golden %s failed", got.ID)
		}

		return got.State == workspace.GoldenPublished
	})

	published, err := s.alloc.Golden(t.Context(), g.ID)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}

	golden = published

	t.Logf("golden %s built, captured and published in %s", golden.ID, time.Since(began).Round(time.Millisecond))

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	before := usedVCPU(t, s)
	began = time.Now()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "real-one",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	compute, volume = ws.CurrentCompute, ws.Volume

	waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to run", func() bool {
		return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
	})

	ws = workspaceIn(t, s, ws.ID)
	name := provider.InstanceName(ws.CurrentCompute)

	t.Logf("workspace %s created and running in %s", ws.ID, time.Since(began).Round(time.Millisecond))

	if got := usedVCPU(t, s); got != before+2 {
		t.Fatalf("a running workspace charges %d vCPU, want 2", got-before)
	}

	// ITS OWN CHECKOUT, mapped here and mounted by its guest.
	device := env.volumeDevice(t, ws.Volume)
	if device == "" {
		t.Fatalf("the workspace's volume %s is not mapped on this host", ws.Volume)
	}

	var lastMountedOn string

	waitUntilWithin(t, time.Minute, "the guest to format and mount its checkout", func() bool {
		mounted, on := checkoutMounted(t, device)
		lastMountedOn = on

		return mounted
	})

	t.Logf("the checkout is mounted; ext4's last mounted on: %q", lastMountedOn)

	// OUTLIVE THE TTL, the reaper and the sweep, several times over.
	time.Sleep(4 * ttl)

	if !listed(t, s.provider, name) {
		t.Fatalf("the workspace's VMM was destroyed without a request")
	}

	if got := workspaceIn(t, s, ws.ID); got.State != workspace.StateRunning || got.CurrentCompute != ws.CurrentCompute {
		t.Fatalf("past %s of lease TTL the workspace is %s on %s", 4*ttl, got.State, got.CurrentCompute)
	}

	// AND A RESTART OF THE WHOLE STACK: a new node process over a new provider finds the
	// workspace's VMM, recovers it neither as an orphan nor as a job, and keeps it charged.
	stop()
	s.closeDB()

	s = newStackIn(t, s.dir, s.plane, opts...)
	stop = s.run(t)
	defer stop()

	ctl = s.scheduler.Workspaces()

	if err := s.runner.Recover(t.Context()); err != nil {
		t.Fatalf("Recover after the restart: %v", err)
	}

	time.Sleep(4 * ttl)

	if !listed(t, s.provider, name) {
		t.Fatalf("the restarted node destroyed a workspace's VMM")
	}

	if got := usedVCPU(t, s); got != before+2 {
		t.Fatalf("after the restart the workspace charges %d vCPU, want 2", got-before)
	}

	if env.volumeDevice(t, ws.Volume) != device {
		t.Fatalf("after the restart the checkout is mapped at %q, want %s", env.volumeDevice(t, ws.Volume), device)
	}

	// AND THE SAME HOST UNDER ANOTHER NAME (#1081): a node process named otherwise over
	// this host's jails lists the workspace's VMM, which the ledger charges to the
	// stack's node. With its list read, its registration is refused; with its list
	// unreadable when it registers, it is admitted and its recovery, refused, ends
	// nothing. The VMM runs on, its checkout mapped where it was.
	vmmGone := func() bool { return !listed(t, s.provider, name) }

	for _, failFirst := range []int64{0, 1} {
		renamed := &listFails{Provider: s.provider}
		renamed.fails.Store(failFirst)

		loop := startRenamedNode(t, s, renamed)
		requireRefusedBackToTheOldName(t, loop, s.node, vmmGone)

		if failFirst > 0 {
			loop.recoveryRefused(t, s.node)
		}

		if renamed.failed.Load() != failFirst {
			t.Fatalf("the renamed node's registration read its list %d times unreadable, want %d",
				renamed.failed.Load(), failFirst)
		}
	}

	if !listed(t, s.provider, name) || env.volumeDevice(t, ws.Volume) != device {
		t.Fatalf("after the host registered as %s, the workspace's VMM is listed %v with its checkout at %q",
			renamedHost, listed(t, s.provider, name), env.volumeDevice(t, ws.Volume))
	}

	// DESTROY, on request: the VMM proved gone, then the charge released, the checkout
	// let go of, and the volume discarded.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	waitUntilWithin(t, 2*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
		return workspaceIn(t, s, ws.ID).State == workspace.StateDestroyed
	})

	gone, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil || gone.GoneProof != workspace.ProofTeardownStopped {
		t.Fatalf("the destroyed compute was released on %q (%v), want the backend's proof", gone.GoneProof, err)
	}

	if listed(t, s.provider, name) {
		t.Fatalf("a destroyed workspace's VMM is still listed")
	}

	if got := usedVCPU(t, s); got != before {
		t.Fatalf("a destroyed workspace still charges %d vCPU", got-before)
	}

	if dev := env.volumeDevice(t, ws.Volume); dev != "" {
		t.Fatalf("a destroyed workspace's checkout is still mapped at %s", dev)
	}

	waitUntilWithin(t, time.Minute, "the workspace's volume to be discarded", func() bool {
		return !env.volumeListed(t, ws.Volume)
	})

	t.Logf("destroyed, released on proof and discarded; the whole run took %s", time.Since(began).Round(time.Second))

	if _, err := ctl.Create(context.WithoutCancel(t.Context()), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "outside",
		GoldenID: golden.ID, By: "octocat",
		Network: &workspace.Network{Allow: []string{"evil.example"}},
	}); !errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "evil.example") {
		t.Errorf("a workspace asking for a list outside the configured one: %v, want it refused, naming the entry",
			err)
	}
}
