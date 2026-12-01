package fleetops

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestreport"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/usage"
)

// The reference deployment's week, as a copy of its ledger held it on 2026-12-01:
// 16,288 jobs started in the seven days, the 7,780 of the last three still holding
// their series and their VM's report (server.job_detail_retention's 72 hours), and
// those reports holding 190 samples at the median, 765 at p90, 1,956 at p99 and
// 2,580 at most, a process sample of up to twenty names every two.
const (
	referenceWeekJobs   = 16_288
	referenceDetailJobs = 7_780
)

// referenceSampleClasses is how many samples a report holds, by share of the
// reports, from the copy's distribution: each class at the top of its band, so the
// week written is heavier than the one measured and never lighter.
var referenceSampleClasses = []struct {
	samples int
	share   float64
}{{190, 0.5}, {400, 0.25}, {765, 0.15}, {1956, 0.09}, {2580, 0.01}}

// rightsizeGuard is how long `billet jobs rightsize --since 7d` may take over the
// reference week before the test calls it broken (#1016). It is a failure guard,
// not the bound the record states: on the shared Linux test host (2026-12-01) this
// week took 11.7 s and, with each report decoded whole again, 5 m 33 s, and the guard
// sits between them with room on both sides, so load cannot fail a correct run and a
// reader that went back to decoding whole reports cannot pass. A race build reads an
// eighth of the week, which took 25.8 s there under the race detector.
func rightsizeGuard() (scale int, guard time.Duration) {
	if raceBuild {
		return 8, 120 * time.Second
	}

	return 1, 60 * time.Second
}

// referenceGuestReport is one guest report of samples samples, built as the node
// builds one: batches of ten samples and five process samples of twenty names, merged
// and encoded within the ledger's bound.
func referenceGuestReport(t *testing.T, rng *rand.Rand, samples int) []byte {
	t.Helper()

	const total = 8 << 30

	var batches []guestreport.Batch

	var busy, cpu, disk, net int64

	at := int64(1_764_000_000_000)
	for k := range samples {
		if k%10 == 0 {
			batches = append(batches, guestreport.Batch{Seq: uint64(len(batches) + 1), AgentVersion: "0.15.1",
				TicksPerSecond: 100, AgentCPUTicks: int64(len(batches)+1) * 4})
		}
		b := &batches[len(batches)-1]
		at += 1000
		cpu += 200
		busy += rng.Int64N(200)
		disk += rng.Int64N(1 << 20)
		net += rng.Int64N(1 << 16)
		used := 1<<30 + rng.Int64N(2<<30)
		b.Samples = append(b.Samples, guestreport.Sample{AtMillis: at, CPUBusyTicks: busy, CPUTotalTicks: cpu,
			MemUsedBytes: used, MemAvailableBytes: total - used, MemCachedBytes: rng.Int64N(1 << 30),
			DiskReadBytes: disk, DiskWriteBytes: disk / 2, NetRxBytes: net, NetTxBytes: net / 3})
		if k%2 == 1 {
			var rows []guestreport.ProcessRow
			// Twenty names a sample, as the agent keeps, each holding much the same
			// memory from one sample to the next, which is what lets a real report of
			// 2,580 samples fit the ledger's bound unhalved.
			for i := range 20 {
				rows = append(rows, guestreport.ProcessRow{Name: fmt.Sprintf("proc-%02d", i),
					ProcessUsage: guestreport.ProcessUsage{Procs: 1, CPUTicks: rng.Int64N(40),
						RSSBytes: int64(i+1) << 24, ReadBytes: rng.Int64N(4) << 12}})
			}
			kept, other, err := guestreport.Fold(rows)
			if err != nil {
				t.Fatalf("fold: %v", err)
			}
			b.Processes = append(b.Processes, guestreport.ProcessSample{AtMillis: at, Rows: kept, Other: other})
		}
	}
	merged, err := guestreport.Merge(batches)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	kept, data, err := guestreport.Downsample(merged, alloc.MaxGuestReportBytes)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// A class halved to fit is a lighter week than the one measured.
	if len(kept.Samples) != samples {
		t.Fatalf("a report of %d samples kept %d of them", samples, len(kept.Samples))
	}

	return data
}

// writeReferenceWeek writes the reference week, scaled down by scale, ending at now,
// on the tier the jobs config names: a few dozen jobs, each run a usage report and,
// in the newest three days, a series covering it and a whole report from its VM. It
// returns how many runs hold their detail.
func writeReferenceWeek(t *testing.T, db *state.DB, now time.Time, scale int) int {
	t.Helper()

	rng := rand.New(rand.NewPCG(10, 16))
	weekJobs, detailJobs := referenceWeekJobs/scale, referenceDetailJobs/scale
	var reports [][]byte
	var weights []float64
	for _, c := range referenceSampleClasses {
		reports = append(reports, referenceGuestReport(t, rng, c.samples))
		weights = append(weights, c.share)
	}
	encoded := make([]string, len(reports))
	for i, r := range reports {
		encoded[i] = base64.StdEncoding.EncodeToString(r)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for i := range weekJobs {
			// The newest first, evenly over six and a half days, so the oldest is still
			// in a week's window when the command reads it however long this takes.
			started := now.Add(-time.Duration(i+1) * (156 * time.Hour / time.Duration(weekJobs+1)))
			ran := time.Duration(2+rng.IntN(15)) * time.Minute
			lease := fmt.Sprintf("lease-%05d", i)
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, node, repo, workflow_ref, job_name, github_run_id, run_attempt, result, result_at,
				 queued_at, started_at, vcpu, memory)
				VALUES (?, 'billet-2vcpu', 'n', 'acme/api', 'acme/api/.github/workflows/ci.yml@refs/heads/main', ?,
				        ?, 1, 'succeeded', ?, ?, ?, 2, ?)`,
				lease, fmt.Sprintf("job-%02d", i%60), i+1, fixedStamp(started.Add(ran)), fixedStamp(started),
				fixedStamp(started), int64(8*config.GiB)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_usage
				(lease_id, node, recorded_at, source, unmeasured, samples, interval_ms, window_ms, cpu_user_us,
				 cpu_system_us, guest_cpu_us, vmm_cpu_us, memory_peak_bytes, oom_kills, disk_read_bytes,
				 disk_write_bytes, net_rx_bytes, net_tx_bytes, net_rx_packets, net_tx_packets, cpu_some_us,
				 cpu_full_us, memory_some_us, memory_full_us, io_some_us, io_full_us, energy_active_uj,
				 energy_idle_uj, energy_source)
				VALUES (?, 'n', ?, 'host', '', 10, 1000, ?, 1, 0, 1, 0, ?, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, '')`,
				lease, fixedStamp(started), ran.Milliseconds(), int64(3*config.GiB)); err != nil {
				return err
			}
			if i >= detailJobs {
				continue
			}
			series := base64.StdEncoding.EncodeToString(fixedSeries(t, started, ran, 1, 0.2+rng.Float64()/2, nil, 2))
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_series (lease_id, codec, series) VALUES (?, ?, ?)`,
				lease, usage.SeriesCodecGaps, series); err != nil {
				return err
			}
			class := pickClass(rng, weights)
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_guest_reports
				(lease_id, node, recorded_at, agent_version, agent_schema, codec, data, accepted, refused,
				 dropped_bytes, hello, final_seen, node_restarted)
				VALUES (?, 'n', 't', '0.15.1', 1, ?, ?, ?, 0, 0, 1, 1, 0)`, lease, alloc.GuestReportCodec,
				encoded[class], (referenceSampleClasses[class].samples+9)/10); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the reference week: %v", err)
	}

	return detailJobs
}

func pickClass(rng *rand.Rand, weights []float64) int {
	x := rng.Float64()
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}

	return len(weights) - 1
}

// A WEEK OF THE REFERENCE DEPLOYMENT'S JOBS IS RECOMMENDED FOR WITHIN ITS GUARD,
// through the command, beside a control plane that holds the ledger, so every read
// transaction re-verifies the schema as it does on the controller (#1016). Every run
// that kept its detail is measured, so the guard is over the whole week's work and
// not over a report that read nothing.
func TestRightsizeReadsTheReferenceWeekWithinItsGuard(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a week of jobs")
	}

	scale, guard := rightsizeGuard()
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	seedLedger(t, stateDir)

	// The control plane: it holds the directory lock for the whole run.
	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := time.Now()
	detail := writeReferenceWeek(t, db, now, scale)

	var stdout, stderr bytes.Buffer
	env := cli.Env{Stdout: &stdout, Stderr: &stderr, Getenv: func(string) string { return "" }}
	start := time.Now()
	err = Jobs(t.Context(), env, []string{"rightsize", "--config", cfg, "--since", "7d", "--json"})
	took := time.Since(start)
	if err != nil {
		t.Fatalf("rightsize over the reference week: %v\n%s", err, stderr.String())
	}

	var report struct {
		Jobs []struct {
			Runs      int `json:"runs"`
			GuestRuns int `json:"guest_reported_runs"`
			NoSeries  int `json:"runs_no_series"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("the report is not JSON: %v", err)
	}
	measured, guest, noSeries := 0, 0, 0
	for _, j := range report.Jobs {
		measured += j.Runs
		guest += j.GuestRuns
		noSeries += j.NoSeries
	}
	if measured != detail || guest != detail || noSeries != referenceWeekJobs/scale-detail {
		t.Errorf("measured %d runs with %d VM reports and %d with no series kept, want every one of the %d that "+
			"kept its detail and the other %d", measured, guest, noSeries, detail, referenceWeekJobs/scale-detail)
	}
	t.Logf("rightsize read %d runs' detail of %d jobs in %s (guard %s)", detail, referenceWeekJobs/scale,
		took.Round(time.Millisecond), guard)
	if took > guard {
		t.Errorf("rightsize took %s over the reference week, past its %s guard", took.Round(time.Millisecond), guard)
	}
}

// RIGHTSIZE READS A WINDOW'S DETAIL IN PAGES AND A REPORT'S HEAD, never a run at a
// time and never a whole report: the calls that would read one run's series or VM
// report in a transaction of its own, or decode a report whole, are not in it, and the
// page reader and the head judge are (#1016).
func TestRightsizeReadsInPagesAndReadsTheHead(t *testing.T) {
	t.Parallel()

	f, err := parser.ParseFile(token.NewFileSet(), "jobrightsize.go", nil, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	var called []string
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				called = append(called, sel.Sel.Name)
			}
		}

		return true
	})

	for _, want := range []string{"JobDetails", "JudgeGuestHead"} {
		if !slices.Contains(called, want) {
			t.Errorf("jobrightsize.go does not call %s", want)
		}
	}
	for _, banned := range []string{"LeaseUsageSeries", "LeaseGuestReport", "JudgeGuest", "ReadGuest", "Decode"} {
		if slices.Contains(called, banned) {
			t.Errorf("jobrightsize.go calls %s, which reads a run at a time or a report whole", banned)
		}
	}
}
