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

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/state"
)

// A RUN THAT TAKES A WHILE SAYS HOW FAR IT HAS READ, every interval, while it reads:
// a run that waits on a read transaction says so rather than nothing. Once stopped,
// it writes nothing more.
func TestARightsizeRunSaysHowFarItHasReadWhileItReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		p := newRightsizeProgress(time.Now())
		stop := p.report(&out, rightsizeProgressEvery)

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

		want := "billet jobs rightsize: 5s in, listing the window's jobs\n" +
			"billet jobs rightsize: 10s in, reading the runs' detail from the ledger: 0 runs' detail read, of at most 12\n" +
			"billet jobs rightsize: 15s in, decoding a run's detail: 5 runs' detail read, of at most 12\n"
		if said != want {
			t.Errorf("stderr said\n%s\nwant\n%s", said, want)
		}
		if out.String() != said {
			t.Errorf("a stopped reporter went on writing: %q", strings.TrimPrefix(out.String(), said))
		}
	})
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
	jobs := runsOf("test", 3, 0.05, 0.10, 0.10, func(_ int, j *fixedJob) { j.tier = "billet-2vcpu"; j.vcpu = 2 })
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
	err = Jobs(t.Context(), env, []string{"rightsize", "--config", cfg, "--since", "1000d", "--json"})
	if err == nil {
		t.Fatalf("rightsize over a row it cannot read succeeded:\n%s", stdout.String())
	}
	for _, want := range []string{
		"billet jobs rightsize: stopped ", " in, reading the runs' detail from the ledger: ",
		" runs' detail read, of at most 3; no report was written: ",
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
