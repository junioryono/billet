package guest

import (
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// AN ATTEMPT ITS OWNER'S START BEGAN IS A LINEAGE OF ITS OWN (#1462): the supervisor that counted
// restarts in a row of the agent before it counts them from none once it sees the owner's attempt,
// records that before it believes it, and a crash after it is the first of its own; a successor
// reads none. An attempt begun any other way, a start by hand among them, counts on.
func TestAnOwnersStartCountsRestartsFromNone(t *testing.T) {
	t.Parallel()

	for _, owner := range []bool{true, false} {
		t.Run(map[bool]string{true: "an owner's start", false: "a start by hand"}[owner], func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				sv := newSupervised(t)
				sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")

				// A CRASH LOOP SO FAR: three restarts in a row, as a predecessor recorded them.
				before := started(t, sv.c)
				if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: before.id, Phase: phaseRunning,
					Restarts: 3, At: time.Now()}); err != nil {
					t.Fatal(err)
				}

				withEvents(t, sv.c, "populated 1\n")
				sv.s.step(t.Context())

				if r, err := sv.record(t); err != nil || r.Restarts != 3 {
					t.Fatalf("the record taken up is %+v (%v), want three restarts", r, err)
				}

				a, err := beginAttempt(t.Context(), agentStartConfig{state: sv.c.state, attempt: sv.c.attempt,
					conversation: conversation, owner: owner, lineage: sv.s.lineage}, io.Discard)
				if err != nil {
					t.Fatal(err)
				}

				withEvents(t, sv.c, "populated 1\n")
				sv.ticks(t.Context(), 2)

				want := 3
				if owner {
					want = 0
				}

				if owner {
					if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseRunning ||
						r.Restarts != 0 {
						t.Fatalf("once the owner's attempt ran the record is %+v (%v), want it running, none counted",
							r, err)
					}

					// A SUCCESSOR READS NONE.
					successor := newSupervised(t)
					successor.c, successor.s.c = sv.c, sv.c
					successor.s.load()

					if successor.s.restarts != 0 {
						t.Fatalf("a successor took up %d restarts of the owner's attempt, want none",
							successor.s.restarts)
					}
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
			})
		})
	}
}
