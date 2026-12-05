package guest

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// beginAs begins an attempt for sv as a start does, its lineage named first: an owner's under a
// request when owner says so, any other start's otherwise.
func beginAs(t *testing.T, sv *supervised, owner bool) agentAttempt {
	t.Helper()

	cfg := agentStartConfig{state: sv.c.state, attempt: sv.c.attempt, conversation: conversation,
		lineage: sv.s.lineage, owner: owner}
	if owner {
		cfg.ownerRequest = "0123456789abcdef0123456789abcdef"
	}

	a, err := beginAttempt(t.Context(), cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// AN ATTEMPT ITS OWNER'S START BEGAN IS A LINEAGE OF ITS OWN (#1462): the supervisor that counted
// restarts in a row of the agent before it counts them from none once it sees the owner's attempt,
// records that before it believes it, and a crash after it is the first of its own; a successor
// reads none, and never resets again what it takes up. An attempt begun any other way, a start by
// hand among them, counts on.
func TestAnOwnersStartCountsRestartsFromNone(t *testing.T) {
	t.Parallel()

	for _, owner := range []bool{true, false} {
		t.Run(map[bool]string{true: "an owner's start", false: "a start by hand"}[owner], func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				sv := newSupervised(t)
				sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")

				// A CRASH LOOP SO FAR: three restarts in a row, as a predecessor recorded them.
				before := beginAs(t, sv, false)
				if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: before.id, Phase: phaseRunning,
					Restarts: 3, At: time.Now()}); err != nil {
					t.Fatal(err)
				}

				withEvents(t, sv.c, "populated 1\n")
				sv.s.step(t.Context())

				if r, err := sv.record(t); err != nil || r.Restarts != 3 {
					t.Fatalf("the record taken up is %+v (%v), want three restarts", r, err)
				}

				a := beginAs(t, sv, owner)
				withEvents(t, sv.c, "populated 1\n")

				want := 3

				if owner {
					want = 0

					// RECORDED BEFORE IT IS BELIEVED: a record that cannot be written keeps the count.
					if err := os.Remove(sv.c.supervision); err != nil {
						t.Fatal(err)
					}

					if err := os.MkdirAll(filepath.Join(sv.c.supervision, "x"), 0o755); err != nil {
						t.Fatal(err)
					}

					sv.s.step(t.Context())

					if sv.s.restarts != 3 {
						t.Fatalf("a reset that could not be recorded counts %d restarts, want the three kept",
							sv.s.restarts)
					}

					if err := os.RemoveAll(sv.c.supervision); err != nil {
						t.Fatal(err)
					}
				}

				sv.ticks(t.Context(), 2)

				if r, err := sv.record(t); owner && (err != nil || r.Attempt != a.id || r.Phase != phaseRunning ||
					r.Restarts != 0) {
					t.Fatalf("once the owner's attempt ran the record is %+v (%v), want it running, none counted", r,
						err)
				}

				// A SUCCESSOR READS WHAT WAS RECORDED.
				successor := newSupervised(t)
				successor.c, successor.s.c, successor.s.lineage = sv.c, sv.c, sv.s.lineage

				if !successor.s.load() {
					t.Fatal("a successor could not take up the record")
				}

				if successor.s.restarts != want {
					t.Fatalf("a successor took up %d restarts, want %d", successor.s.restarts, want)
				}

				// ITS CRASH IS THE FIRST OF ITS OWN, or the next of the loop's.
				if err := writeAgentExit(sv.c.state, agentExit{Attempt: a.id, Signal: 11}); err != nil {
					t.Fatal(err)
				}

				withEvents(t, sv.c, "populated 0\n")
				sv.s.step(t.Context())

				if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseRestarting ||
					r.Exit != guestagentstate.ExitCrashed || r.Restarts != want+1 {
					t.Fatalf("its crash is recorded %+v (%v), want restart %d", r, err, want+1)
				}

				// A SUCCESSOR TAKING UP THAT RESTART NEVER RESETS ITS COUNT AGAIN, its restart having
				// begun no attempt: the same crash judged again is the next restart of the count it took up.
				next := newSupervised(t)
				next.c, next.s.c, next.s.lineage = sv.c, sv.c, sv.s.lineage
				next.start = func() error { return nil }

				taken, err := next.record(t)
				if err != nil {
					t.Fatal(err)
				}

				// A RECORD OF ITS OWN IS DATED APART FROM THE ONE IT TOOK UP.
				time.Sleep(time.Second)

				// ITS FIRST RECORD OF ITS OWN IS THE CRASH JUDGED AGAIN, never a count set back.
				for range 20 {
					next.ticks(t.Context(), 1)

					if r, err := next.record(t); err == nil && !r.At.Equal(taken.At) {
						if r.Phase != phaseRestarting || r.Restarts != want+2 {
							t.Fatalf("a successor's first record is %+v, want restart %d", r, want+2)
						}

						return
					}
				}

				t.Fatal("a successor never judged the crash again")
			})
		})
	}
}

// AN OWNER'S ATTEMPT THAT REPLACES ONE WAITING FOR ITS RESTART COUNTS FROM NONE TOO (#1462): the
// supervisor takes it up as the start that runs, recorded with its count reset.
func TestAnOwnersStartDuringARestartCountsFromNone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sv := newSupervised(t)
		sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")

		crashed := beginAs(t, sv, false)
		if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: crashed.id, Phase: phaseRestarting,
			Exit: guestagentstate.ExitCrashed, Restarts: 4, Due: time.Now().Add(time.Hour), At: time.Now()}); err != nil {
			t.Fatal(err)
		}

		a := beginAs(t, sv, true)
		withEvents(t, sv.c, "populated 1\n")
		sv.s.step(t.Context())

		if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseRunning || r.Restarts != 0 {
			t.Fatalf("the owner's attempt is recorded %+v (%v), want it running, none counted", r, err)
		}

		if got := sv.reloaded(); len(got) != 0 {
			t.Fatalf("the restart it replaced was still asked: %v", got)
		}
	})
}
