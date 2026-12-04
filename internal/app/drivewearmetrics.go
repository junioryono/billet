package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
		Help: "1 for each NVMe drive of this host whose health log smartctl read whole, 0 for one it could not; " +
			"a controller whose identity could not be read is labelled by its kernel name (nvme0)."},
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

			// A READING THE SCRAPE'S DEADLINE CUT SHORT is none: its drives read as
			// unreadable for the deadline's sake, not their own, and would be kept so for
			// a minute.
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("the drives were read past the scrape's deadline: %w", err)
			}

			drives, at, held = fresh, now(), true
		}

		snap := metrics.Snapshot{}

		for _, d := range byDrive(drives) {
			label := []string{d.label}

			if !d.read {
				snap[familyDriveReadable] = append(snap[familyDriveReadable], metrics.Sample{Labels: label, Value: 0})

				continue
			}

			snap[familyDriveReadable] = append(snap[familyDriveReadable], metrics.Sample{Labels: label, Value: 1})
			snap[familyDriveWear] = append(snap[familyDriveWear], metrics.Sample{Labels: label, Value: d.wear})
			snap[familyDriveWritten] = append(snap[familyDriveWritten], metrics.Sample{Labels: label, Value: d.written})
			snap[familyDriveWarning] = append(snap[familyDriveWarning], metrics.Sample{Labels: label, Value: d.warning})
		}

		return snap, nil
	}
}

// driveSample is one drive as its gauges report it.
type driveSample struct {
	label                  string
	read                   bool
	wear, written, warning float64
}

// byDrive is the reading one sample a drive, sorted by label: a drive two controllers
// reach (two paths to one drive) is read if either read it, at the worst wear and
// with every warning bit either saw, so an unreadable path never hides a readable one
// saying it is failing; a controller whose identity could not be read is labelled by
// its own name, a bounded set, so it is still said to be unreadable.
func byDrive(drives []drivewear.Drive) []driveSample {
	samples := map[string]*driveSample{}

	for i := range drives {
		d := &drives[i]

		label := d.ID
		if label == "" {
			label = d.Controller
		}

		s, ok := samples[label]
		if !ok {
			s = &driveSample{label: label}
			samples[label] = s
		}

		if d.Err != nil {
			continue
		}

		s.read = true
		s.wear = max(s.wear, float64(d.PercentageUsed)/100)
		s.written = max(s.written, d.WrittenBytes)
		s.warning = float64(uint8(s.warning) | uint8(d.CriticalWarning))
	}

	sorted := make([]driveSample, 0, len(samples))
	for _, s := range samples {
		sorted = append(sorted, *s)
	}

	slices.SortFunc(sorted, func(a, b driveSample) int { return strings.Compare(a.label, b.label) })

	return sorted
}
