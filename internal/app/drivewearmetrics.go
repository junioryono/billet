package app

import (
	"context"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/drivewear"
	"github.com/junioryono/billet/internal/metrics"
)

// The node's drive families (#707).
const (
	familyDriveWear     = "billet_node_drive_wear_ratio"
	familyDriveWritten  = "billet_node_drive_written_bytes"
	familyDriveWarning  = "billet_node_drive_critical_warning"
	familyDriveReadable = "billet_node_drive_readable"
)

var driveWearFamilies = []metrics.Family{
	{Name: familyDriveWear, Labels: []string{"drive"},
		Help: "How much of its rated endurance each NVMe drive of this host says it has used, as a fraction " +
			"(its health log's percentage used over 100, which may pass 1). Absent for a drive that cannot be read."},
	{Name: familyDriveWritten, Labels: []string{"drive"},
		Help: "The bytes the host has written to each NVMe drive of this host, from its health log. Absent for a " +
			"drive that cannot be read."},
	{Name: familyDriveWarning, Labels: []string{"drive"},
		Help: "Each NVMe drive's critical warning bits from its health log, 0 for none. Absent for a drive that " +
			"cannot be read."},
	{Name: familyDriveReadable, Labels: []string{"drive"},
		Help: "1 for each NVMe drive of this host whose health log smartctl read whole, 0 for one it could not."},
}

// driveWearTTL is how long a reading of the drives answers a scrape: a drive's wear
// moves over days, and each reading runs smartctl once a drive.
const driveWearTTL = time.Minute

// DriveWearMetrics is the host's NVMe drives' wear as gauges (#707), read through
// smartctl at most once a driveWearTTL. A host with no NVMe controller reports none;
// one whose controllers cannot be listed reports no family, so a scrape never shows
// a host without drives it could not see.
func (n *Node) DriveWearMetrics() MetricsSource {
	return MetricsSource{
		name:     "drivewear",
		families: driveWearFamilies,
		read: driveWearSnapshot(func(ctx context.Context) ([]drivewear.Drive, error) {
			return drivewear.Read(ctx, drivewear.Exec)
		}, time.Now),
	}
}

// driveWearSnapshot reads the drives through read, keeping a reading for
// driveWearTTL by now's clock.
func driveWearSnapshot(
	read func(context.Context) ([]drivewear.Drive, error), now func() time.Time,
) func(context.Context) (metrics.Snapshot, error) {
	var (
		mu     sync.Mutex
		at     time.Time
		drives []drivewear.Drive
		held   bool
	)

	return func(ctx context.Context) (metrics.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()

		if !held || now().Sub(at) >= driveWearTTL {
			fresh, err := read(ctx)
			if err != nil {
				return nil, err
			}

			drives, at, held = fresh, now(), true
		}

		snap := metrics.Snapshot{}
		labelled := map[string]bool{}

		for i := range drives {
			d := &drives[i]

			// A DRIVE THE KERNEL DID NOT NAME has nothing to be labelled by, and one
			// named twice (two paths to one drive) is reported once.
			if d.ID == "" || labelled[d.ID] {
				continue
			}

			labelled[d.ID] = true

			label := []string{d.ID}

			if d.Err != nil {
				snap[familyDriveReadable] = append(snap[familyDriveReadable], metrics.Sample{Labels: label, Value: 0})

				continue
			}

			snap[familyDriveReadable] = append(snap[familyDriveReadable], metrics.Sample{Labels: label, Value: 1})
			snap[familyDriveWear] = append(snap[familyDriveWear],
				metrics.Sample{Labels: label, Value: float64(d.PercentageUsed) / 100})
			snap[familyDriveWritten] = append(snap[familyDriveWritten],
				metrics.Sample{Labels: label, Value: d.WrittenBytes})
			snap[familyDriveWarning] = append(snap[familyDriveWarning],
				metrics.Sample{Labels: label, Value: float64(d.CriticalWarning)})
		}

		return snap, nil
	}
}
