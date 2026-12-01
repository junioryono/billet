package alloc

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// detailRow is one job of a detail fixture: when it started, and which of its two
// detail rows it has.
type detailRow struct {
	lease          string
	started        time.Time
	series, guest  bool
	notBase64Guest bool
}

func writeDetailRows(t *testing.T, a *Allocator, rows []detailRow) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, r := range rows {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history (lease_id, tier, queued_at, started_at)
				VALUES ($1, 'small', 't', $2)`, r.lease, ts(r.started)); err != nil {
				return err
			}
			if r.series {
				if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_series (lease_id, codec, series)
					VALUES ($1, 3, $2)`, r.lease, base64.StdEncoding.EncodeToString([]byte("series of "+r.lease))); err != nil {
					return err
				}
			}
			if r.guest {
				data := base64.StdEncoding.EncodeToString([]byte("report of " + r.lease))
				if r.notBase64Guest {
					data = "not base64!"
				}
				if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_guest_reports
					(lease_id, node, recorded_at, agent_version, agent_schema, codec, data, accepted, refused,
					 dropped_bytes, hello, final_seen, node_restarted, first_received_at, last_received_at)
					VALUES ($1, 'epyc-1', 'r', 'billet-agent/0.1.0', 2, 1, $2, 5, 1, 7, 1, 1, 0, $3, $4)`,
					r.lease, data, ts(r.started), ts(r.started.Add(time.Minute))); err != nil {
					return err
				}
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the detail rows: %v", err)
	}
}

// THE WINDOW'S DETAIL IS VISITED ONCE PER JOB, NEWEST FIRST, PAGE AFTER PAGE: a page
// boundary that falls inside a run of jobs sharing one start loses none of them and
// repeats none, a job with neither row is not visited, and the window is closed at
// its start and open at its end, as JobFacts reads it.
func TestJobDetailsVisitsTheWindowOnceAcrossPages(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)
	from, until := base.Add(-time.Hour), base.Add(time.Hour)

	var rows []detailRow
	var want []string
	// Eight jobs started at one instant, so a page of three falls inside them twice.
	for i := range 8 {
		lease := fmt.Sprintf("tie-%d", i)
		rows = append(rows, detailRow{lease: lease, started: base, series: i%2 == 0, guest: i%3 != 0})
	}
	for i := range 7 {
		lease := fmt.Sprintf("spread-%d", i)
		rows = append(rows, detailRow{lease: lease, started: base.Add(-time.Duration(i+1) * time.Minute), series: true,
			guest: i%2 == 1})
	}
	rows = append(rows,
		detailRow{lease: "neither", started: base.Add(-30 * time.Second)},
		detailRow{lease: "at-the-start", started: from, series: true},
		detailRow{lease: "at-the-end", started: until, series: true, guest: true},
		detailRow{lease: "before", started: from.Add(-time.Nanosecond), series: true, guest: true},
	)
	writeDetailRows(t, a, rows)

	// Newest start first, ties by lease descending; tie-3 has neither row.
	want = []string{"tie-7", "tie-6", "tie-5", "tie-4", "tie-2", "tie-1", "tie-0"}
	for i := range 7 {
		want = append(want, fmt.Sprintf("spread-%d", i))
	}
	want = append(want, "at-the-start")

	for _, page := range []int{1, 3, 8, 100} {
		var got []string
		if err := a.jobDetails(t.Context(), from, until, page, func(d *JobDetail) error {
			got = append(got, d.LeaseID)
			r := rows[slices.IndexFunc(rows, func(r detailRow) bool { return r.lease == d.LeaseID })]
			if (d.Series != nil) != r.series || (d.Guest != nil) != r.guest {
				t.Errorf("page %d: %s read series %t and guest %t, want %t and %t", page, d.LeaseID, d.Series != nil,
					d.Guest != nil, r.series, r.guest)
			}
			if d.Series != nil && (d.Series.Codec != 3 || string(d.Series.Data) != "series of "+d.LeaseID) {
				t.Errorf("page %d: %s's series read back %d %q", page, d.LeaseID, d.Series.Codec, d.Series.Data)
			}
			if d.Guest != nil {
				g := d.Guest
				if !bytes.Equal(g.Data, []byte("report of "+d.LeaseID)) || g.Node != "epyc-1" || g.RecordedAt != "r" ||
					g.AgentVersion != "billet-agent/0.1.0" || g.Schema != 2 || g.Codec != 1 || g.Accepted != 5 ||
					g.Refused != 1 || g.DroppedBytes != 7 || !g.Hello || !g.FinalSeen || g.NodeRestarted ||
					!g.FirstReceived.Equal(r.started) || !g.LastReceived.Equal(r.started.Add(time.Minute)) {
					t.Errorf("page %d: %s's guest report read back %+v", page, d.LeaseID, g)
				}
			}

			return nil
		}); err != nil {
			t.Fatalf("page %d: JobDetails: %v", page, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("page %d visited\n%v\nwant\n%v", page, got, want)
		}
	}

	// The exported reader is the same walk at its own page size.
	var got []string
	if err := a.JobDetails(t.Context(), from, until, func(d *JobDetail) error {
		got = append(got, d.LeaseID)

		return nil
	}); err != nil || !slices.Equal(got, want) {
		t.Errorf("JobDetails visited %v (%v), want %v", got, err, want)
	}
}

// A ROW THE LEDGER CANNOT READ BACK STOPS THE WALK AND NAMES ITS LEASE, never a job
// read as having no report; and a visitor's error stops it where it was returned.
func TestJobDetailsStopsOnARowItCannotReadAndOnTheVisitorsError(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: "good", started: base, series: true},
		{lease: "broken", started: base.Add(-time.Minute), guest: true, notBase64Guest: true},
		{lease: "never", started: base.Add(-2 * time.Minute), series: true},
	})

	var visited []string
	err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
		visited = append(visited, d.LeaseID)

		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "guest report of lease broken is not base64") {
		t.Errorf("JobDetails = %v, want the broken row named", err)
	}
	if !slices.Equal(visited, []string{"good"}) {
		t.Errorf("visited %v before the broken row, want good alone", visited)
	}

	stop := errors.New("enough")
	visited = nil
	err = a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
		visited = append(visited, d.LeaseID)

		return stop
	})
	if !errors.Is(err, stop) || !slices.Equal(visited, []string{"good"}) {
		t.Errorf("JobDetails = %v after %v, want the visitor's error after good alone", err, visited)
	}
}
