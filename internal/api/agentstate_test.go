package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/workspace"
)

// agentWorkspaces is the backend with a reader of its agents' state, which counts whom it
// was asked about and answers what a test sets.
type agentWorkspaces struct {
	*fakeWorkspaces

	mu     sync.Mutex
	asked  []string
	answer api.AgentState
}

func (a *agentWorkspaces) AgentState(_ context.Context, ws workspace.Workspace) api.AgentState {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.asked = append(a.asked, ws.ID)

	return a.answer
}

// showAgent is one workspace's show, decoded, and whether it names an agent at all.
func showAgent(t *testing.T, a *api.API, id string) (int, *apiwire.AgentState, bool) {
	t.Helper()

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+id, "")

	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		t.Fatalf("the show is not an object: %s", body)
	}

	var shown api.WorkspaceResponse
	if err := json.Unmarshal(body, &shown); err != nil {
		t.Fatal(err)
	}

	_, named := members["agent"]

	return code, shown.Agent, named
}

// A RUNNING WORKSPACE'S SHOW SAYS WHAT ITS AGENT IS DOING, AS ITS GUEST REPORTS IT, labelled
// so whatever the backend said; one that does not run, a list and another person's
// workspace ask the guest nothing.
func TestAWorkspacesShowSaysWhatItsAgentIsDoingAsItsGuestReportsIt(t *testing.T) {
	t.Parallel()

	ws := &agentWorkspaces{fakeWorkspaces: backend(), answer: api.AgentState{Read: apiwire.AgentRead,
		Session: "up", State: "waiting", Event: "Notification", At: "2026-12-02T09:00:00Z"}}
	a := workspacesAPI(t, ws)

	code, agent, named := showAgent(t, a, wsID(1))
	if code != http.StatusOK || !named || agent == nil {
		t.Fatalf("the show of a running workspace: %d, agent %v", code, agent)
	}

	want := apiwire.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, Session: "up",
		State: "waiting", Event: "Notification", At: "2026-12-02T09:00:00Z"}
	if *agent != want {
		t.Errorf("the show's agent is %+v, want %+v", *agent, want)
	}

	if len(ws.asked) != 1 || ws.asked[0] != wsID(1) {
		t.Errorf("the backend was asked about %v, want the shown workspace alone", ws.asked)
	}

	// ANOTHER PERSON'S WORKSPACE IS NONE, and its guest is asked nothing.
	if code, _, _ := showAgent(t, a, wsID(2)); code != http.StatusNotFound || len(ws.asked) != 1 {
		t.Errorf("another's workspace: %d, the backend asked about %v", code, ws.asked)
	}

	// A LIST ASKS NO GUEST.
	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", "")
	if code != http.StatusOK || len(ws.asked) != 1 {
		t.Errorf("a list: %d, the backend asked about %v: %s", code, ws.asked, body)
	}

	// ONE THAT DOES NOT RUN HAS NO AGENT TO ASK, and names none.
	ws.mu.Lock()
	ws.answer = api.AgentState{Read: apiwire.AgentRead, Session: "up", State: "working"}
	ws.mu.Unlock()

	ws.fakeWorkspaces.mu.Lock()
	row := ws.rows[wsID(1)]
	row.State = workspace.StateSuspended
	ws.rows[wsID(1)] = row
	ws.fakeWorkspaces.mu.Unlock()

	if code, agent, named := showAgent(t, a, wsID(1)); code != http.StatusOK || named || agent != nil ||
		len(ws.asked) != 1 {
		t.Errorf("a suspended workspace: %d, agent %v named %t, asked %v", code, agent, named, ws.asked)
	}
}

// endingWorkspaces is the backend whose read of an agent ends the asker's grant, as a
// revocation arriving while the guest is asked would.
type endingWorkspaces struct {
	*fakeWorkspaces

	grant interface{ End() }
}

func (e *endingWorkspaces) AgentState(context.Context, workspace.Workspace) api.AgentState {
	e.grant.End()

	return api.AgentState{Read: apiwire.AgentRead, Session: "up", State: "working"}
}

// A GRANT THAT ENDS WHILE THE GUEST IS ASKED IS SHOWN NOTHING OF THE WORKSPACE: the request
// bound to it has ended, and what was read for it is not answered.
func TestAGrantThatEndsDuringTheAgentsReadIsShownNothing(t *testing.T) {
	t.Parallel()

	g := person(t, "")
	ws := &endingWorkspaces{fakeWorkspaces: backend(), grant: g}
	a := workspacesAPI(t, ws)

	ctx, cancel := g.Bind(t.Context())
	defer cancel()

	got, refused := a.Workspaces().Get(ctx, g, wsID(1))
	if refused == nil || got.ID != "" {
		t.Fatalf("a grant that ended during the read was shown %+v (%v)", got, refused)
	}

	if refused.Status != http.StatusServiceUnavailable {
		t.Errorf("refused %d, want 503", refused.Status)
	}
}

// A BACKEND THAT CANNOT READ AN AGENT SHOWS IT UNKNOWN, never not running, and the
// workspace is shown all the same.
func TestABackendWithoutAnAgentReaderShowsItUnknown(t *testing.T) {
	t.Parallel()

	code, agent, _ := showAgent(t, workspacesAPI(t, backend()), wsID(1))
	if code != http.StatusOK || agent == nil {
		t.Fatalf("the show: %d, agent %v", code, agent)
	}

	want := apiwire.AgentState{Read: apiwire.AgentUnknown, Why: apiwire.AgentWhyNotOffered,
		ReportedBy: apiwire.AgentReportedByGuest}
	if *agent != want {
		t.Errorf("the show's agent is %+v, want %+v", *agent, want)
	}
}
