package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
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

		if p.silent {
			_, _ = io.Copy(io.Discard, far)

			return
		}

		_, _ = io.WriteString(far, p.answer)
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

// READERS OF ONE COMPUTE SHARE ONE READ: those that ask while it is under way wait on it,
// and those within its freshness are answered from it, so viewers that poll a workspace
// ask its guest once; a read past its freshness asks again.
func TestReadersOfOneAgentShareOneRead(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	plane := &agentPlane{answer: `{"session":"up","state":"working","event":"UserPromptSubmit",` +
		`"at":"2026-12-02T09:00:00Z"}` + "\n", release: make(chan struct{})}

	var (
		mu  sync.Mutex
		now = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	)

	r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)
	r.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}

	const readers = 8

	got := make(chan api.AgentState, readers)

	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() { got <- r.read(t.Context(), running) })
	}

	// EVERY READER WAITS ON THE ONE READ before the guest answers it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		r.mu.Lock()
		_, asking := r.asking["c1"]
		r.mu.Unlock()

		if asking && plane.opened() == 1 || time.Now().After(deadline) {
			break
		}

		time.Sleep(time.Millisecond)
	}

	close(plane.release)
	wg.Wait()
	close(got)

	for state := range got {
		if state.Read != apiwire.AgentRead || state.State != "working" {
			t.Errorf("a reader was answered %+v", state)
		}
	}

	if n := plane.opened(); n != 1 {
		t.Fatalf("%d readers opened %d streams, want 1", readers, n)
	}

	if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || plane.opened() != 1 {
		t.Errorf("a read within the freshness opened %d streams and answered %+v", plane.opened(), state)
	}

	mu.Lock()
	now = now.Add(agentReadFresh)
	mu.Unlock()

	if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || plane.opened() != 2 {
		t.Errorf("a read past the freshness opened %d streams in all, want 2, and answered %+v", plane.opened(),
			state)
	}
}

// A READER THAT GOES AWAY ENDS ONLY ITS OWN WAIT: the read it began goes on for the others,
// and the reader that left is answered unknown.
func TestAReaderThatGoesAwayEndsOnlyItsOwnWait(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	plane := &agentPlane{answer: `{"session":"down","state":"none"}` + "\n", release: make(chan struct{})}
	r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

	gone, cancel := context.WithCancel(t.Context())
	cancel()

	if state := r.read(gone, running); state != unknownAgent(apiwire.AgentWhyUnreachable) {
		t.Errorf("a reader that went away was answered %+v", state)
	}

	close(plane.release)

	if state := r.read(t.Context(), running); state.Read != apiwire.AgentRead || state.Session != "down" ||
		state.State != "none" {
		t.Errorf("the read the first reader began answered %+v", state)
	}

	if n := plane.opened(); n != 1 {
		t.Errorf("opened %d streams, want the one the first reader began", n)
	}
}
