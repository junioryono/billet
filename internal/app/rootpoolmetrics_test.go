package app

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/thinpool"
)

type fixedStatus struct {
	status thinpool.Status
	err    error
}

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
