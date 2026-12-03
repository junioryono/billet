package e2e

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/workspace"
)

// serveAgentState has the workspace's guest answer its agent's state as the real service's
// protocol does, with what answer says when asked.
func (o *ownerStack) serveAgentState(t *testing.T, id string, answer func() guestagentstate.Answer) {
	t.Helper()

	var (
		mu        sync.Mutex
		stopped   bool
		answering sync.WaitGroup
	)

	t.Cleanup(func() {
		mu.Lock()
		stopped = true
		mu.Unlock()

		answering.Wait()
	})

	o.host.ServeGuest(id, guestagentstate.Port, func(conn net.Conn) {
		mu.Lock()
		if stopped {
			mu.Unlock()

			_ = conn.Close()

			return
		}

		answering.Add(1)
		mu.Unlock()

		defer answering.Done()
		defer conn.Close()

		// ITS ERROR IS THE ASKER'S CLOSE: what the test asserts is what the show says.
		if err := guestagentstate.Reply(t.Context(), conn, func(context.Context) guestagentstate.Answer {
			return answer()
		}); err != nil {
			return
		}
	})
}

// A WORKSPACE'S SHOW SAYS WHAT ITS AGENT IS DOING, AS ITS GUEST REPORTS IT (#1324): through
// the real edge, relay, wire and node, a guest that serves no state is shown unknown with
// the reason, never as an agent that is not running, and one that answers is shown in its
// words, labelled the guest's.
func TestAWorkspacesShowSaysWhatItsAgentIsDoing(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	_, _, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "agent-state", "--wait",
		"--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || created.State != string(workspace.StateRunning) {
		t.Fatalf("ws new printed %s", printed)
	}

	show := func() apiwire.AgentState {
		t.Helper()

		printed, err := wsRun(t, env, "show", created.ID, "--json")
		if err != nil {
			t.Fatalf("ws show: %v\n%s", err, printed)
		}

		var shown api.WorkspaceResponse
		if err := json.Unmarshal([]byte(printed), &shown); err != nil || shown.Agent == nil {
			t.Fatalf("ws show printed no agent: %s", printed)
		}

		return *shown.Agent
	}

	// A GUEST SERVING NO STATE: unknown, and why.
	if got := show(); got.Read != apiwire.AgentUnknown || got.Why != apiwire.AgentWhyNoService ||
		got.ReportedBy != apiwire.AgentReportedByGuest || got.Session != "" || got.State != "" {
		t.Fatalf("a guest serving no state is shown %+v", got)
	}

	o.serveAgentState(t, created.ID, func() guestagentstate.Answer {
		return guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateFinished,
			Event: guestagentstate.EventStop, At: "2026-12-02T09:30:00Z"}
	})

	// ANSWERED, ONCE THE LAST READ IS NO LONGER SHARED.
	waitUntil(t, "the guest's answer was shown", func() bool { return show().Read == apiwire.AgentRead })

	want := apiwire.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, Session: "up",
		State: "finished", Event: "Stop", At: "2026-12-02T09:30:00Z"}
	if got := show(); got != want {
		t.Errorf("the agent is shown %+v, want %+v", got, want)
	}

	printed, err = wsRun(t, env, "show", created.ID)
	if err != nil || !strings.Contains(printed, "agent:       its session is up; finished responding") ||
		!strings.Contains(printed, "as its guest reports it") {
		t.Errorf("ws show: %v\n%s", err, printed)
	}
}
