package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A SHOW SAYS WHAT A WORKSPACE'S AGENT IS DOING AS ITS GUEST'S WORD, says why it is unknown
// when it is, and quotes anything outside the closed sets rather than printing it bare.
func TestAShowSaysWhatItsAgentIsDoingAsItsGuestsWord(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		agent apiwire.AgentState
		says  []string
		not   []string
	}{
		"finished": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "finished",
			Event: "Stop", At: "2026-12-02T09:30:00Z"},
			says: []string{"its session is up", "finished responding", `hook "Stop"`, `"2026-12-02T09:30:00Z"`,
				"as its guest reports it"}},
		"none started": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "down", State: "none"},
			says: []string{"no session of it is running", "no record of its hooks is present", "as its guest reports it"},
			not:  []string{"hook \""}},
		"an older node": {agent: apiwire.AgentState{Read: apiwire.AgentUnknown, Why: apiwire.AgentWhyNodeTooOld},
			says: []string{"unknown:", "upgrades the node"}, not: []string{"not running", "as its guest reports it"}},
		"words outside the sets": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up\nforged: yes",
			State: "idle"}, says: []string{`"up\nforged: yes"`, `"idle"`}, not: []string{"\nforged"}},
		// #1391: AN AGENT ITS SUPERVISOR SAW END, how it ended and what becomes of it.
		"restarting": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "restarting", State: "none",
			Exit: "crashed", Restarts: 2},
			says: []string{"ended unexpectedly", "is being started again on its conversation (restart 2 of 5)",
				"had not reported finishing", "as its guest reports it"},
			not: []string{"not started again", "no record of its hooks"}},
		"restarting, its ended agent finished": {agent: apiwire.AgentState{Read: apiwire.AgentRead,
			Session: "restarting", State: "finished", Event: "Stop", At: "2026-12-04T09:00:00Z", Exit: "crashed",
			Restarts: 1},
			says: []string{"is being started again", "the agent that ended had finished responding before it ended"}},
		"up again": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "working", Restarts: 2},
			says: []string{"its session is up (started again 2 times in a row after it ended unexpectedly)"}},
		"exited by its owner": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited",
			State: "finished", Exit: "deliberate"},
			says: []string{"exited by its own choice", "is not started again", "`billet ws agent start <workspace>` starts it " +
				"again on its conversation", "finished responding"}, not: []string{"times in a row", "systemctl"}},
		// #1462: THE LAST START ITS OWNER ASKED, and what became of it, its words outside the set quoted.
		"an owner's start under way": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none",
			StartRequest: strings.Repeat("5e", 16), StartOutcome: "starting"},
			says: []string{"its last start asked is still being carried out"}},
		"an owner's start that ended": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited",
			State: "none", Exit: "crashed", StartRequest: strings.Repeat("5e", 16), StartOutcome: "ended"},
			says: []string{"its last start asked ended as it started"}},
		"an owner's start outside the set": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up",
			State: "none", StartRequest: strings.Repeat("5e", 16), StartOutcome: "done\nforged"},
			says: []string{`"done\nforged"`}, not: []string{"\nforged"}},
		"no owner's start": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none"},
			not: []string{"last start"}},
		"exited past its limit": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited", State: "none",
			Exit: "unknown", Restarts: 5},
			says: []string{"could not tell", "is not started again (it was started again 5 times in a row)"}},
		"an exit outside the set": {agent: apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited",
			State: "none", Exit: "eaten\nforged"}, says: []string{`"eaten\nforged"`}, not: []string{"\nforged"}},
	} {
		got := describeAgent(c.agent)

		for _, want := range c.says {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q does not say %q", name, got, want)
			}
		}

		for _, refused := range c.not {
			if strings.Contains(got, refused) {
				t.Errorf("%s: %q says %q", name, got, refused)
			}
		}
	}

	var out bytes.Buffer
	if err := printWorkspace(&out, apiwire.WorkspaceResponse{ID: "w", Name: "n", Agent: &apiwire.AgentState{
		Read: apiwire.AgentRead, Session: "up", State: "working"}}, false); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out.String(), "  agent:       its session is up; working, as its guest reports it\n") {
		t.Errorf("the show names no agent:\n%s", out.String())
	}

	out.Reset()
	if err := printWorkspace(&out, apiwire.WorkspaceResponse{ID: "w", Name: "n"}, false); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(out.String(), "agent:") {
		t.Errorf("a show with no agent names one:\n%s", out.String())
	}
}
