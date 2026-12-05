package mcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/workspace"
)

const aStart = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

// startingBackend is the backend whose guests accept a start, recording whom they were asked
// for, and whose agents show that start as started.
type startingBackend struct {
	*backend

	mu    sync.Mutex
	asked []string
}

func (s *startingBackend) StartAgent(_ context.Context, ws workspace.Workspace, _, restart bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, ws.ID+map[bool]string{true: " restart", false: ""}[restart])

	return aStart, nil
}

func (s *startingBackend) AgentState(context.Context, workspace.Workspace) api.AgentState {
	return api.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none", StartRequest: aStart,
		StartOutcome: apiwire.AgentStartStarted}
}

// THE TOOL ASKS THE START OF ITS PERSON'S OWN WORKSPACE'S AGENT, AND SAYS WHAT BECAME OF IT (#1462),
// as the route would; another person's workspace is refused as none, and asks nothing.
func TestTheToolStartsAnAgentAndSaysWhatBecameOfIt(t *testing.T) {
	t.Parallel()

	b := &startingBackend{backend: newBackend()}
	for i := range b.rows {
		b.rows[i].CurrentCompute = "c" + b.rows[i].ID[:1]
	}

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

	if res := call(t, me, "start_workspace_agent", map[string]any{"id": theirs}); !res.IsError {
		t.Fatalf("another person's workspace's agent was started: %+v", res)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.asked) != 1 || b.asked[0] != mine+" restart" {
		t.Fatalf("the backend was asked %v, want a restart of the caller's own", b.asked)
	}
}
