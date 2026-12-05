package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/workspace"
)

const aStart = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

// startingBackend is the backend whose guests accept a start, recording whom they were asked
// for, and whose agents show that start as outcome; shown, when set, runs at each show.
type startingBackend struct {
	*backend

	mu      sync.Mutex
	asked   []string
	outcome string
	shown   func(b *startingBackend)
	// slow is how long the guest takes to answer.
	slow time.Duration
}

func (s *startingBackend) ProveAgentStart(context.Context, workspace.Workspace, bool) error {
	return nil
}

func (s *startingBackend) StartAgent(_ context.Context, ws workspace.Workspace, restart bool) (string, error) {
	time.Sleep(s.slow)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, ws.ID+map[bool]string{true: " restart", false: ""}[restart])

	return aStart, nil
}

func (s *startingBackend) AgentState(context.Context, workspace.Workspace) api.AgentState {
	s.mu.Lock()
	shown, outcome := s.shown, s.outcome
	s.mu.Unlock()

	if shown != nil {
		shown(s)
	}

	return api.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none", StartRequest: aStart,
		StartOutcome: outcome}
}

func startingOf(outcome string) *startingBackend {
	b := &startingBackend{backend: newBackend(), outcome: outcome}
	for i := range b.rows {
		b.rows[i].CurrentCompute = "c" + b.rows[i].ID[:1]
	}

	return b
}

// THE TOOL ASKS THE START OF ITS PERSON'S OWN WORKSPACE'S AGENT, AND SAYS WHAT BECAME OF IT (#1462),
// as the route would; another person's workspace is refused as none, and asks nothing.
func TestTheToolStartsAnAgentAndSaysWhatBecameOfIt(t *testing.T) {
	t.Parallel()

	b := startingOf(apiwire.AgentStartStarted)

	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	me := session(t, srv, "me", "", nil)

	res := call(t, me, "start_workspace_agent", map[string]any{"id": mine, "restart": true})
	if res.IsError {
		t.Fatalf("the start was refused: %+v", res)
	}

	var got StartAgentResult

	structured(t, res, &got)

	if got.Workspace != mine || got.Request != aStart || !got.Restart || got.Outcome != apiwire.AgentStartStarted ||
		got.Agent == nil || got.Agent.ReportedBy != apiwire.AgentReportedByGuest {
		t.Fatalf("the tool answered %+v", got)
	}

	res = call(t, me, "start_workspace_agent", map[string]any{"id": theirs})
	if !res.IsError || !strings.Contains(textOf(res), "no such workspace") {
		t.Fatalf("another person's workspace's agent was started, or refused otherwise: %+v", res)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.asked) != 1 || b.asked[0] != mine+" restart" {
		t.Fatalf("the backend was asked %v, want a restart of the caller's own", b.asked)
	}
}

// A CALL WHOSE PROOFS AND ASK SPENT ITS BOUND FOLLOWS NOTHING: it answers the start accepted and
// starting at once, so its answer is written within the edge's write timeout. Not parallel: it
// shortens the bound every call reads.
func TestACallWhoseAskSpentItsBoundFollowsNothing(t *testing.T) {
	kept := startCallFor
	startCallFor = 50 * time.Millisecond

	t.Cleanup(func() { startCallFor = kept })

	b := startingOf(apiwire.AgentStartStarted)

	var shows int

	b.shown = func(*startingBackend) { shows++ }
	b.slow = 100 * time.Millisecond

	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	me := session(t, srv, "me", "", nil)

	res := call(t, me, "start_workspace_agent", map[string]any{"id": mine})
	if res.IsError {
		t.Fatalf("the start was refused: %+v", res)
	}

	var got StartAgentResult

	structured(t, res, &got)

	b.mu.Lock()
	defer b.mu.Unlock()

	if got.Request != aStart || got.Outcome != apiwire.AgentStartStarting || got.Agent != nil || shows != 0 {
		t.Fatalf("a call past its bound answered %+v after %d shows, want starting and none", got, shows)
	}

	// ONE WITH SOME OF ITS BOUND LEFT FOLLOWS FOR THAT, AND NO LONGER: a start still under way is
	// answered starting once it passes.
	startCallFor = 300 * time.Millisecond
	b.slow, b.outcome = 0, apiwire.AgentStartStarting

	b.mu.Unlock()

	asked := time.Now()
	res = call(t, me, "start_workspace_agent", map[string]any{"id": mine})

	b.mu.Lock()

	structured(t, res, &got)

	if res.IsError || got.Outcome != apiwire.AgentStartStarting || time.Since(asked) > 10*time.Second {
		t.Fatalf("a call with its bound nearly spent answered %+v after %v", got, time.Since(asked))
	}
}

// A START WHOSE WORKSPACE ITS PERSON MAY NO LONGER SEE WHILE IT IS FOLLOWED ANSWERS THE REFUSAL, and
// nothing the follow was shown before.
func TestAFollowEndsOnAWorkspaceNoLongerTheirs(t *testing.T) {
	t.Parallel()

	b := startingOf(apiwire.AgentStartStarting)
	b.shown = func(s *startingBackend) {
		// SHOWN ONCE, THEN NO LONGER THE CALLER'S.
		s.mu.Lock()
		s.shown = nil
		s.mu.Unlock()

		s.backend.mu.Lock()
		defer s.backend.mu.Unlock()

		for i := range s.rows {
			if s.rows[i].ID == mine {
				s.rows[i].OwnerID = 9999
			}
		}
	}

	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	me := session(t, srv, "me", "", nil)

	res := call(t, me, "start_workspace_agent", map[string]any{"id": mine})
	if !res.IsError || res.StructuredContent != nil || strings.Contains(textOf(res), aStart) ||
		!strings.Contains(textOf(res), "no such workspace") {
		t.Fatalf("a follow of a workspace no longer the caller's answered %+v", res)
	}
}
