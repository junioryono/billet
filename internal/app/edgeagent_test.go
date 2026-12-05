package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// agentPlane is a node's relay as an agent's read reaches it: it counts each open, and
// answers the guest's line, nothing, or the refusal a test sets, once release is closed
// when a test holds the answer back.
type agentPlane struct {
	mu      sync.Mutex
	opens   []nodeapi.StreamOpen
	nodes   []string
	answer  string
	err     error
	silent  bool
	release chan struct{}
}

func (p *agentPlane) OpenNodeStream(_ context.Context, node string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	p.mu.Lock()
	p.opens, p.nodes = append(p.opens, open), append(p.nodes, node)
	p.mu.Unlock()

	if p.err != nil {
		return nil, p.err
	}

	near, far := net.Pipe()

	go func() {
		defer far.Close()

		if p.release != nil {
			<-p.release
		}

		// EACH WRITE'S ERROR IS THE READER'S CLOSE, which every read ends on: what a test asserts
		// is what the reader answered.
		if p.silent {
			if _, err := io.Copy(io.Discard, far); err != nil {
				return
			}

			return
		}

		if _, err := io.WriteString(far, p.answer); err != nil {
			return
		}
	}()

	return near, nil
}

func (p *agentPlane) opened() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.opens)
}

// AN AGENT'S STATE IS READ FROM ITS WORKSPACE'S RUNNING GUEST, THROUGH THE NODE THAT RUNS
// IT, labelled the guest's: what the guest answers is the read, and anything else is an
// unknown read whose reason is one of a closed set, never an agent that is not running.
func TestAnAgentsStateIsReadFromItsGuestThroughItsNode(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}
	finished := `{"session":"up","state":"finished","event":"Stop","at":"2026-12-02T09:30:00Z"}` + "\n"

	for name, tc := range map[string]struct {
		ws    workspace.Workspace
		plane *agentPlane
		want  api.AgentState
		opens int
	}{
		"answered": {ws: running, plane: &agentPlane{answer: finished}, opens: 1,
			want: api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, Session: "up",
				State: "finished", Event: "Stop", At: "2026-12-02T09:30:00Z"}},
		"malformed": {ws: running, plane: &agentPlane{answer: `{"session":"up","state":"done"}` + "\n"}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyUnreadable)},
		// #1391: AN AGENT ITS GUEST'S SUPERVISOR IS STARTING AGAIN, how it ended and its count.
		"restarting": {ws: running, plane: &agentPlane{answer: `{"session":"restarting","state":"none",` +
			`"exit":"crashed","restarts":3}` + "\n"}, opens: 1,
			want: api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest,
				Session: "restarting", State: "none", Exit: "crashed", Restarts: 3}},
		"exited": {ws: running, plane: &agentPlane{answer: `{"session":"exited","state":"finished","event":"Stop",` +
			`"at":"2026-12-02T09:30:00Z","exit":"deliberate"}` + "\n"}, opens: 1,
			want: api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest,
				Session: "exited", State: "finished", Event: "Stop", At: "2026-12-02T09:30:00Z", Exit: "deliberate"}},
		// #1462: THE LAST START ITS OWNER ASKED, and what became of it.
		"an owner's start": {ws: running, plane: &agentPlane{answer: `{"session":"up","state":"none",` +
			`"start_request":"` + strings.Repeat("5e", 16) + `","start_outcome":"started"}` + "\n"}, opens: 1,
			want: api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, Session: "up",
				State: "none", StartRequest: strings.Repeat("5e", 16), StartOutcome: apiwire.AgentStartStarted}},
		// #1464: AN ATTEMPT THAT REPLACED ONE OF ITS START, AND A FINISH LATCHED BEFORE A RESTART.
		"started again, its finish latched": {ws: running, plane: &agentPlane{answer: `{"session":"up",` +
			`"state":"none","restarts":1,"replaced":true,"finished_attempt":"` + strings.Repeat("4b", 16) +
			`","finished_at":"2026-12-05T08:59:00Z"}` + "\n"}, opens: 1,
			want: api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, Session: "up",
				State: "none", Restarts: 1, Replaced: true, FinishedAttempt: strings.Repeat("4b", 16),
				FinishedAt: "2026-12-05T08:59:00Z"}},
		"silent": {ws: running, plane: &agentPlane{silent: true}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyUnreachable)},
		"an older node": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			opens: 1, want: unknownAgent(apiwire.AgentWhyNodeTooOld)},
		"a node that does not know the kind": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnknownKind)}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyNodeTooOld)},
		"no service": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNoListener)},
			opens: 1, want: unknownAgent(apiwire.AgentWhyNoService)},
		"not yet proved running": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotRunning)}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyStarting)},
		"no node": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrNoNode)}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyUnreachable)},
		"a node's streams all busy": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamBusy)}, opens: 1,
			want: unknownAgent(apiwire.AgentWhyBusy)},
		"running with no compute": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateRunning},
			plane: &agentPlane{answer: finished}, want: unknownAgent(apiwire.AgentWhyStarting)},
		"a compute the ledger cannot read": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateRunning,
			CurrentCompute: "gone"}, plane: &agentPlane{answer: finished},
			want: unknownAgent(apiwire.AgentWhyUnreachable)},
		"suspended": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateSuspended, CurrentCompute: "c1"},
			plane: &agentPlane{answer: finished}, want: unknownAgent(apiwire.AgentWhyStarting)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// IN A BUBBLE, so a guest's answer is never raced by a deadline the machine's load
			// moved, and a silent guest is let go at the read's own bound.
			synctest.Test(t, func(t *testing.T) {
				r := newAgentReader(computes, tc.plane)

				if got := r.read(t.Context(), tc.ws); got != tc.want {
					t.Errorf("read %+v, want %+v", got, tc.want)
				}

				if got := tc.plane.opened(); got != tc.opens {
					t.Fatalf("opened %d streams, want %d", got, tc.opens)
				}

				if tc.opens > 0 && (tc.plane.nodes[0] != "node-7" || tc.plane.opens[0] != (nodeapi.StreamOpen{
					Kind: nodeapi.StreamWorkspaceAgent, Compute: "c1"})) {
					t.Errorf("opened %+v on %s, want the agent's stream of c1 on node-7", tc.plane.opens[0],
						tc.plane.nodes[0])
				}

				synctest.Wait()
			})
		})
	}
}

// blockingPlane is a relay whose open never returns until it is released, whatever its
// context says, as a transport write that stalls would hold it; then it answers late, its
// guest's line already written.
type blockingPlane struct {
	mu      sync.Mutex
	opens   int
	release chan struct{}
	once    sync.Once
	answer  string
}

func (p *blockingPlane) OpenNodeStream(context.Context, string, nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	p.opens++
	p.mu.Unlock()

	<-p.release

	if p.answer == "" {
		return nil, fmt.Errorf("x: %w", nodeplane.ErrNoNode)
	}

	// AN ANSWER ALREADY THERE, readable however the read closes the stream: the read finds a
	// good answer every time, so only the deadline's own check can make it nobody's.
	return preloaded{strings.NewReader(p.answer)}, nil
}

// preloaded is a stream whose whole answer is waiting, which a close does not take away.
type preloaded struct{ *strings.Reader }

func (preloaded) Write(p []byte) (int, error) { return len(p), nil }

func (preloaded) Close() error { return nil }

func (p *blockingPlane) opened() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.opens
}

// letGo releases the relay, once, however often it is asked.
func (p *blockingPlane) letGo() { p.once.Do(func() { close(p.release) }) }

// releasing is a release channel closed, once, when the test ends, so a test that ends
// early never strands the relay's goroutines in its bubble.
func releasing(t *testing.T) (chan struct{}, func()) {
	t.Helper()

	ch := make(chan struct{})

	var once sync.Once

	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)

	return ch, release
}

// READERS OF ONE COMPUTE SHARE ONE READ: every reader that asks while it is under way
// waits on it, those within its freshness are answered from it, so viewers that poll a
// workspace ask its guest once, and a read past its freshness asks again.
func TestReadersOfOneAgentShareOneRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		ch, release := releasing(t)
		plane := &agentPlane{answer: `{"session":"up","state":"working","event":"UserPromptSubmit",` +
			`"at":"2026-12-02T09:00:00Z"}` + "\n", release: ch}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		const readers = 8

		got := make(chan api.AgentState, readers)

		for range readers {
			go func() { got <- r.read(t.Context(), running) }()
		}

		// EVERY READER IS WAITING, AND ON ONE READ, before the guest answers.
		synctest.Wait()

		if n := plane.opened(); n != 1 {
			t.Fatalf("%d waiting readers opened %d streams, want 1", readers, n)
		}

		if len(got) != 0 {
			t.Fatalf("%d readers were answered before the guest answered", len(got))
		}

		release()

		for range readers {
			if state := <-got; state.Read != apiwire.AgentRead || state.State != "working" {
				t.Errorf("a reader was answered %+v", state)
			}
		}

		if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || plane.opened() != 1 {
			t.Errorf("a read within the freshness opened %d streams and answered %+v", plane.opened(), state)
		}

		time.Sleep(agentReadFresh)

		if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || plane.opened() != 2 {
			t.Errorf("a read past the freshness opened %d streams in all, want 2, and answered %+v",
				plane.opened(), state)
		}
	})
}

// A READER THAT GOES AWAY ENDS ONLY ITS OWN WAIT: the read it began goes on, and a reader
// that came after and waits on it is answered by it, the read asked once.
func TestAReaderThatGoesAwayEndsOnlyItsOwnWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		ch, release := releasing(t)
		plane := &agentPlane{answer: `{"session":"down","state":"none"}` + "\n", release: ch}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		gone, cancel := context.WithCancel(t.Context())
		first, second := make(chan api.AgentState, 1), make(chan api.AgentState, 1)

		// THE READER THAT WILL GO AWAY BEGINS THE READ, alone.
		go func() { first <- r.read(gone, running) }()

		synctest.Wait()

		if plane.opened() != 1 {
			t.Fatalf("the first reader opened %d streams, want 1", plane.opened())
		}

		go func() { second <- r.read(t.Context(), running) }()

		synctest.Wait()

		if plane.opened() != 1 || len(second) != 0 {
			t.Fatalf("the second reader opened %d streams in all and was answered %d times before the guest",
				plane.opened(), len(second))
		}

		cancel()
		synctest.Wait()

		select {
		case state := <-first:
			if state != unknownAgent(apiwire.AgentWhyUnreachable) {
				t.Errorf("the reader that went away was answered %+v", state)
			}
		default:
			t.Fatal("the reader that went away is still waiting")
		}

		if len(second) != 0 {
			t.Fatal("the other reader was answered before the guest answered")
		}

		release()

		if state := <-second; state.Read != apiwire.AgentRead || state.Session != "down" || state.State != "none" {
			t.Errorf("the other reader was answered %+v", state)
		}

		if n := plane.opened(); n != 1 {
			t.Errorf("opened %d streams, want 1", n)
		}
	})
}

// A GUEST THAT NEVER ANSWERS IS LET GO BY THE READ'S DEADLINE: its readers are answered
// unknown at it, the stream is closed under the read, and the read gives back its slot. The
// bubble ends only once every goroutine of it has, so a read left waiting fails the test.
func TestASilentGuestIsLetGoAtTheReadsDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, &agentPlane{silent: true})

		start := time.Now()

		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("a silent guest's read answered %+v", state)
		}

		if waited := time.Since(start); waited != agentReadWait {
			t.Errorf("the reader waited %v, want %v", waited, agentReadWait)
		}

		synctest.Wait()

		r.mu.Lock()
		asking, answered := len(r.asking), len(r.answered)
		r.mu.Unlock()

		if asking != 0 {
			t.Errorf("%d reads still hold their slot", asking)
		}

		// ONLY UNREACHABLE KEPT, to back off from: nothing the guest might have said.
		r.mu.Lock()
		kept, ok := r.answered["c1"]
		r.mu.Unlock()

		if answered != 1 || !ok || kept.state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("after a silent guest's read %d answers were kept (%+v), want unreachable alone", answered,
				kept.state)
		}
	})
}

// A READ WHOSE RELAY HANGS STILL ANSWERS ITS READERS BY ITS DEADLINE, and an answer the relay
// brings later is nobody's: never given, unreachable kept in its place, and the next read
// asks again only once that has backed off. Until
// the hung read ends, a reader of its compute is answered unknown at once, its slot still
// held.
func TestAReadWhoseRelayHangsAnswersItsReadersByItsDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		plane := &blockingPlane{release: make(chan struct{}),
			answer: `{"session":"up","state":"finished"}` + "\n"}
		t.Cleanup(plane.letGo)

		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		start := time.Now()

		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("a read whose relay hangs answered %+v", state)
		}

		if waited := time.Since(start); waited != agentReadWait {
			t.Errorf("the reader waited %v, want %v", waited, agentReadWait)
		}

		// STILL HUNG: answered at once, nothing more opened.
		start = time.Now()

		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) ||
			time.Since(start) != 0 || plane.opened() != 1 {
			t.Errorf("a read while the hung one holds its slot answered %+v after %v, %d opens", state,
				time.Since(start), plane.opened())
		}

		// THE HUNG READ ITSELF, whose answer, when the relay brings a good one, must be nobody's.
		r.mu.Lock()
		hung := r.asking["c1"]
		r.mu.Unlock()

		if hung == nil {
			t.Fatal("the hung read holds no slot")
		}

		plane.letGo()
		synctest.Wait()

		select {
		case <-hung.done:
		default:
			t.Fatal("the hung read did not end once its relay answered")
		}

		if hung.state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("the hung read published %+v, an answer found after its deadline", hung.state)
		}

		r.mu.Lock()
		asking, kept := len(r.asking), len(r.answered)
		r.mu.Unlock()

		if asking != 0 || kept != 1 {
			t.Errorf("after the hung read ended: %d reads under way and %d answers kept, want 0 and 1", asking, kept)
		}

		// BACKED OFF: answered unreachable from what was kept, nothing more opened, until the
		// back-off has passed; a good read's freshness alone is not enough.
		time.Sleep(agentReadFresh)

		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) ||
			plane.opened() != 1 {
			t.Errorf("a read inside the back-off answered %+v after %d opens, want unreachable and no open", state,
				plane.opened())
		}

		time.Sleep(agentBackOff*agentReadFresh - agentReadFresh)

		if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || plane.opened() != 2 {
			t.Errorf("the read after the back-off answered %+v after %d opens, want a read of its own", state,
				plane.opened())
		}
	})
}

// AT MOST agentAsksAtOnce COMPUTES ARE ASKED AT ONCE: a reader of another is answered busy at
// once, and asking resumes as reads end.
func TestAtMostSoManyAgentsAreAskedAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		computes := checkoutComputesOf{}
		for i := range agentAsksAtOnce + 1 {
			id := fmt.Sprintf("c%d", i)
			computes[id] = workspace.Compute{ID: id, Node: "node-7"}
		}

		plane := &blockingPlane{release: make(chan struct{})}
		t.Cleanup(plane.letGo)

		r := newAgentReader(computes, plane)

		for i := range agentAsksAtOnce {
			go r.read(t.Context(), workspace.Workspace{State: workspace.StateRunning,
				CurrentCompute: fmt.Sprintf("c%d", i)})
		}

		synctest.Wait()

		if n := plane.opened(); n != agentAsksAtOnce {
			t.Fatalf("%d opens under way, want %d", n, agentAsksAtOnce)
		}

		last := workspace.Workspace{State: workspace.StateRunning, CurrentCompute: fmt.Sprintf("c%d", agentAsksAtOnce)}
		if state := r.read(t.Context(), last); state != unknownAgent(apiwire.AgentWhyBusy) {
			t.Errorf("a read past the bound answered %+v, want busy", state)
		}

		if n := plane.opened(); n != agentAsksAtOnce {
			t.Errorf("a read past the bound opened a stream: %d in all", n)
		}

		plane.letGo()
		synctest.Wait()

		if state := r.read(t.Context(), last); state.Why == apiwire.AgentWhyBusy {
			t.Errorf("a read once the others ended answered %+v", state)
		}
	})
}

// THE ANSWERS KEPT STAY AT THEIR BOUND: the stale ones go first, every one of them, and
// only while every one kept is fresh does the oldest go, so the newest read is always kept.
func TestTheAnswersKeptStayAtTheirBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	r := newAgentReader(checkoutComputesOf{}, &agentPlane{})
	r.now = func() time.Time { return now }

	for i := range agentAnswersKept {
		r.answered[fmt.Sprintf("c%d", i)] = agentAnswer{at: now.Add(-time.Duration(agentAnswersKept-i) *
			time.Millisecond)}
	}

	r.keep("newest", unknownAgent(apiwire.AgentWhyUnreachable), now)

	if len(r.answered) != agentAnswersKept {
		t.Errorf("%d answers kept, want %d", len(r.answered), agentAnswersKept)
	}

	if _, ok := r.answered["newest"]; !ok {
		t.Error("the newest read was not kept")
	}

	if _, ok := r.answered["c0"]; ok {
		t.Error("the oldest answer was kept over the newest")
	}

	// TWO STALE ANSWERS, A GOOD ONE PAST ITS FRESHNESS AND AN UNREACHABLE ONE OF THE SAME AGE
	// STILL BACKING OFF, IN THE PLACE OF FOUR FRESH ONES: each answer's own lifetime decides,
	// so the three stale go, the backing-off one stays, and nothing fresh goes.
	for _, id := range []string{"c1", "c2", "c3", "c4"} {
		delete(r.answered, id)
	}

	aged := now.Add(-agentBackOff * agentReadFresh / 2)
	r.answered["stale-a"] = agentAnswer{at: now.Add(-time.Hour)}
	r.answered["stale-b"] = agentAnswer{at: now.Add(-2 * time.Hour)}
	r.answered["aged-good"] = agentAnswer{state: api.AgentState{Read: apiwire.AgentRead}, at: aged}
	r.answered["backing-off"] = agentAnswer{state: unknownAgent(apiwire.AgentWhyUnreachable), at: aged}
	r.keep("after", unknownAgent(apiwire.AgentWhyUnreachable), now)

	if len(r.answered) != agentAnswersKept-2 {
		t.Errorf("%d answers kept, want %d: every stale one let go, and no fresh one", len(r.answered),
			agentAnswersKept-2)
	}

	for _, id := range []string{"stale-a", "stale-b", "aged-good"} {
		if _, ok := r.answered[id]; ok {
			t.Errorf("stale answer %s was kept", id)
		}
	}

	if _, ok := r.answered["backing-off"]; !ok {
		t.Error("an unreachable answer still backing off was let go as if it were a good one")
	}
}
