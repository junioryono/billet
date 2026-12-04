package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/drivewear"
	"github.com/junioryono/billet/internal/metrics"
)

// snapshotValues is a snapshot as family{label} = value, failing the test on a sample
// whose label count is not its family's or on a family and label reported twice.
func snapshotValues(t *testing.T, snap metrics.Snapshot) map[string]float64 {
	t.Helper()

	labels := map[string]int{}
	for _, f := range driveWearFamilies {
		labels[f.Name] = len(f.Labels)
	}

	values := map[string]float64{}

	for family, samples := range snap {
		for _, s := range samples {
			if len(s.Labels) != labels[family] {
				t.Fatalf("%s %v has %d labels, its family %d", family, s.Labels, len(s.Labels), labels[family])
			}

			key := family + "{" + s.Labels[0] + "}"
			if _, twice := values[key]; twice {
				t.Fatalf("%s is reported twice", key)
			}

			values[key] = s.Value
		}
	}

	return values
}

func sameValues(t *testing.T, got, want map[string]float64) {
	t.Helper()

	for key, v := range want {
		if g, ok := got[key]; !ok || g != v {
			t.Errorf("%s = %v (reported %v), want %v", key, g, ok, v)
		}
	}

	for key, v := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("%s = %v is reported, and wanted absent", key, v)
		}
	}
}

func fixedDrives(drives []drivewear.Drive) func(context.Context) ([]drivewear.Drive, error) {
	return func(context.Context) ([]drivewear.Drive, error) { return drives, nil }
}

// THE GAUGES ARE EACH DRIVE'S OWN HEALTH LOG: its wear as a fraction, what it wrote
// and its warning; a drive that could not be read is said unreadable and given no
// value, by its kernel name when even its identity could not be read.
func TestTheDriveGaugesAreEachDrivesHealthLog(t *testing.T) {
	t.Parallel()

	snap, err := driveWearSnapshot(fixedDrives([]drivewear.Drive{
		{Controller: "nvme0", ID: "Samsung_SSD_990_PRO_4TB_A", PercentageUsed: 44, WrittenBytes: 8.1e14},
		{Controller: "nvme1", ID: "Samsung_SSD_990_PRO_4TB_B", PercentageUsed: 112, WrittenBytes: 1e15,
			CriticalWarning: 4},
		{Controller: "nvme2", ID: "Samsung_SSD_990_PRO_4TB_C", Err: errors.New("smartctl could not use nvme2")},
		{Controller: "nvme9", Err: errors.New("no identity")},
	}), time.Now)(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	sameValues(t, snapshotValues(t, snap), map[string]float64{
		familyDriveReadable + "{Samsung_SSD_990_PRO_4TB_A}": 1,
		familyDriveWear + "{Samsung_SSD_990_PRO_4TB_A}":     0.44,
		familyDriveWritten + "{Samsung_SSD_990_PRO_4TB_A}":  8.1e14,
		familyDriveWarning + "{Samsung_SSD_990_PRO_4TB_A}":  0,
		familyDriveReadable + "{Samsung_SSD_990_PRO_4TB_B}": 1,
		familyDriveWear + "{Samsung_SSD_990_PRO_4TB_B}":     1.12,
		familyDriveWritten + "{Samsung_SSD_990_PRO_4TB_B}":  1e15,
		familyDriveWarning + "{Samsung_SSD_990_PRO_4TB_B}":  4,
		familyDriveReadable + "{Samsung_SSD_990_PRO_4TB_C}": 0,
		familyDriveReadable + "{nvme9}":                     0,
	})
}

// A DRIVE TWO CONTROLLERS REACH IS ONE DRIVE, read if either path read it, at its
// worst and with every warning either saw, whichever path the kernel lists first.
func TestADriveTwoPathsReachIsOneDrive(t *testing.T) {
	t.Parallel()

	unread := drivewear.Drive{Controller: "nvme0", ID: "D", Err: errors.New("smartctl could not use nvme0")}
	failing := drivewear.Drive{Controller: "nvme1", ID: "D", PercentageUsed: 30, WrittenBytes: 5, CriticalWarning: 8}
	worn := drivewear.Drive{Controller: "nvme2", ID: "D", PercentageUsed: 50, WrittenBytes: 7, CriticalWarning: 1}

	want := map[string]float64{
		familyDriveReadable + "{D}": 1, familyDriveWear + "{D}": 0.5, familyDriveWritten + "{D}": 7,
		familyDriveWarning + "{D}": 9,
	}

	for _, order := range [][]drivewear.Drive{{unread, failing, worn}, {worn, failing, unread}, {failing, unread, worn}} {
		snap, err := driveWearSnapshot(fixedDrives(order), time.Now)(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		sameValues(t, snapshotValues(t, snap), want)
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

	if snap, err := driveWearSnapshot(fixedDrives(nil), time.Now)(t.Context()); err != nil || len(snap) != 0 {
		t.Errorf("a host with no NVMe drive answered %v, %v", snap, err)
	}
}

// A READING ANSWERS SCRAPES FOR A MINUTE, so smartctl runs at most once a minute; a
// reading that failed, or that the scrape's deadline cut short, is asked again at the
// next scrape, never kept.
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

	cut, cancel := context.WithCancel(t.Context())
	cancel()

	if snap, err := read(cut); err == nil {
		t.Fatalf("a reading past the scrape's deadline answered %v", snap)
	}

	for range 3 {
		if snap, err := read(t.Context()); err != nil || snap[familyDriveWear][0].Value != 0.03 {
			t.Fatalf("read %v, %v", snap, err)
		}
	}

	clock = clock.Add(time.Minute)

	if snap, err := read(t.Context()); err != nil || snap[familyDriveWear][0].Value != 0.04 || reads != 4 {
		t.Fatalf("after a minute read %v, %v with %d readings", snap, err, reads)
	}
}
