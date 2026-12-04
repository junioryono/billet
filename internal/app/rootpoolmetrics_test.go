package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/thinpool"
)

// THE FALLBACK GAUGES ARE THE RECORD: how many root disks were made in the store since
// the pool last took one, by the last reason, and since when; none while the pool takes
// every launch, and no snapshot for a record that cannot be read.
func TestTheRootDiskFallbackGaugesAreItsRecord(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if snap, err := rootDiskFallbackSnapshot(dir); err != nil || len(snap) != 0 {
		t.Fatalf("no record answered %v, %v", snap, err)
	}

	since := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	record := `{"reason":"full","since":"2026-12-04T06:00:00Z","last":"2026-12-04T06:05:00Z","count":3}`

	if err := os.WriteFile(filepath.Join(dir, "root-pool-fallback.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	snap, err := rootDiskFallbackSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}

	labels := map[string]int{}
	for _, f := range rootDiskFallbackFamilies {
		labels[f.Name] = len(f.Labels)
	}

	for family, samples := range snap {
		for _, s := range samples {
			if len(s.Labels) != labels[family] {
				t.Errorf("%s %v has %d labels, its family %d", family, s.Labels, len(s.Labels), labels[family])
			}
		}
	}

	if got := snap[familyRootDiskFallbacks]; len(got) != 1 || got[0].Labels[0] != "full" || got[0].Value != 3 {
		t.Errorf("the fallbacks are %v", got)
	}

	if got := snap[familyRootDiskFallbackSince]; len(got) != 1 || got[0].Value != float64(since.Unix()) {
		t.Errorf("the fallbacks' start is %v", got)
	}

	if err := os.WriteFile(filepath.Join(dir, "root-pool-fallback.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if snap, err := rootDiskFallbackSnapshot(dir); err == nil || snap != nil {
		t.Errorf("a record that is not one answered %v, %v", snap, err)
	}
}

type fixedStatus struct {
	status thinpool.Status
	err    error
	// inactive is a pool of the name not active; activeErr one over other devices; held
	// a pool a recorded volume proves, holdsErr one whose proof cannot be read.
	inactive  bool
	activeErr error
	held      bool
	holdsErr  error
}

func (f fixedStatus) HoldsARecordedVolume(context.Context) (bool, error) { return f.held, f.holdsErr }

func (f fixedStatus) Active(context.Context) (bool, error) { return !f.inactive, f.activeErr }

func (f fixedStatus) Observe(context.Context) (thinpool.Status, error) { return f.status, f.err }

// THE GAUGES ARE THE POOL'S OWN STATUS: its fill by part and each state, every sample
// naming a family the source declares with that family's label count.
func TestTheRootPoolGaugesAreThePoolsStatus(t *testing.T) {
	t.Parallel()

	status, err := thinpool.ParseStatus("0 2097152 thin-pool 1 1024/4096 12288/16384 - out_of_data_space " +
		"discard_passdown error_if_no_space - 1024")
	if err != nil {
		t.Fatal(err)
	}

	snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{status: status}, true, nil
	})(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]map[string]float64{
		familyRootPoolFill:  {"data": 0.75, "metadata": 0.25},
		familyRootPoolState: {"out_of_space": 1, "read_only": 0, "needs_check": 0, "failed": 0},
	}

	labels := map[string]int{}
	for _, f := range rootPoolFamilies {
		labels[f.Name] = len(f.Labels)
	}

	for family, samples := range snap {
		for _, s := range samples {
			if len(s.Labels) != labels[family] {
				t.Errorf("%s %v has %d labels, its family %d", family, s.Labels, len(s.Labels), labels[family])
			}

			if got, ok := want[family][s.Labels[0]]; !ok || got != s.Value {
				t.Errorf("%s{%s} = %v, want %v", family, s.Labels[0], s.Value, got)
			}
		}
	}

	if len(snap[familyRootPoolFill]) != 2 || len(snap[familyRootPoolState]) != 4 {
		t.Errorf("the snapshot is %v", snap)
	}
}

// NO POOL REPORTS NOTHING, AND A STATUS THAT CANNOT BE READ IS NO SNAPSHOT: could
// not tell is never an empty pool.
func TestARootPoolThatCannotBeReadReportsNothing(t *testing.T) {
	t.Parallel()

	if snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) { return nil, false, nil })(t.Context()); err != nil ||
		len(snap) != 0 {
		t.Errorf("a node with no pool reported %v, %v", snap, err)
	}

	if snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{err: errors.New("dmsetup: timed out")}, true, nil
	})(t.Context()); err == nil || snap != nil {
		t.Errorf("an unreadable pool reported %v, %v", snap, err)
	}

	// A POOL OF ITS NAME OVER OTHER DEVICES IS NOT THIS NODE'S (#707): a node that
	// started without its pool reports none of another's counters, and one not active
	// reports nothing.
	status, err := thinpool.ParseStatus("0 2097152 thin-pool 1 10/4096 10/16384 - rw discard_passdown " +
		"error_if_no_space - 1024")
	if err != nil {
		t.Fatal(err)
	}

	if snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{status: status, activeErr: fmt.Errorf("thinpool: billet-roots is over 259:3, not 259:1: %w",
			thinpool.ErrOtherDevices)}, true, nil
	})(t.Context()); err == nil || snap != nil {
		t.Errorf("a pool over other devices reported %v, %v", snap, err)
	}

	// ONE WHOSE DEVICES CANNOT BE READ IS STILL READ once a recorded volume proves it,
	// its failure the state to see; one nothing proves, healthy or not, reports nothing.
	failed, err := thinpool.ParseStatus("0 1 thin-pool Fail")
	if err != nil {
		t.Fatal(err)
	}

	unreadable := errors.New("thinpool: read the device number: no such file")

	snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{status: failed, activeErr: unreadable, held: true}, true, nil
	})(t.Context())
	if err != nil || len(snap[familyRootPoolState]) != 4 {
		t.Errorf("a failed pool whose links are gone reported %v, %v", snap, err)
	}

	for name, unproved := range map[string]fixedStatus{
		"healthy, no recorded volume proves it": {status: status, activeErr: unreadable},
		"failed, no recorded volume proves it":  {status: failed, activeErr: unreadable},
		"healthy, its proof unreadable": {status: status, activeErr: unreadable,
			holdsErr: errors.New("thinroot: the volumes stayed locked by another process")},
	} {
		if snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
			return unproved, true, nil
		})(t.Context()); err == nil || snap != nil {
			t.Errorf("a pool %s reported %v, %v", name, snap, err)
		}
	}

	if snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{status: status, inactive: true}, true, nil
	})(t.Context()); err != nil || len(snap) != 0 {
		t.Errorf("a pool not active reported %v, %v", snap, err)
	}
}

// A FAILED POOL'S FILL IS UNKNOWN, SO IT IS ABSENT: the kernel reports no counters,
// and a fraction made from zeros would read full.
func TestAFailedRootPoolHasNoFill(t *testing.T) {
	t.Parallel()

	status, err := thinpool.ParseStatus("0 1 thin-pool Fail")
	if err != nil {
		t.Fatal(err)
	}

	snap, err := rootPoolSnapshot(func() (poolStatus, bool, error) {
		return fixedStatus{status: status}, true, nil
	})(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if fill, ok := snap[familyRootPoolFill]; ok {
		t.Errorf("a failed pool reported fill %v", fill)
	}

	failed := false
	for _, s := range snap[familyRootPoolState] {
		failed = failed || (s.Labels[0] == "failed" && s.Value == 1)
	}

	if !failed {
		t.Errorf("a failed pool did not say so: %v", snap[familyRootPoolState])
	}
}

// THE PRODUCTION PROOF READS THE NODE'S REGISTRY AND A RECORDED VOLUME'S TABLE: a pool
// holding a recorded volume is proved, one whose device is another id is not, and a
// registry that cannot be read is could not tell.
func TestARecordedVolumeProvesTheRootPool(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("billet-origin", "ubuntu-2404-x64@g1"); err != nil {
		t.Fatal(err)
	}

	volume, err := reg.Reserve("billet-0123456789abcdef0123456789abcdef", "billet-origin")
	if err != nil {
		t.Fatal(err)
	}

	pool := func(tableID uint32) recordedPool {
		run := func(_ context.Context, bin string, args ...string) ([]byte, error) {
			switch {
			case bin == "dmsetup" && args[0] == "table" && args[1] == volume.Name:
				return fmt.Appendf(nil, "0 2048 thin 252:0 %d\n", tableID), nil
			case bin == "dmsetup" && args[0] == "info":
				return []byte("252:0\n"), nil
			}

			return nil, fmt.Errorf("the fake runner does not answer %s %v", bin, args)
		}

		p, err := thinpool.New(thinpool.PoolName, "/dev/disk/by-partlabel/billet-thin-meta",
			"/dev/disk/by-partlabel/billet-thin-data", run)
		if err != nil {
			t.Fatal(err)
		}

		return recordedPool{Pool: p, dir: dir}
	}

	if held, err := pool(volume.ID).HoldsARecordedVolume(t.Context()); err != nil || !held {
		t.Errorf("the pool under a recorded volume answered %v, %v", held, err)
	}

	if held, err := pool(volume.ID + 1).HoldsARecordedVolume(t.Context()); held || err == nil {
		t.Errorf("a pool whose device is another id answered %v, %v", held, err)
	}

	unreadable := recordedPool{Pool: pool(volume.ID).Pool, dir: filepath.Join(dir, "missing")}
	if held, err := unreadable.HoldsARecordedVolume(t.Context()); held || err == nil {
		t.Errorf("a registry that cannot be read answered %v, %v", held, err)
	}
}

// THE NODE'S SOURCE READS THE POOL IT CONFIGURES with the registry under its own state
// directory, where a live recorded volume proves the pool and a discarded one alone
// does not.
func TestTheRootPoolSourceProvesThePoolByTheNodesRegistry(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("billet-origin", "ubuntu-2404-x64@g1"); err != nil {
		t.Fatal(err)
	}

	volume, err := reg.Reserve("billet-0123456789abcdef0123456789abcdef", "billet-origin")
	if err != nil {
		t.Fatal(err)
	}

	run := func(_ context.Context, bin string, args ...string) ([]byte, error) {
		switch {
		case bin == "dmsetup" && args[0] == "table" && args[1] == volume.Name:
			return fmt.Appendf(nil, "0 2048 thin 252:0 %d\n", volume.ID), nil
		case bin == "dmsetup" && args[0] == "info":
			return []byte("252:0\n"), nil
		}

		return nil, fmt.Errorf("the fake runner does not answer %s %v", bin, args)
	}

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: dir, Firecracker: &config.FirecrackerConfig{
		RootPool: &config.RootPoolConfig{Metadata: "/dev/disk/by-partlabel/billet-thin-meta",
			Data: "/dev/disk/by-partlabel/billet-thin-data", FillLimitPercent: 85},
	}}}

	pool, ok, err := configuredRootPool(cfg, run)
	if err != nil || !ok {
		t.Fatalf("the configured pool answered %v, %v", ok, err)
	}

	if held, err := pool.HoldsARecordedVolume(t.Context()); err != nil || !held {
		t.Errorf("the configured pool, under the node's own recorded volume, answered %v, %v", held, err)
	}

	// DISCARDED, IT PROVES NOTHING.
	if err := reg.MarkDiscarded(volume.Name); err != nil {
		t.Fatal(err)
	}

	if held, err := pool.HoldsARecordedVolume(t.Context()); held || err != nil {
		t.Errorf("a pool whose only recorded volume is discarded answered %v, %v", held, err)
	}

	if _, ok, err := configuredRootPool(&config.Config{Node: &config.NodeConfig{StateDir: dir,
		Firecracker: &config.FirecrackerConfig{}}}, run); ok || err != nil {
		t.Errorf("a node configuring no pool answered %v, %v", ok, err)
	}
}
