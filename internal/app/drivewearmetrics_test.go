package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/drivewear"
)

// THE GAUGES ARE EACH DRIVE'S OWN HEALTH LOG: its wear as a fraction, what it wrote
// and its warning, every sample naming a family the source declares with that
// family's label count; a drive that could not be read is said unreadable and given
// no value, and one the kernel did not name is left out.
func TestTheDriveGaugesAreEachDrivesHealthLog(t *testing.T) {
	t.Parallel()

	drives := []drivewear.Drive{
		{ID: "Samsung_SSD_990_PRO_4TB_A", PercentageUsed: 44, WrittenBytes: 8.1e14, CriticalWarning: 0},
		{ID: "Samsung_SSD_990_PRO_4TB_B", PercentageUsed: 112, WrittenBytes: 1e15, CriticalWarning: 4},
		{ID: "Samsung_SSD_990_PRO_4TB_C", Err: errors.New("smartctl could not use nvme2")},
		{ID: "Samsung_SSD_990_PRO_4TB_A", PercentageUsed: 1},
		{Controller: "nvme9", Err: errors.New("no identity")},
	}

	snap, err := driveWearSnapshot(func(context.Context) ([]drivewear.Drive, error) { return drives, nil },
		time.Now)(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]map[string]float64{
		familyDriveWear:     {"Samsung_SSD_990_PRO_4TB_A": 0.44, "Samsung_SSD_990_PRO_4TB_B": 1.12},
		familyDriveWritten:  {"Samsung_SSD_990_PRO_4TB_A": 8.1e14, "Samsung_SSD_990_PRO_4TB_B": 1e15},
		familyDriveWarning:  {"Samsung_SSD_990_PRO_4TB_A": 0, "Samsung_SSD_990_PRO_4TB_B": 4},
		familyDriveReadable: {"Samsung_SSD_990_PRO_4TB_A": 1, "Samsung_SSD_990_PRO_4TB_B": 1, "Samsung_SSD_990_PRO_4TB_C": 0},
	}

	labels := map[string]int{}
	for _, f := range driveWearFamilies {
		labels[f.Name] = len(f.Labels)
	}

	for family, samples := range snap {
		if len(samples) != len(want[family]) {
			t.Errorf("%s has %d samples, want %d: %v", family, len(samples), len(want[family]), samples)
		}

		for _, s := range samples {
			if len(s.Labels) != labels[family] {
				t.Errorf("%s %v has %d labels, its family %d", family, s.Labels, len(s.Labels), labels[family])
			}

			if got, ok := want[family][s.Labels[0]]; !ok || got != s.Value {
				t.Errorf("%s{%s} = %v, want %v", family, s.Labels[0], s.Value, got)
			}
		}
	}

	if len(snap) != len(want) {
		t.Errorf("the snapshot has families %v", snap)
	}
}

// A HOST WHOSE DRIVES CANNOT BE LISTED IS NO SNAPSHOT, never one with no drives; a
// host with none is an empty one.
func TestDrivesThatCannotBeListedReportNothing(t *testing.T) {
	t.Parallel()

	if snap, err := driveWearSnapshot(func(context.Context) ([]drivewear.Drive, error) {
		return nil, errors.New("listing failed")
	}, time.Now)(t.Context()); err == nil || snap != nil {
		t.Errorf("a listing that failed answered %v, %v", snap, err)
	}

	if snap, err := driveWearSnapshot(func(context.Context) ([]drivewear.Drive, error) {
		return nil, nil
	}, time.Now)(t.Context()); err != nil || len(snap) != 0 {
		t.Errorf("a host with no NVMe drive answered %v, %v", snap, err)
	}
}

// A READING ANSWERS SCRAPES FOR A MINUTE, so smartctl runs at most once a minute,
// and a reading that failed is asked again at the next scrape.
func TestAReadingAnswersScrapesForAMinute(t *testing.T) {
	t.Parallel()

	clock := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	reads := 0
	fail := true

	read := driveWearSnapshot(func(context.Context) ([]drivewear.Drive, error) {
		reads++

		if fail {
			return nil, errors.New("listing failed")
		}

		return []drivewear.Drive{{ID: "D", PercentageUsed: reads}}, nil
	}, func() time.Time { return clock })

	if _, err := read(t.Context()); err == nil {
		t.Fatal("a failed reading answered")
	}

	fail = false

	for range 3 {
		if snap, err := read(t.Context()); err != nil || snap[familyDriveWear][0].Value != 0.02 {
			t.Fatalf("read %v, %v", snap, err)
		}
	}

	clock = clock.Add(time.Minute)

	if snap, err := read(t.Context()); err != nil || snap[familyDriveWear][0].Value != 0.03 || reads != 3 {
		t.Fatalf("after a minute read %v, %v with %d readings", snap, err, reads)
	}
}
