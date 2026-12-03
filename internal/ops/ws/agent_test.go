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
