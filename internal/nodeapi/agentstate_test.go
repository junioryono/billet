package nodeapi

import (
	"encoding/json"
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
