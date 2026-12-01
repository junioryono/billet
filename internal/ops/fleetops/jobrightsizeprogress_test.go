package fleetops

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// A RUN THAT TAKES A WHILE SAYS HOW FAR IT HAS READ, every interval, while it reads:
// a run that waits on a read transaction says so rather than nothing. Once stopped,
// it writes nothing more.
func TestARightsizeRunSaysHowFarItHasReadWhileItReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		p := newRightsizeProgress(time.Now())
		stop := p.report(&out)

		time.Sleep(rightsizeProgressEvery)
		synctest.Wait()
		p.enter(rightsizeListing)
		time.Sleep(rightsizeProgressEvery)
		synctest.Wait()
		p.toRead(12)
		p.enter(rightsizeReading)
		time.Sleep(rightsizeProgressEvery)
		synctest.Wait()
		for range 5 {
			p.readOne()
		}
		p.enter(rightsizeDecoding)
		time.Sleep(rightsizeProgressEvery)
		synctest.Wait()
		stop()
		said := out.String()
		time.Sleep(3 * rightsizeProgressEvery)

		want := "billet jobs rightsize: 5s in, opening the ledger\n" +
			"billet jobs rightsize: 10s in, listing the window's jobs\n" +
			"billet jobs rightsize: 15s in, reading the runs' detail from the ledger: 0 runs' detail read, of at most 12\n" +
			"billet jobs rightsize: 20s in, decoding a run's detail: 5 runs' detail read, of at most 12\n"
		if said != want {
			t.Errorf("stderr said\n%s\nwant\n%s", said, want)
		}
		if out.String() != said {
			t.Errorf("a stopped reporter went on writing: %q", strings.TrimPrefix(out.String(), said))
		}
	})
}

// heldWriter holds every write until it is released, as a stderr nobody reads does,
// and says when a write has begun.
type heldWriter struct {
	began, release chan struct{}
}

func (h *heldWriter) Write(p []byte) (int, error) {
	h.began <- struct{}{}
	<-h.release

	return len(p), nil
}

// STOPPING THE REPORTER WAITS FOR THE LINE IT IS WRITING, and no longer than
// rightsizeProgressStopWait for a write that never ends: the report, or the reason
// the run stopped, is not held behind a stderr nobody reads.
func TestStoppingTheReporterWaitsForItsLineAndNoLonger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A write that ends in half the wait: the stop returns when it does.
		w := &heldWriter{began: make(chan struct{}, 1), release: make(chan struct{})}
		stop := newRightsizeProgress(time.Now()).report(w)
		time.Sleep(rightsizeProgressEvery)
		<-w.began
		go func() {
			time.Sleep(rightsizeProgressStopWait / 2)
			close(w.release)
		}()
		start := time.Now()
		stop()
		if took := time.Since(start); took != rightsizeProgressStopWait/2 {
			t.Errorf("the stop returned %s in, want when the write ended, %s in", took, rightsizeProgressStopWait/2)
		}

		// A write that never ends: the stop returns at its bound.
		w = &heldWriter{began: make(chan struct{}, 1), release: make(chan struct{})}
		stop = newRightsizeProgress(time.Now()).report(w)
		time.Sleep(rightsizeProgressEvery)
		<-w.began
		start = time.Now()
		stop()
		if took := time.Since(start); took != rightsizeProgressStopWait {
			t.Errorf("the stop returned %s in, want at its bound, %s", took, rightsizeProgressStopWait)
		}
		close(w.release)
	})
}

// A STOP THAT CAME WHILE A LINE WAS WRITTEN IS SEEN BEFORE ANOTHER IS BEGUN, even
// with the next tick already due when the write ends. Go's select picks among ready
// cases at random, so the case is run often enough that a reporter which did not
// look for the stop first would be seen to.
func TestAStoppedReporterBeginsNoLineAfterTheOneItWasWriting(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			w := &heldWriter{began: make(chan struct{}, 2), release: make(chan struct{})}
			stop := newRightsizeProgress(time.Now()).report(w)
			time.Sleep(rightsizeProgressEvery)
			<-w.began
			// Held past the next tick, which is then due.
			time.Sleep(rightsizeProgressEvery + rightsizeProgressStopWait/4)
			go func() {
				time.Sleep(rightsizeProgressStopWait / 2)
				close(w.release)
			}()
			stop()
			time.Sleep(3 * rightsizeProgressEvery)
			synctest.Wait()
			if len(w.began) != 0 {
				t.Fatalf("the reporter began another line after it was stopped")
			}
		})
	}
}

// A RUN THAT IS INTERRUPTED SAYS SO, and how far it had read.
func TestAnInterruptedRightsizeSaysSoAndHowFarItHadRead(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	p := newRightsizeProgress(start)
	p.toRead(7980)
	p.enter(rightsizeReading)
	for range 1234 {
		p.readOne()
	}
	cause := fmt.Errorf("begin read tx: %w", context.Canceled)

	err := p.stopped(start.Add(100*time.Second), cause)
	want := "billet jobs rightsize: interrupted 1m40s in, reading the runs' detail from the ledger: 1234 runs' " +
		"detail read, of at most 7980; no report was written: begin read tx: context canceled"
	if err.Error() != want || !errors.Is(err, context.Canceled) {
		t.Errorf("stopped = %q, want %q wrapping the cause", err, want)
	}

	err = p.stopped(start.Add(100*time.Second), errors.New("disk on fire"))
	if !strings.HasPrefix(err.Error(), "billet jobs rightsize: stopped 1m40s in, reading") {
		t.Errorf("a failure that is not an interruption reads %q", err)
	}
}

// A RUN THAT CANNOT FINISH SAYS WHY AND PRINTS NO REPORT, through the command: stdout
// stays empty, because `billet migrate workflows --rightsize` reads it back, and the
// error names what stopped it and how far it had read.
func TestARightsizeThatCannotFinishSaysWhyAndPrintsNoReport(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	// On the command's clock, the newest first: the first is read whole before the
	// second, which cannot be.
	now := time.Now()
	jobs := runsOf("test", 3, 0.05, 0.10, 0.10, func(_ int, j *fixedJob) {
		j.tier, j.vcpu = "billet-2vcpu", 2
		j.startedAgo += reportNow.Sub(now)
	})
	writeFixedJobs(t, db, jobs)
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_guest_reports SET data = 'not base64!' WHERE lease_id = ?`,
			jobs[1].lease)
		return err
	}); err != nil {
		t.Fatalf("break a guest report: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}

	var stdout, stderr bytes.Buffer
	env := cli.Env{Stdout: &stdout, Stderr: &stderr, Getenv: func(string) string { return "" }}
	err = Jobs(t.Context(), env, []string{"rightsize", "--config", cfg, "--since", "7d", "--json"})
	if err == nil {
		t.Fatalf("rightsize over a row it cannot read succeeded:\n%s", stdout.String())
	}
	for _, want := range []string{
		"billet jobs rightsize: stopped ", " in, decoding a run's detail: ",
		": 1 runs' detail read, of at most 3; no report was written: ",
		"the guest report of lease " + jobs[1].lease + " is not base64",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not say %q", err, want)
		}
	}
	if stdout.Len() != 0 {
		t.Errorf("a run that could not finish printed a report:\n%s", stdout.String())
	}
}

// A ROW RIGHTSIZE DOES NOT NEED IS NEVER READ, so one the ledger cannot read back
// stops nothing: a run on another tier, and a run whose series fell short of it,
// whose VM's report is read only once its series has measured it.
func TestARowRightsizeDoesNotNeedIsNeverRead(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	seedLedger(t, stateDir)
	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	jobs := runsOf("test", 12, 0.05, 0.10, 0.10, func(i int, j *fixedJob) {
		switch i {
		case 10:
			j.tier = "t8" // the newest run is on t4: this one is on another tier
		case 11:
			j.cover = 0.5 // a series short of the run
		}
	})
	writeFixedJobs(t, db, jobs)
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_guest_reports SET data = 'not base64!'
			WHERE lease_id IN (?, ?)`, jobs[10].lease, jobs[11].lease)
		return err
	}); err != nil {
		t.Fatalf("break two guest reports: %v", err)
	}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{waitTier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	report, err := buildRightsize(t.Context(), a, rightsizeTiers, reportNow.Add(-7*24*time.Hour), reportNow,
		newRightsizeProgress(reportNow))
	if err != nil {
		t.Fatalf("a report over rows it does not need could not be built: %v", err)
	}
	if len(report.Jobs) != 1 || report.Jobs[0].Samples != 10 || report.Jobs[0].OtherTiers != 1 ||
		report.Jobs[0].Uncovered != 1 {
		t.Errorf("jobs = %+v; want 10 runs measured, 1 on another tier and 1 short of its series", report.Jobs)
	}
}
