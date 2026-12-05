package nodeapi

import (
	"encoding/json"
	"testing"
)

// AN OWNER'S START'S STREAM KINDS ARE PUBLISHED BYTES (#1462): a node at VersionAgentStart reads
// these opens as written, so the literals are pinned here, not only the constants both ends share.
func TestTheAgentStartStreamsKindsArePinned(t *testing.T) {
	t.Parallel()

	for kind, payload := range map[StreamKind]string{
		StreamWorkspaceAgentStart:   `{"kind":"workspace-agent-start","compute":"c1"}`,
		StreamWorkspaceAgentRestart: `{"kind":"workspace-agent-restart","compute":"c1"}`,
	} {
		var open StreamOpen
		if err := json.Unmarshal([]byte(payload), &open); err != nil {
			t.Fatal(err)
		}

		if open.Kind != kind || open.Compute != "c1" {
			t.Errorf("the open %s decodes as %+v", payload, open)
		}

		out, err := json.Marshal(StreamOpen{Kind: kind, Compute: "c1"})
		if err != nil || string(out) != payload {
			t.Errorf("an agent's start open encodes as %s (%v), want %s", out, err, payload)
		}

		if StreamClass(kind) != ChannelInteractive {
			t.Errorf("%s is opened on the %s channel, want interactive", kind, StreamClass(kind))
		}
	}
}
