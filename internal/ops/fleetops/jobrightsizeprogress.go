package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// rightsizeProgressEvery is how often a rightsize run says on stderr how far it has
// read. A week of the reference deployment's jobs reads in a few seconds on a warm
// page cache, so a run that says nothing finishes without a word.
const rightsizeProgressEvery = 5 * time.Second

// rightsizeProgressStopWait is how long stopping the reporter waits for a line it is
// writing. A stderr nobody reads can hold a write for ever, and the report on stdout
// is not held behind it.
const rightsizeProgressStopWait = time.Second

// What a rightsize run is doing, in the words its progress and its stop say.
const (
	rightsizeOpening  = "opening the ledger"
	rightsizeListing  = "listing the window's jobs"
	rightsizeReading  = "reading the runs' detail from the ledger"
	rightsizeDecoding = "decoding a run's detail"
)

// rightsizeProgress is how far a rightsize run has read, which a reporter reads
// while the run writes it.
type rightsizeProgress struct {
	started time.Time
	phase   atomic.Pointer[string]
	total   atomic.Int64
	read    atomic.Int64
}

func newRightsizeProgress(started time.Time) *rightsizeProgress {
	p := &rightsizeProgress{started: started}
	p.enter(rightsizeOpening)

	return p
}

func (p *rightsizeProgress) enter(phase string) { p.phase.Store(&phase) }

func (p *rightsizeProgress) toRead(n int) { p.total.Store(int64(n)) }

func (p *rightsizeProgress) readOne() { p.read.Add(1) }

// line says where the run is, at now.
func (p *rightsizeProgress) line(now time.Time) string {
	elapsed := now.Sub(p.started).Round(time.Second)
	phase := *p.phase.Load()
	if phase == rightsizeOpening || phase == rightsizeListing {
		return fmt.Sprintf("%s in, %s", elapsed, phase)
	}

	// AT MOST, because a run whose detail was retired is wanted and never read.
	return fmt.Sprintf("%s in, %s: %d runs' detail read, of at most %d", elapsed, phase, p.read.Load(),
		p.total.Load())
}

// report writes the run's line to w every rightsizeProgressEvery until the returned
// function is called. That returns once nothing more will be written, or after
// rightsizeProgressStopWait with a line still being written, which is then the
// last: a stop that came while a line was written is seen before another is begun.
//
// THE REPORT IS NOT HELD BEHIND A STDERR NOBODY READS, and nor is the return: what
// the caller then writes to that stderr is its own.
func (p *rightsizeProgress) report(w io.Writer) func() {
	done, finished := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(finished)

		ticker := time.NewTicker(rightsizeProgressEvery)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case now := <-ticker.C:
				fmt.Fprintf(w, "billet jobs rightsize: %s\n", p.line(now))
			}

			select {
			case <-done:
				return
			default:
			}
		}
	}()

	return func() {
		close(done)

		wait := time.NewTimer(rightsizeProgressStopWait)
		defer wait.Stop()

		select {
		case <-finished:
		case <-wait.C:
		}
	}
}

// stopped is a run's error, saying how far it had read and what it was doing, so a
// run that cannot finish says why rather than leaving an operator with one line
// about a transaction.
func (p *rightsizeProgress) stopped(now time.Time, err error) error {
	how := "stopped"
	if errors.Is(err, context.Canceled) {
		how = "interrupted"
	}

	return fmt.Errorf("billet jobs rightsize: %s %s; no report was written: %w", how, p.line(now), err)
}
