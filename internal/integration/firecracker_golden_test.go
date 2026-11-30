package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A GOLDEN'S WHOLE LIFE ON A REAL HOST, through the production Ceph client and the
// production Firecracker provider assembled as a node assembles them (app.
// FirecrackerRootDisk), so every capability the plane will ask is the one a node has:
//
//   - a golden build boots and holds before it reads anything per-lease, and is captured
//     at that hold, its disk labelled with who published it;
//   - it is shared into the cluster, its local copy removed, and fetched back under
//     another name, digested on arrival, which is the path a second node of the cluster
//     takes;
//   - three forks are restored from the fetched copy, each released from the hold, and
//     reported as what the golden holds;
//   - the local copy is removed and the golden reclaimed from the cluster while the forks
//     run, and they keep running;
//   - once they are destroyed the purge deletes the reclaimed disk from the trash.
//
// THE GOLDEN IMAGE MUST CARRY AN AGENT THAT HOLDS (scripts/build-guest-image.sh, #508):
// one built before it never answers at its hold, which this test reports as such.
func TestRealGoldenIsHeldSharedFetchedRestoredAndReclaimed(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, creates a device node and attaches a tap")
	}

	if kvm, err := os.Open("/dev/kvm"); err != nil {
		t.Skipf("no usable /dev/kvm: %v", err)
	} else if err := kvm.Close(); err != nil {
		t.Fatalf("close /dev/kvm after the preflight: %v", err)
	}

	image := requiredEnv(t, "BILLET_TEST_GOLDEN_IMAGE",
		"a golden image snapshot whose agent holds, written image@generation")
	imagePool := requiredEnv(t, "BILLET_TEST_IMAGE_POOL", "the golden-image pool")
	cachePool := requiredEnv(t, "BILLET_TEST_CACHE_POOL", "the per-job clone pool")
	bridge := requiredEnv(t, "BILLET_TEST_BRIDGE", "the host bridge for the guest")
	kernel := requiredEnv(t, "BILLET_TEST_KERNEL", "an uncompressed guest kernel")

	cephCfg := config.CephConfig{
		ConfPath: os.Getenv("BILLET_TEST_CEPH_CONF"), User: os.Getenv("BILLET_TEST_CEPH_USER"),
		KeyringPath: os.Getenv("BILLET_TEST_CEPH_KEYRING"), ImagePool: imagePool, CachePool: cachePool,
	}
	if cephCfg.User == "" {
		cephCfg.User = config.DefaultCephUser
	}

	client, err := ceph.New(cephCfg)
	if err != nil {
		t.Fatalf("construct the production Ceph client: %v", err)
	}

	const deployment = "0123456789abcdef0123456789abcdef"

	fcCfg := config.FirecrackerConfig{KernelImage: kernel, Bridge: bridge}
	fcCfg.Normalize()

	p, err := firecracker.New(deployment, fcCfg, app.FirecrackerRootDisk(client),
		firecracker.WithBootWait(20*time.Second), firecracker.WithNodeName("integration-golden"))
	if err != nil {
		t.Fatalf("construct the production Firecracker provider: %v", err)
	}

	storeID, err := p.StoreID(t.Context())
	if err != nil || !strings.HasPrefix(storeID, "ceph:") || !strings.HasSuffix(storeID, "/"+cachePool) {
		t.Fatalf("StoreID = %q, %v", storeID, err)
	}

	builderLease := freshLease(t)
	builder := provider.InstanceName(builderLease)
	snapshot, fetched := "integration-golden-"+builderLease[:8], "integration-fetched-"+builderLease[:8]

	// LAST CLEANUP FIRST: whatever the test reaches, the golden leaves the cluster, and
	// the published copies leave the store.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if err := p.ReclaimGolden(ctx, builderLease); err != nil {
			t.Logf("reclaim the golden in cleanup: %v", err)
		}

		// THE PURGE IS THE NODE'S, over the whole pool's trash, so a pass can take
		// minutes beside a production node's discards.
		for range 30 {
			purgeStarted := time.Now()

			_, err := p.PurgeDiscarded(ctx)
			if err == nil && !inTrash(ctx, t, cephCfg, ceph.GoldenPrefix+builderLease) {
				t.Logf("the purge deleted the reclaimed golden in %s", time.Since(purgeStarted).Round(time.Second))

				return
			}

			time.Sleep(2 * time.Second)
		}

		t.Errorf("the golden %s%s is still in the cache pool's trash", ceph.GoldenPrefix, builderLease)
	})

	t.Cleanup(func() {
		if _, err := p.Destroy(context.WithoutCancel(t.Context()), builder); err != nil {
			t.Errorf("cleanup the builder: %v", err)
		}
	})

	booted := time.Now()

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: image, VCPU: 2, Memory: 1 * config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the golden build: %v", err)
	}

	evidence, err := p.Capture(t.Context(), builder, snapshot, "repository:billet-testbed/jobs")

	// BOTH LOCAL COPIES GO WHATEVER THE TEST REACHES, each only if it is this golden: a
	// removal of one already removed, or never fetched, is done.
	t.Cleanup(func() {
		for _, name := range []string{snapshot, fetched} {
			if err := p.RemoveGolden(context.WithoutCancel(t.Context()), name, evidence); err != nil {
				t.Errorf("remove the local copy %s in cleanup: %v", name, err)
			}
		}
	})

	if err != nil {
		t.Fatalf("Capture the golden build at its hold: %v", err)
	}

	t.Logf("booted, held and captured a 1 GiB golden build in %s", time.Since(booted).Round(time.Millisecond))

	// NOT RECLAIMED WHILE ITS BUILDER LIVES: this node holds its jail, and the store sees
	// the builder's mapping as a watcher, each refusing on its own.
	if err := p.ReclaimGolden(t.Context(), builderLease); !errors.Is(err, provider.ErrGoldenInUse) {
		t.Fatalf("ReclaimGolden while its builder runs = %v, want ErrGoldenInUse", err)
	}

	if err := client.ReclaimGolden(t.Context(), builderLease, deployment); !errors.Is(err, ceph.ErrGoldenOpen) ||
		!strings.Contains(err.Error(), "is mapped by client.") {
		t.Fatalf("the store's reclaim while the builder maps the golden = %v, want it refused as mapped", err)
	}

	if _, err := p.Destroy(t.Context(), builder); err != nil {
		t.Fatalf("Destroy the builder, which is never resumed: %v", err)
	}

	// THE DISK SAYS WHO PUBLISHED IT.
	golden := findGolden(t, p, builderLease)
	if golden.Deployment != deployment || golden.Node != "integration-golden" || golden.Snapshot != snapshot ||
		golden.Scope != "repository:billet-testbed/jobs" || !golden.Disk {
		t.Errorf("the published golden reads %+v", golden)
	}

	shareStarted := time.Now()

	if err := p.ShareGolden(t.Context(), snapshot, evidence); err != nil {
		t.Fatalf("ShareGolden: %v", err)
	}

	t.Logf("shared the golden's files into the cluster in %s", time.Since(shareStarted).Round(time.Millisecond))

	if !findGolden(t, p, builderLease).Shared {
		t.Error("the shared golden is not listed as shared")
	}

	if err := p.RemoveGolden(t.Context(), snapshot, evidence); err != nil {
		t.Fatalf("RemoveGolden of the captured copy: %v", err)
	}

	fetchStarted := time.Now()

	if err := p.FetchGolden(t.Context(), fetched, evidence); err != nil {
		t.Fatalf("FetchGolden: %v", err)
	}

	t.Logf("fetched and digested the golden in %s", time.Since(fetchStarted).Round(time.Millisecond))

	forks := make([]string, 3)
	for i := range forks {
		forks[i] = provider.InstanceName(freshLease(t))
	}

	t.Cleanup(func() {
		for _, fork := range forks {
			if _, err := p.Destroy(context.WithoutCancel(t.Context()), fork); err != nil {
				t.Errorf("cleanup the fork %s: %v", fork, err)
			}
		}
	})

	for _, fork := range forks {
		started := time.Now()

		inst, err := p.Restore(t.Context(), provider.Spec{
			Name: fork, Image: image, VCPU: 2, Memory: 1 * config.GiB, Trust: provider.TrustTrusted,
			Command: []string{"./run.sh"}, JITConfig: "not-a-real-registration",
		}, fetched, evidence)
		if err != nil {
			t.Fatalf("Restore and release the fork %s: %v", fork, err)
		}

		if !inst.Running {
			t.Errorf("the fork %s is not running", fork)
		}

		t.Logf("restored and released %s in %s", fork, time.Since(started).Round(time.Millisecond))
	}

	holds, err := p.GoldenHolds(t.Context(), builderLease)
	if err != nil {
		t.Fatalf("GoldenHolds: %v", err)
	}

	for _, fork := range forks {
		if !slices.Contains(holds.Instances, fork) || !slices.Contains(holds.Clones, cachePool+"/"+fork) {
			t.Errorf("GoldenHolds = %+v, want the fork %s and its clone", holds, fork)
		}
	}

	// THE GOLDEN GOES WHILE ITS FORKS RUN, and they go on running.
	if err := p.RemoveGolden(t.Context(), fetched, evidence); err != nil {
		t.Fatalf("RemoveGolden of the fetched copy: %v", err)
	}

	if err := p.ReclaimGolden(t.Context(), builderLease); err != nil {
		t.Fatalf("ReclaimGolden with its forks running: %v", err)
	}

	if reclaimed := findGolden(t, p, builderLease); reclaimed.Disk || reclaimed.Shared {
		t.Errorf("after the reclaim the golden reads %+v", reclaimed)
	}

	time.Sleep(3 * time.Second)

	instances, err := p.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, fork := range forks {
		if !slices.ContainsFunc(instances, func(i *provider.Instance) bool { return i.Name == fork && i.Running }) {
			t.Errorf("the fork %s stopped when its golden was reclaimed", fork)
		}
	}

	if !inTrash(t.Context(), t, cephCfg, ceph.GoldenPrefix+builderLease) {
		t.Error("the reclaimed golden is not in the cache pool's trash")
	}

	// AND WHAT STILL READS IT IS STILL REPORTED, from the trash.
	after, err := p.GoldenHolds(t.Context(), builderLease)
	if err != nil {
		t.Fatalf("GoldenHolds after the reclaim: %v", err)
	}

	for _, fork := range forks {
		if !slices.Contains(after.Clones, cachePool+"/"+fork) {
			t.Errorf("GoldenHolds after the reclaim = %+v, want the fork %s's clone", after, fork)
		}
	}
}

// findGolden is the store's listing of builder's golden, or an empty one.
func findGolden(t *testing.T, p *firecracker.Provider, builder string) provider.GoldenDisk {
	t.Helper()

	goldens, err := p.GoldenDisks(t.Context())
	if err != nil {
		t.Fatalf("GoldenDisks: %v", err)
	}

	for i := range goldens {
		if goldens[i].Builder == builder {
			return goldens[i]
		}
	}

	return provider.GoldenDisk{Builder: builder}
}

// inTrash reports whether the cache pool's trash holds an image of that name, asked on
// ctx, which a cleanup gives as one t.Context() no longer is.
func inTrash(ctx context.Context, t *testing.T, cfg config.CephConfig, name string) bool {
	t.Helper()

	out, err := exec.CommandContext(ctx, "rbd",
		cephArgs(cfg, "--format", "json", "trash", "ls", cfg.CachePool)...).Output()
	if err != nil {
		t.Fatalf("list the cache pool's trash: %v", err)
	}

	var entries []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &entries); err != nil {
		t.Fatalf("the trash listing: %v: %s", err, out)
	}

	return slices.ContainsFunc(entries, func(e struct {
		Name string `json:"name"`
	}) bool {
		return e.Name == name
	})
}
