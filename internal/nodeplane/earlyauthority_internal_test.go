package nodeplane

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/dispatch"
)

// A RUN THAT DOES NOT YET NAME THE LEASE'S RUNNER IS READ A FEW SECONDS APART, AND A
// BOUNDED NUMBER OF TIMES, however often the node asks; a proved answer is
// remembered and costs no further read.
func TestAnEarlyAnswerIsReadAtMostSoOften(t *testing.T) {
	t.Parallel()

	var memory earlyAuthorities
	log := slog.New(slog.DiscardHandler)
	reads := 0
	notYet := func(context.Context) (dispatch.CacheAuthority, error) {
		reads++

		return dispatch.CacheAuthority{LeaseID: "l1"}, nil
	}
	now := time.Now()

	// A SECOND ASK INSIDE earlyRetryAfter IS ANSWERED WITHOUT A READ.
	memory.resolve(t.Context(), "l0", 31, now, notYet, log)
	memory.resolve(t.Context(), "l0", 31, now.Add(earlyRetryAfter-time.Millisecond), notYet, log)
	if reads != 1 {
		t.Fatalf("two asks inside the retry interval read the run %d times, want once", reads)
	}
	reads = 0

	for i := range 3 * earlyMaxReads {
		at := now.Add(time.Duration(i) * time.Second)
		if a := memory.resolve(t.Context(), "l1", 31, at, notYet, log); a.Proven {
			t.Fatalf("an unproved run answered %+v", a)
		}
	}
	// One read every earlyRetryAfter of the 24 seconds asked over.
	if want := (3*earlyMaxReads + int(earlyRetryAfter/time.Second) - 1) / int(earlyRetryAfter/time.Second); reads != want {
		t.Fatalf("read the run %d times over %d asks a second apart, want %d", reads, 3*earlyMaxReads, want)
	}

	// AND NO MORE THAN earlyMaxReads WHILE THE NODE KEEPS ASKING; an entry nobody
	// has asked about for authorityDecidedFor is forgotten and starts again.
	later := now.Add(time.Duration(3*earlyMaxReads) * time.Second)
	for i := range 10 * earlyMaxReads {
		memory.resolve(t.Context(), "l1", 31, later.Add(time.Duration(i)*earlyRetryAfter), notYet, log)
	}
	if reads != earlyMaxReads {
		t.Fatalf("read the run %d times in all, want at most %d", reads, earlyMaxReads)
	}

	// A LEASE ANSWERS FOR THE FIRST RUN IT NAMED: another is not read, so naming a
	// new run is never a new budget.
	before := reads
	memory.resolve(t.Context(), "l1", 32, later.Add(time.Hour), notYet, log)
	if reads != before {
		t.Fatalf("another run named for the same lease was read")
	}

	proved := dispatch.CacheAuthority{LeaseID: "l2", JobID: "github-job-9", Proven: true, Provisional: true}
	proving := func(context.Context) (dispatch.CacheAuthority, error) {
		reads++

		return proved, nil
	}
	before = reads
	for i := range 5 {
		if a := memory.resolve(t.Context(), "l2", 31, now.Add(time.Duration(i)*time.Minute), proving, log); a != proved {
			t.Fatalf("ask %d answered %+v, want the proved answer", i+1, a)
		}
	}
	if reads-before != 1 {
		t.Fatalf("a proved answer was read %d times, want once", reads-before)
	}
}
