package nodeapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// THE AGENT'S STATE STREAM'S KIND IS PUBLISHED BYTES (#1324): a node at 78 reads this open
// as written, so the literal is pinned here, not only the constant both ends share.
func TestTheAgentStateStreamsKindIsPinned(t *testing.T) {
	t.Parallel()

	const payload = `{"kind":"workspace-agent","compute":"c1"}`

	var open StreamOpen
	if err := json.Unmarshal([]byte(payload), &open); err != nil {
		t.Fatal(err)
	}

	if open.Kind != StreamWorkspaceAgent || open.Compute != "c1" {
		t.Errorf("the v78 open %s decodes as %+v", payload, open)
	}

	out, err := json.Marshal(StreamOpen{Kind: StreamWorkspaceAgent, Compute: "c1"})
	if err != nil || string(out) != payload {
		t.Errorf("an agent's state open encodes as %s (%v), want %s", out, err, payload)
	}

	if VersionAgentState != 78 {
		t.Errorf("VersionAgentState is %d; its kind was published at 78", VersionAgentState)
	}
}

// A LAUNCH'S TASK IS ONE A SCHEDULED RUN MAY GIVE (#1321): a prompt beside a conversation it
// begins, within its bound, and a mode of the set only beside a prompt; none at all is none.
func TestALaunchsTaskIsOneAScheduledRunMayGive(t *testing.T) {
	t.Parallel()

	const conv = "550e8400-e29b-41d4-a716-446655440000"

	for name, c := range map[string]struct {
		conversation, prompt, mode string
		resume, ok                 bool
	}{
		"none":                      {ok: true},
		"a prompt":                  {conversation: conv, prompt: "do it", ok: true},
		"a prompt in a mode":        {conversation: conv, prompt: "do it", mode: AgentBypass, ok: true},
		"at its bound":              {conversation: conv, prompt: strings.Repeat("a", MaxAgentPrompt), ok: true},
		"past its bound":            {conversation: conv, prompt: strings.Repeat("a", MaxAgentPrompt+1)},
		"with no conversation":      {prompt: "do it"},
		"on a resumed conversation": {conversation: conv, prompt: "do it", resume: true},
		"a mode alone":              {conversation: conv, mode: AgentAcceptEdits},
		"a mode named default":      {conversation: conv, prompt: "do it", mode: "default"},
		"a NUL":                     {conversation: conv, prompt: "a\x00b"},
		"not UTF-8":                 {conversation: conv, prompt: "a\xffb"},
	} {
		if err := CheckAgentTask(c.conversation, c.resume, c.prompt, c.mode); (err == nil) != c.ok {
			t.Errorf("%s: CheckAgentTask = %v, want ok %t", name, err, c.ok)
		}
	}
}
