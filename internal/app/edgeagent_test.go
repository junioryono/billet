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
		"a compute the ledger cannot read": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateRunning,
			CurrentCompute: "gone"}, plane: &agentPlane{answer: finished},
			want: unknownAgent(apiwire.AgentWhyUnreachable)},
		"suspended": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateSuspended, CurrentCompute: "c1"},
			plane: &agentPlane{answer: finished}, want: unknownAgent(apiwire.AgentWhyStarting)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newAgentReader(computes, tc.plane)
			r.wait = 200 * time.Millisecond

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
		})
	}
}


// blockingPlane is a relay whose open never returns until it is released, whatever its
// context says, as a transport write that stalls would hold it.
type blockingPlane struct {
	mu      sync.Mutex
	opens   int
	release chan struct{}
}

func (p *blockingPlane) OpenNodeStream(context.Context, string, nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	p.opens++
	p.mu.Unlock()

	<-p.release

	return nil, fmt.Errorf("x: %w", nodeplane.ErrNoNode)
}

func (p *blockingPlane) opened() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.opens
}

// READERS OF ONE COMPUTE SHARE ONE READ: every reader that asks while it is under way
// waits on it, those within its freshness are answered from it, so viewers that poll a
// workspace ask its guest once, and a read past its freshness asks again.
func TestReadersOfOneAgentShareOneRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		plane := &agentPlane{answer: `{"session":"up","state":"working","event":"UserPromptSubmit",` +
			`"at":"2026-12-02T09:00:00Z"}` + "\n", release: make(chan struct{})}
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

		close(plane.release)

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

// A READER THAT GOES AWAY ENDS ONLY ITS OWN WAIT: another reader waiting on the same read
// is answered by it, and the read is asked once.
func TestAReaderThatGoesAwayEndsOnlyItsOwnWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		plane := &agentPlane{answer: `{"session":"down","state":"none"}` + "\n", release: make(chan struct{})}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		gone, cancel := context.WithCancel(t.Context())
		first, second := make(chan api.AgentState, 1), make(chan api.AgentState, 1)

		go func() { first <- r.read(gone, running) }()
		go func() { second <- r.read(t.Context(), running) }()

		synctest.Wait()

		if plane.opened() != 1 || len(first) != 0 || len(second) != 0 {
			t.Fatalf("before the guest answered: %d opens, %d and %d answered", plane.opened(), len(first),
				len(second))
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

		close(plane.release)

		if state := <-second; state.Read != apiwire.AgentRead || state.Session != "down" || state.State != "none" {
			t.Errorf("the other reader was answered %+v", state)
		}

		if n := plane.opened(); n != 1 {
			t.Errorf("opened %d streams, want 1", n)
		}
	})
}

// A READ WHOSE RELAY NEVER ANSWERS STILL ANSWERS ITS READERS BY ITS DEADLINE: a relay that
// does not honour its context holds the read, never the person's show.
func TestAReadWhoseRelayHangsAnswersItsReadersByItsDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		plane := &blockingPlane{release: make(chan struct{})}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		start := time.Now()

		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("a read whose relay hangs answered %+v", state)
		}

		if waited := time.Since(start); waited != agentReadWait+agentReadGrace {
			t.Errorf("the reader waited %v, want %v", waited, agentReadWait+agentReadGrace)
		}

		close(plane.release)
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

		close(plane.release)
		synctest.Wait()

		if state := r.read(t.Context(), last); state.Why == apiwire.AgentWhyBusy {
			t.Errorf("a read once the others ended answered %+v", state)
		}
	})
}

// THE ANSWERS KEPT STAY AT THEIR BOUND: a stale one goes first, and while every one kept is
// fresh the oldest goes, so the newest read is always kept to answer its readers.
func TestTheAnswersKeptStayAtTheirBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	r := newAgentReader(checkoutComputesOf{}, &agentPlane{})
	r.now = func() time.Time { return now }

	for i := range agentAnswersKept {
		r.answered[fmt.Sprintf("c%d", i)] = agentAnswer{at: now.Add(-time.Duration(agentAnswersKept-i) *
			time.Millisecond)}
	}

	r.keep("newest", unknownAgent(apiwire.AgentWhyUnreachable))

	if len(r.answered) != agentAnswersKept {
		t.Errorf("%d answers kept, want %d", len(r.answered), agentAnswersKept)
	}

	if _, ok := r.answered["newest"]; !ok {
		t.Error("the newest read was not kept")
	}

	if _, ok := r.answered["c0"]; ok {
		t.Error("the oldest answer was kept over the newest")
	}

	r.answered["stale"] = agentAnswer{at: now.Add(-time.Hour)}
	delete(r.answered, "c1")
	r.keep("after", unknownAgent(apiwire.AgentWhyUnreachable))

	if _, ok := r.answered["stale"]; ok {
		t.Error("a stale answer was kept")
	}

	if _, ok := r.answered["c2"]; !ok {
		t.Error("a fresh answer was let go while a stale one could go")
	}
}
