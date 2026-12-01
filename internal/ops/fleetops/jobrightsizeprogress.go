package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// rightsizeProgressEvery is how often a rightsize run says on stderr how far it has
// read. A week of the reference deployment's jobs reads in a few seconds, so a run
// that says nothing finishes without a word.
const rightsizeProgressEvery = 5 * time.Second

// What a rightsize run is doing, in the words its progress and its stop say.
const (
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
	p.enter(rightsizeListing)

	return p
}

func (p *rightsizeProgress) enter(phase string) { p.phase.Store(&phase) }

func (p *rightsizeProgress) toRead(n int) { p.total.Store(int64(n)) }

func (p *rightsizeProgress) readOne() { p.read.Add(1) }

// line says where the run is, at now.
func (p *rightsizeProgress) line(now time.Time) string {
	elapsed := now.Sub(p.started).Round(time.Second)
	phase := *p.phase.Load()
	if phase == rightsizeListing {
		return fmt.Sprintf("%s in, %s", elapsed, phase)
	}

	// AT MOST, because a run whose detail was retired is wanted and never read.
	return fmt.Sprintf("%s in, %s: %d runs' detail read, of at most %d", elapsed, phase, p.read.Load(),
		p.total.Load())
}

// report writes the run's line to w every interval until the returned function is
// called, which returns once nothing more will be written.
func (p *rightsizeProgress) report(w io.Writer, interval time.Duration) func() {
	done := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case now := <-ticker.C:
				fmt.Fprintf(w, "billet jobs rightsize: %s\n", p.line(now))
			}
		}
	})

	return func() {
		close(done)
		wg.Wait()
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
