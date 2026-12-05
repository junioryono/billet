package guest

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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
				noForks(t)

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
		noForks(t)

		sv := newSupervised(t)
		sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")

		ownersDuringARestart(t, sv, 0)
	})

	// A SCHEDULED RUN'S COUNT IS KEPT (#1464): its owner's start during a pending restart begins no
	// new count for it.
	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		sv := newSupervised(t)
		sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")
		sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation,
			Prompt: "Fix the flaky test."})

		ownersDuringARestart(t, sv, 4)
	})
}

// ownersDuringARestart begins an owner's attempt while sv's restart of a crashed one is pending,
// four restarts counted, and holds the record that takes it up to want restarts, the pending
// restart never asked.
func ownersDuringARestart(t *testing.T, sv *supervised, want int) {
	t.Helper()

	{
		crashed := beginAs(t, sv, false)
		if err := writeRootRecord(sv.c.supervision, agentSupervision{Attempt: crashed.id, Phase: phaseRestarting,
			Exit: guestagentstate.ExitCrashed, Restarts: 4, Due: time.Now().Add(time.Hour), At: time.Now()}); err != nil {
			t.Fatal(err)
		}

		a := beginAs(t, sv, true)
		withEvents(t, sv.c, "populated 1\n")
		sv.s.step(t.Context())

		if r, err := sv.record(t); err != nil || r.Attempt != a.id || r.Phase != phaseRunning || r.Restarts != want {
			t.Fatalf("the owner's attempt is recorded %+v (%v), want it running, %d counted", r, err, want)
		}

		if got := sv.reloaded(); len(got) != 0 {
			t.Fatalf("the restart it replaced was still asked: %v", got)
		}
	}
}

// A SCHEDULED RUN'S RESTARTS ARE COUNTED OVER ITS WHOLE RUN (#1464): an attempt that stays up
// ten minutes clears nothing, and neither does an attempt its owner's start began, so its agent
// is started again at most MaxRestarts times in all; a request that cannot be read is taken for
// a scheduled run's, so a count is never cleared on a guess.
func TestAScheduledRunsRestartsAreCountedOverItsWholeRun(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(t *testing.T, sv *supervised){
		"a scheduled run": func(t *testing.T, sv *supervised) {
			t.Helper()

			sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "nightly", Conversation: conversation,
				Prompt: "Fix the flaky test."})
		},
		"a request unread": func(t *testing.T, sv *supervised) {
			t.Helper()

			if err := os.Remove(sv.s.request); err != nil {
				t.Fatal(err)
			}

			if err := os.Mkdir(sv.s.request, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				sv.ended(t, &agentExit{Code: 1})
				sv.ticks(t.Context(), 4)

				if r, err := sv.record(t); err != nil || r.Restarts != 1 {
					t.Fatalf("its first crash is recorded %+v (%v), want one restart", r, err)
				}

				prepare(t, sv)

				sv.ticks(t.Context(), int((agentStable+time.Minute)/superviseEvery))

				if r, err := sv.record(t); err != nil || r.Restarts != 1 {
					t.Errorf("after the attempt stayed up the record is %+v (%v), want its one restart kept", r, err)
				}

				// AN OWNER'S START BEGINS NO NEW COUNT FOR IT.
				sv.s.lineage = filepath.Join(filepath.Dir(sv.c.state), "agent-lineage")
				a := beginAs(t, sv, true)
				withEvents(t, sv.c, "populated 1\n")
				sv.ticks(t.Context(), 2)

				if r, err := sv.record(t); err != nil || r.Restarts != 1 || sv.s.restarts != 1 || sv.s.fresh == a.id {
					t.Errorf("once its owner's attempt ran the record is %+v (%v), counting %d, want its one restart "+
						"kept", r, err, sv.s.restarts)
				}
			})
		})
	}
}

// A SCHEDULED RUN'S FINISH IS LATCHED BEFORE ITS AGENT IS STARTED AGAIN (#1464), its attempt and
// when, root's, and the state service answers it whatever attempt runs after; a person's
// workspace latches nothing, and neither does an agent that did not finish.
func TestAScheduledRunsFinishIsLatchedBeforeItsRestart(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		scheduled, finished, latched bool
		// blocked has the latch's place hold a directory: nothing can be latched there.
		blocked bool
	}{
		"a scheduled run that finished":                  {scheduled: true, finished: true, latched: true},
		"a scheduled run that did not":                   {scheduled: true},
		"a person's workspace that finished":             {finished: true},
		"a scheduled run whose finish cannot be latched": {scheduled: true, finished: true, blocked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				noForks(t)

				sv := newSupervised(t)
				sv.s.finished = filepath.Join(filepath.Dir(sv.c.state), "agent-finished")
				sv.c.finished = sv.s.finished
				sv.s.c.finished = sv.s.finished

				if c.scheduled {
					sv.writeRequest(t, agentRequest{Checkout: "/work/acme/web", Name: "nightly",
						Conversation: conversation, Prompt: "Fix the flaky test."})
				}

				a := sv.ended(t, &agentExit{Signal: 11})
				if c.finished {
					if err := writeAgentState(sv.c.state, "finished", a, hook("Stop", conversation),
						time.Now()); err != nil {
						t.Fatal(err)
					}
				}

				var said strings.Builder

				if c.blocked {
					if err := os.MkdirAll(filepath.Join(sv.s.finished, "x"), 0o755); err != nil {
						t.Fatal(err)
					}

					sv.s.log = &said
				}

				sv.ticks(t.Context(), 1)

				// A FINISH THAT CANNOT BE LATCHED STARTS NOTHING, and is judged again.
				if c.blocked {
					sv.ticks(t.Context(), 6)

					if r, err := sv.record(t); !errors.Is(err, os.ErrNotExist) && (err != nil ||
						r.Phase == phaseRestarting) || len(sv.reloaded()) != 0 {
						t.Fatalf("a finish that could not be latched was restarted over: %+v (%v), %d reloads", r, err,
							len(sv.reloaded()))
					}

					// SAID ONCE FOR ITS ATTEMPT, however many steps judge it again.
					if n := strings.Count(said.String(), "could not be latched"); n != 1 {
						t.Fatalf("a finish that could not be latched was said %d times over 7 steps, want once: %q", n,
							said.String())
					}

					return
				}

				attempt, at, lerr := latchedFinishAt(sv.s.finished, sv.c.rootOnly)
				if lerr != nil || (attempt == a.id) != c.latched || c.latched && at == "" || !c.latched && attempt != "" {
					t.Fatalf("the latch reads %q at %q (%v), want latched %t", attempt, at, lerr, c.latched)
				}

				if r, err := sv.record(t); err != nil || r.Phase != phaseRestarting {
					t.Fatalf("the crash is recorded %+v (%v), want its restart under way", r, err)
				}

				sv.ticks(t.Context(), 4)

				if c.latched {
					// ANOTHER ATTEMPT RUNS NOW, and the latch is still answered, never dated again.
					if sv.attempt(t) == a.id {
						t.Fatal("no attempt replaced the one that finished")
					}

					if err := latchFinish(sv.s.finished, a.id, sv.c.rootOnly, time.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}

					if got := agentAnswer(sv.c)(t.Context()); got.FinishedAttempt != a.id || got.FinishedAt != at {
						t.Errorf("the state service answers %+v, want the finish latched of %s at %s", got, a.id, at)
					}
				}
			})
		})
	}
}

// AN ATTEMPT THAT REPLACED AN EARLIER ONE OF ITS START IS ANSWERED SO (#1464), as its lineage
// says, so a scheduled run is never failed as one whose agent did not start; a lineage of another
// attempt, or one that cannot be read, says nothing.
func TestAReplacedAttemptIsAnsweredSo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		replaced, other, unread bool
		untold, sessionUntold   bool
		want                    bool
	}{
		"replaced": {replaced: true, want: true},
		// NEVER BESIDE AN ANSWER THAT COULD TELL NOTHING: the supervisor's record unread.
		"replaced, the supervisor's record unread": {replaced: true, untold: true},
		// BUT BESIDE A SESSION ALONE THAT COULD NOT BE TOLD, its record read: a run is never failed then.
		"replaced, its session untold": {replaced: true, sessionUntold: true, want: true},
		"not replaced":                 {},
		"another's lineage":            {replaced: true, other: true},
		"a lineage unreadable":         {replaced: true, unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := served(t)
			sc.lineage = filepath.Join(filepath.Dir(sc.state), "agent-lineage")

			cfg := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation,
				lineage: sc.lineage, replaced: c.replaced}

			a, err := beginAttempt(t.Context(), cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}

			switch {
			case c.other:
				if err := writeRootRecord(sc.lineage, agentLineage{Attempt: strings.Repeat("cd", 16),
					Replaced: true}); err != nil {
					t.Fatal(err)
				}
			case c.unread:
				if err := os.WriteFile(sc.lineage, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			case c.untold:
				if err := os.WriteFile(sc.supervision, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			case c.sessionUntold:
				withEvents(t, sc, "populated 2\n")
			}

			got, held := sc.answerOnce()
			if !held || got.Replaced != c.want {
				t.Errorf("attempt %s was answered %+v (held %t), want replaced %t", a.id, got, held, c.want)
			}
		})
	}
}

// AN ATTEMPT'S BEGIN LATCHES THE FINISH OF THE ONE IT REPLACES, WHATEVER BEGAN IT (#1464): that
// attempt's record goes with it, so a settle's or an owner's start never loses a scheduled run's
// finish; a latch that cannot be written begins nothing, and a person's workspace latches nothing.
// Not parallel: it names who the begin takes for root.
func TestABeginLatchesTheFinishOfTheAttemptItReplaces(t *testing.T) {
	kept := latchRoots
	latchRoots = func(os.FileInfo) bool { return true }

	t.Cleanup(func() { latchRoots = kept })

	for name, c := range map[string]struct {
		task     string
		finished bool
		blocked  bool
		unread   bool
		latched  bool
		begun    bool
	}{
		// A LATCH THERE THAT CANNOT BE READ MAY BE AN EARLIER FINISH: never written over, nothing begun.
		"a scheduled run's that finished, a latch unreadable": {task: "Fix the flaky test.", finished: true,
			unread: true},
		"a scheduled run's that finished":              {task: "Fix the flaky test.", finished: true, latched: true, begun: true},
		"a scheduled run's that did not":               {task: "Fix the flaky test.", begun: true},
		"a person's that finished":                     {finished: true, begun: true},
		"a scheduled run's whose latch is not written": {task: "Fix the flaky test.", finished: true, blocked: true},
	} {
		sc := served(t)
		latch := filepath.Join(filepath.Dir(sc.state), "agent-finished")
		cfg := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation, task: c.task,
			finished: latch}

		prev, err := beginAttempt(t.Context(), cfg, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		if c.finished {
			if err := writeAgentState(sc.state, "finished", prev, hook("Stop", conversation), time.Now()); err != nil {
				t.Fatal(err)
			}
		}

		if c.blocked {
			if err := os.MkdirAll(filepath.Join(latch, "x"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		if c.unread {
			if err := os.WriteFile(latch, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		next, err := beginAttempt(t.Context(), cfg, io.Discard)

		if begun := err == nil; begun != c.begun {
			t.Fatalf("%s: the next attempt began %t (%v), want %t", name, begun, err, c.begun)
		}

		if c.unread && (err == nil || !strings.Contains(err.Error(), "a finish latched before cannot be read")) {
			t.Errorf("%s: the begin was refused for %v, want the latch it could not read", name, err)
		}

		if now, rerr := readAttempt(sc.attempt, latchRoots); !c.begun && (rerr != nil || now != prev.id) {
			t.Errorf("%s: an attempt whose finish could not be latched was replaced (%q, %v)", name, now, rerr)
		}

		// ITS RECORD KEPT for the state service, whose answer of it ends the run.
		if rec := guestagentstate.ReadRecord(filepath.Join(sc.state, recordName(prev.id))); c.finished && !c.begun &&
			rec.State != guestagentstate.StateFinished {
			t.Errorf("%s: the record of an attempt whose finish could not be latched is %+v", name, rec)
		}

		if got, rerr := os.ReadFile(latch); c.unread && (rerr != nil || string(got) != "{") {
			t.Errorf("%s: a latch that could not be read now holds %q (%v), want it untouched", name, got, rerr)
		}

		if attempt, lerr := latchedFinish(latch, latchRoots); (lerr != nil) != (c.blocked || c.unread) ||
			(attempt == prev.id) != c.latched {
			t.Errorf("%s: after %s began the latch reads %q, want latched %t", name, next.id, attempt, c.latched)
		}
	}
}

// A SCHEDULED RUN'S LINEAGE THAT CANNOT BE WRITTEN COSTS IT ITS PROMPT, NEVER ITS AGENT (#1464): the
// attempt begins, and the next begin reads the lineage it does not find as one that may say its
// prompt was asked. Not parallel: it names who the begin takes for root.
func TestAScheduledRunsLineageThatCannotBeWrittenIsTakenAsAsked(t *testing.T) {
	kept := latchRoots
	latchRoots = func(os.FileInfo) bool { return true }

	t.Cleanup(func() { latchRoots = kept })

	for _, task := range []string{"Fix the flaky test.", ""} {
		sc := served(t)
		lineage := filepath.Join(filepath.Dir(sc.state), "agent-lineage")

		// NOTHING CAN BE WRITTEN THERE: a directory that is not empty holds its place.
		if err := os.MkdirAll(filepath.Join(lineage, "x"), 0o755); err != nil {
			t.Fatal(err)
		}

		cfg := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation, task: task,
			prompt: task, finished: filepath.Join(filepath.Dir(sc.state), "agent-finished"), lineage: lineage}

		if _, _, err := beginAttemptAs(t.Context(), cfg, io.Discard); err != nil {
			t.Fatalf("task %q: an attempt whose lineage could not be written began nothing: %v", task, err)
		}

		// ITS NEXT BEGIN, its agent never recorded, may not take its prompt as never asked.
		got, _, err := beginAttemptAs(t.Context(), cfg, io.Discard)
		if err != nil {
			t.Fatalf("task %q: %v", task, err)
		}

		if asked := task != ""; got.promptAsked != asked || got.prompt != "" {
			t.Errorf("task %q: the next begin was asked %+v, want its prompt taken as asked %t", task, got, asked)
		}
	}
}

// A SCHEDULED RUN'S ATTEMPT IS JUDGED AGAIN AS IT BEGINS (#1464): a finish recorded after its start
// decided (a settle's wait, a fallback) strips the continuation and the prompt it would have
// carried; so does a record that cannot be read; a begin whose agent a hook already recorded is
// never asked the prompt again; and an attempt that cannot be read begins nothing. Not parallel: it
// names who the begin takes for root.
func TestAScheduledRunsAttemptIsJudgedAgainAsItBegins(t *testing.T) {
	kept := latchRoots
	latchRoots = func(os.FileInfo) bool { return true }

	t.Cleanup(func() { latchRoots = kept })

	task := "Fix the flaky test."

	for name, c := range map[string]struct {
		cfg         agentStartConfig
		record      string
		unread      bool
		latched     bool
		latchUnread bool
		forged      bool
		// lineage is the replaced attempt's lineage: "asked" an agent before it asked the prompt,
		// "unread" or "other" one that says nothing of it.
		lineage   string
		want      agentStartConfig
		wantLatch bool
	}{
		"a restart told to go on, its agent finished since": {cfg: agentStartConfig{resume: true, continued: true},
			record: "finished", wantLatch: true, want: agentStartConfig{resume: true, finishedRun: true,
				promptAsked: true}},
		"a restart told to go on, its record unreadable": {cfg: agentStartConfig{resume: true, continued: true},
			unread: true, want: agentStartConfig{resume: true, finishedRun: true, promptAsked: true}},
		"a restart told to go on, a finish latched since": {cfg: agentStartConfig{resume: true, continued: true},
			latched: true, want: agentStartConfig{resume: true, finishedRun: true}},
		"a restart told to go on, its agent working": {cfg: agentStartConfig{resume: true, continued: true},
			record: "working", want: agentStartConfig{resume: true, continued: true, promptAsked: true}},
		"a begin asked its prompt, its agent finished since": {cfg: agentStartConfig{prompt: task},
			record: "finished", wantLatch: true, want: agentStartConfig{finishedRun: true, promptAsked: true}},
		"a begin asked its prompt, a hook recorded since": {cfg: agentStartConfig{prompt: task},
			record: "working", want: agentStartConfig{promptAsked: true}},
		// A BEGIN WHOSE REPLACED ATTEMPT RECORDED NOTHING (a resume Claude Code never kept) IS ASKED ITS PROMPT.
		"a begin asked its prompt, nothing recorded": {cfg: agentStartConfig{prompt: task},
			want: agentStartConfig{prompt: task}},
		// A FINISHED RECORD OF ANOTHER ATTEMPT UNDER ITS NAME IS NO FINISH TO LATCH, but tells the run nothing.
		"a restart told to go on, its record another attempt's": {cfg: agentStartConfig{resume: true,
			continued: true}, record: "finished", forged: true, want: agentStartConfig{resume: true, finishedRun: true,
			promptAsked: true}},
		"a restart told to go on, a latch unreadable": {cfg: agentStartConfig{resume: true, continued: true},
			latchUnread: true, want: agentStartConfig{resume: true, finishedRun: true}},
		// ASKED ONCE OVER THE WHOLE RUN: what an agent before the replaced one was asked outlives a start.
		"a begin asked its prompt, an agent before asked it": {cfg: agentStartConfig{prompt: task},
			lineage: "asked", want: agentStartConfig{promptAsked: true}},
		"a begin asked its prompt, its lineage unreadable": {cfg: agentStartConfig{prompt: task},
			lineage: "unread", want: agentStartConfig{promptAsked: true}},
		"a begin asked its prompt, its lineage another attempt's": {cfg: agentStartConfig{prompt: task},
			lineage: "other", want: agentStartConfig{promptAsked: true}},
		// A SCHEDULED RUN'S ATTEMPT IS RECORDED ONLY WITH ITS LINEAGE: one gone may have said asked.
		"a begin asked its prompt, its lineage gone": {cfg: agentStartConfig{prompt: task},
			lineage: "gone", want: agentStartConfig{promptAsked: true}},
		// A LINEAGE THAT NAMES IT BUT CANNOT BE READ says nothing of what was asked.
		"a begin asked its prompt, its lineage naming it unreadable": {cfg: agentStartConfig{prompt: task},
			lineage: "typed", want: agentStartConfig{promptAsked: true}},
		"a begin asked its prompt, its start asked it before": {cfg: agentStartConfig{prompt: task,
			promptAsked: true}, want: agentStartConfig{promptAsked: true}},
	} {
		sc := served(t)
		latch := filepath.Join(filepath.Dir(sc.state), "agent-finished")

		lineage := filepath.Join(filepath.Dir(sc.state), "agent-lineage")
		base := agentStartConfig{state: sc.state, attempt: sc.attempt, conversation: conversation, task: task,
			finished: latch, lineage: lineage}

		prev, err := beginAttempt(t.Context(), base, io.Discard)
		if err != nil {
			t.Fatal(err)
		}

		switch c.lineage {
		case "asked":
			err = writeRootRecord(lineage, agentLineage{Attempt: prev.id, PromptAsked: true})
		case "unread":
			err = os.WriteFile(lineage, []byte("{"), 0o600)
		case "other":
			err = writeRootRecord(lineage, agentLineage{Attempt: strings.Repeat("cd", 16)})
		case "gone":
			err = os.Remove(lineage)
		case "typed":
			err = os.WriteFile(lineage, []byte(`{"attempt":"`+prev.id+`","owner":0,"request":"","prompt":false,`+
				`"replaced":false,"prompt_asked":false}`), 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}

		switch {
		case c.record != "" && c.forged:
			other := prev
			other.id = strings.Repeat("cd", 16)

			if err := writeAgentState(sc.state, c.record, other, hook("Stop", conversation), time.Now()); err != nil {
				t.Fatal(err)
			}

			if err := os.Rename(filepath.Join(sc.state, recordName(other.id)),
				filepath.Join(sc.state, recordName(prev.id))); err != nil {
				t.Fatal(err)
			}
		case c.record != "":
			if err := writeAgentState(sc.state, c.record, prev, hook("Stop", conversation), time.Now()); err != nil {
				t.Fatal(err)
			}
		case c.unread:
			if err := os.WriteFile(filepath.Join(sc.state, recordName(prev.id)), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if c.latched {
			if err := writeRootRecord(latch, agentFinish{Attempt: strings.Repeat("cd", 16), At: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}

		if c.latchUnread {
			if err := os.WriteFile(latch, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		cfg := c.cfg
		cfg.state, cfg.attempt, cfg.conversation, cfg.task, cfg.finished, cfg.lineage = sc.state, sc.attempt,
			conversation, task, latch, lineage

		var said strings.Builder

		got, next, err := beginAttemptAs(t.Context(), cfg, &said)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		// A PROMPT WITHHELD IS SAID, and only one withheld.
		if withheld := cfg.prompt != "" && got.prompt == ""; strings.Contains(said.String(),
			"prompt is not asked") != withheld {
			t.Errorf("%s: the begin said %q, want the prompt said withheld %t", name, said.String(), withheld)
		}

		want := c.want
		want.state, want.attempt, want.conversation, want.task, want.finished, want.lineage = sc.state, sc.attempt,
			conversation, task, latch, lineage

		// KEPT FOR THE NEXT ATTEMPT, in the lineage it names.
		if l, ok := lineageOf(lineage, next.id, latchRoots); !ok || l.PromptAsked != want.promptAsked {
			t.Errorf("%s: the new attempt's lineage is %+v (%t), want prompt asked %t", name, l, ok, want.promptAsked)
		}

		if got != want {
			t.Errorf("%s: the attempt began as %+v, want %+v", name, got, want)
		}

		if attempt, lerr := latchedFinish(latch, latchRoots); (lerr != nil) != c.latchUnread ||
			(attempt == prev.id) != c.wantLatch {
			t.Errorf("%s: the latch reads %q, want latched %t of %s", name, attempt, c.wantLatch, prev.id)
		}
	}

	// A FIRST BEGIN, NO ATTEMPT BEFORE IT, IS ASKED ITS PROMPT.
	first := served(t)
	firstLineage := filepath.Join(filepath.Dir(first.state), "agent-lineage")

	got, began, err := beginAttemptAs(t.Context(), agentStartConfig{state: first.state, attempt: first.attempt,
		conversation: conversation, task: task, prompt: task, lineage: firstLineage,
		finished: filepath.Join(filepath.Dir(first.state), "agent-finished")}, io.Discard)
	if err != nil || got.prompt != task || got.finishedRun || got.promptAsked {
		t.Errorf("a first begin was asked %+v (%v), want its prompt", got, err)
	}

	if l, ok := lineageOf(firstLineage, began.id, latchRoots); !ok || !l.Prompt || l.PromptAsked {
		t.Errorf("a first begin's lineage is %+v (%t), want its prompt asked by it alone", l, ok)
	}

	// AN ATTEMPT THAT CANNOT BE READ BEGINS NOTHING: its record may say the run finished. A file that is
	// no attempt, which the begin could write over.
	sc := served(t)
	if err := os.WriteFile(sc.attempt, []byte("not an attempt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := beginAttemptAs(t.Context(), agentStartConfig{state: sc.state, attempt: sc.attempt,
		conversation: conversation, task: task, finished: filepath.Join(filepath.Dir(sc.state), "agent-finished")},
		io.Discard); err == nil {
		t.Error("an attempt was begun over one that could not be read")
	}
}

// THE FIRST FINISH LATCHED STANDS (#1464): the run finished then, whatever finished after, and it is
// never dated again.
func TestTheFirstFinishLatchedStands(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "agent-finished")
	yes := func(os.FileInfo) bool { return true }
	first, later := strings.Repeat("4b", 16), strings.Repeat("cd", 16)
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

	if err := latchFinish(path, first, yes, at); err != nil {
		t.Fatal(err)
	}

	// A LATCH THAT CANNOT BE READ MAY BE ONE, and is never written over.
	unread := filepath.Join(t.TempDir(), "agent-finished")
	if err := os.WriteFile(unread, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := latchFinish(unread, later, yes, at); err == nil {
		t.Error("a finish was latched over a latch that could not be read")
	}

	if got, err := os.ReadFile(unread); err != nil || string(got) != "{" {
		t.Errorf("a latch that could not be read now holds %q (%v), want it untouched", got, err)
	}

	for _, attempt := range []string{first, later} {
		if err := latchFinish(path, attempt, yes, at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	if attempt, when, err := latchedFinishAt(path, yes); err != nil || attempt != first ||
		when != "2026-12-05T09:00:00Z" {
		t.Errorf("the latch reads %q at %q (%v), want the first finish at 09:00", attempt, when, err)
	}
}

// A LATCH THAT CANNOT BE READ MAY SAY THE RUN FINISHED (#1464): the state service then tells
// nothing of the session or the record, so the plane holds the run; a finished the attempt that runs
// recorded itself is answered as it is.
func TestALatchThatCannotBeReadIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, own := range []bool{false, true} {
		sc := served(t)
		sc.finished = filepath.Join(filepath.Dir(sc.state), "agent-finished")
		sc.lineage = filepath.Join(filepath.Dir(sc.state), "agent-lineage")

		a := started(t, sc)

		state := "working"
		if own {
			state = "finished"
		}

		if err := writeAgentState(sc.state, state, a, hook("Stop", conversation), time.Now()); err != nil {
			t.Fatal(err)
		}

		// AN ANSWER WITH ALL A LATCH UNREAD MUST NOT TELL: an exit, a count and a replaced attempt.
		if err := writeRootRecord(sc.supervision, agentSupervision{Attempt: a.id, Phase: phaseExited,
			Exit: guestagentstate.ExitCrashed, Restarts: 3, At: time.Now()}); err != nil {
			t.Fatal(err)
		}

		if err := writeRootRecord(sc.lineage, agentLineage{Attempt: a.id, Replaced: true}); err != nil {
			t.Fatal(err)
		}

		withEvents(t, sc, "populated 1\n")

		if before := agentAnswer(sc)(t.Context()); before.Exit == "" || !before.Replaced || before.Restarts != 3 ||
			before.Event == "" || before.At == "" {
			t.Fatalf("the answer before the latch was %+v, want an exit, a replaced attempt and 3 restarts", before)
		}

		if err := os.WriteFile(sc.finished, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}

		got := agentAnswer(sc)(t.Context())

		switch {
		case own && got.State != guestagentstate.StateFinished:
			t.Errorf("an attempt's own finished beside an unread latch was answered %+v", got)
		case !own && (got.Session != guestagentstate.SessionUnknown || got.State != guestagentstate.StateUnknown ||
			got.Event != "" || got.At != "" || got.Exit != "" || got.Replaced || got.FinishedAttempt != ""):
			t.Errorf("an unread latch was answered %+v, want could-not-tell and nothing of the record", got)
		case !own && got.Restarts != 3:
			t.Errorf("an unread latch was answered %+v, want its restarts kept", got)
		}
	}
}
