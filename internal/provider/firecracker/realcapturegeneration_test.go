package firecracker

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// A REAL CAPTURE WHOSE SNAPSHOT LOST ITS ANSWER, AND THE BUILDER'S TEARDOWN AFTER IT
// (#1267), THROUGH THE REAL JAILER AND A REAL CLUSTER.
//
// A golden build is launched and captured, and the cluster applies the generation's
// snapshot while its answer is lost (the test's disk takes the snapshot and then answers
// an error, as the store does when its `snap create` is cut short after the cluster
// applied it). The capture fails, the clone carries the snapshot, and the builder's
// Destroy removes it by the name its jail recorded before the disk goes, so the clone
// leaves the pool with no snapshot and the jail with it.
//
// It skips wherever requireRealHost does.
func TestRealFirecrackerTeardownRemovesTheGenerationACaptureLostTheAnswerOf(t *testing.T) {
	env, ok := requireRealHost(t)
	if !ok {
		return
	}
	env.disk.loseSnapshotAnswer = true

	p, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	builder := provider.InstanceName(env.lease)

	t.Cleanup(func() { destroyWithin(t, p, builder, "cleanup the builder") })

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	if _, err := p.Capture(t.Context(), builder, "selftest-lost-"+env.lease[:12], theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	res, err := resourcesOf(p.jailFor(builder))
	if err != nil || len(res.Captures) != 1 {
		t.Fatalf("the builder's jail records the capture's generations as %v (%v)", res.Captures, err)
	}

	if snaps := realSnapshots(t, env.disk, builder); len(snaps) != 1 || snaps[0] != res.Captures[0] {
		t.Fatalf("the builder's clone carries %v, want the lost snapshot %s", snaps, res.Captures[0])
	}

	if _, err := p.Destroy(t.Context(), builder); err != nil {
		t.Fatalf("Destroy the builder: %v", err)
	}

	// THE CLONE IS GONE FROM THE POOL WITH NOTHING LEFT ON IT, read from the cluster.
	out, err := exec.CommandContext(t.Context(), env.disk.bin, env.disk.args("info", env.disk.cache+"/"+builder)...).
		CombinedOutput()
	if err == nil || !strings.Contains(string(out), "No such file or directory") {
		t.Errorf("the builder's clone is still in the pool after its teardown (%v): %s", err, out)
	}
}

// realSnapshots lists the snapshots of a clone in the cache pool, by name.
func realSnapshots(t *testing.T, disk rbdDisk, name string) []string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), disk.bin, disk.args("--format", "json", "snap", "ls",
		disk.cache+"/"+name)...).Output()
	if err != nil {
		t.Fatalf("list the snapshots of %s: %v", name, err)
	}

	var snaps []struct {
		Name string `json:"name"`
	}

	if err := json.Unmarshal(out, &snaps); err != nil {
		t.Fatalf("read the snapshots of %s: %v", name, err)
	}

	names := make([]string, 0, len(snaps))
	for _, s := range snaps {
		names = append(names, s.Name)
	}

	return names
}
