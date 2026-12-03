package guest

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// THE SERVICE READS WHAT THE HOOKS WRITE: a record `billet guest agent report` made is
// answered in its state, event and time, and an account that cannot be read makes the
// session unknown, never down.
func TestTheAgentsStateServiceReadsWhatItsHooksWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	at := time.Date(2026, 12, 2, 9, 30, 15, 250, time.UTC)

	if err := writeAgentState(dir, "finished", strings.NewReader(`{"hook_event_name":"Stop","message":"done"}`),
		at); err != nil {
		t.Fatal(err)
	}

	got := agentAnswer(agentStartConfig{user: "billet-no-such-account", tmux: "/bin/false", state: dir})(t.Context())

	want := guestagentstate.Answer{Session: guestagentstate.SessionUnknown, State: guestagentstate.StateFinished,
		Event: guestagentstate.EventStop, At: "2026-12-02T09:30:15Z"}
	if got != want {
		t.Errorf("the service answered %+v, want %+v", got, want)
	}

	if err := got.Check(); err != nil {
		t.Errorf("the service's answer is one Check refuses: %v", err)
	}

	empty := agentAnswer(agentStartConfig{user: "billet-no-such-account", tmux: "/bin/false", state: t.TempDir()})
	if got := empty(t.Context()); got.State != guestagentstate.StateNone || got.Event != "" || got.At != "" {
		t.Errorf("no record answered %+v, want state none and nothing else", got)
	}
}
