package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/webauth"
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

// endingWorkspaces is the backend whose read of an agent ends something the show depends on,
// as a revocation or an expiry arriving while the guest is asked would.
type endingWorkspaces struct {
	*fakeWorkspaces

	end func()
}

func (e *endingWorkspaces) AgentState(context.Context, workspace.Workspace) api.AgentState {
	e.end()

	return api.AgentState{Read: apiwire.AgentRead, Session: "up", State: "working"}
}

// WHATEVER ENDS WHILE THE GUEST IS ASKED, THE SHOW ANSWERS NOTHING OF THE WORKSPACE: the
// grant ended with the request still live is refused as unauthenticated (a retry would be
// refused too), and the request ended with the grant still live as unreadable. Each deadline
// by the clock is TestStillAuthorisedJudgesEachDeadlineByTheClock's.
func TestWhatEndsDuringTheAgentsReadIsShownNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		begin func(t *testing.T) (context.Context, *webauth.Grant, func())
		want  int
	}{
		"the grant ended": {func(t *testing.T) (context.Context, *webauth.Grant, func()) {
			t.Helper()

			g := person(t, "")

			return t.Context(), g, g.End
		}, http.StatusUnauthorized},
		"the request ended": {func(t *testing.T) (context.Context, *webauth.Grant, func()) {
			t.Helper()

			ctx, cancel := context.WithCancel(t.Context())

			return ctx, person(t, ""), cancel
		}, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, g, end := c.begin(t)
			a := workspacesAPI(t, &endingWorkspaces{fakeWorkspaces: backend(), end: end})

			got, refused := a.Workspaces().Get(ctx, g, wsID(1))
			if refused == nil || got.ID != "" {
				t.Fatalf("shown %+v (%v)", got, refused)
			}

			if refused.Status != c.want {
				t.Errorf("refused %d, want %d", refused.Status, c.want)
			}
		})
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
