package guest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// THE SERVICE READS WHAT THE HOOKS WRITE: a record `billet guest agent report` made is
// answered in its state, event and time, beside the session the guest can prove.
func TestTheAgentsStateServiceReadsWhatItsHooksWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	at := time.Date(2026, 12, 2, 9, 30, 15, 250, time.UTC)

	if err := writeAgentState(dir, "finished", strings.NewReader(`{"hook_event_name":"Stop","message":"done"}`),
		at); err != nil {
		t.Fatal(err)
	}

	got := agentAnswer(agentStartConfig{user: "billet-no-such-account", tmux: "/bin/false", state: dir})(t.Context())

	want := guestagentstate.Answer{Session: guestagentstate.SessionDown, State: guestagentstate.StateFinished,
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

// A SESSION IS DOWN ONLY ON A PROOF: no socket of the agent's tmux server, or a list tmux
// answered without the agent's session; a socket there whose server cannot be asked, or any
// answer that is not a list, is unknown, never down.
func TestAnAgentsSessionIsDownOnlyOnAProof(t *testing.T) {
	t.Parallel()

	none := agentStartConfig{user: "billet-no-such-account", tmux: "/bin/false", state: t.TempDir()}
	if got := agentSessionOf(t.Context(), none); got != guestagentstate.SessionDown {
		t.Errorf("no socket: %s, want down", got)
	}

	// A SOCKET THERE, AND A SERVER THAT CANNOT BE ASKED (here its account cannot be read).
	there := agentStartConfig{user: "billet-no-such-account", tmux: "/bin/false", state: t.TempDir()}
	if err := os.WriteFile(filepath.Join(there.state, "tmux.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := agentSessionOf(t.Context(), there); got != guestagentstate.SessionUnknown {
		t.Errorf("a socket whose server cannot be asked: %s, want unknown", got)
	}

	for name, c := range map[string]struct {
		list []byte
		err  error
		want guestagentstate.Session
	}{
		"the agent's session":       {list: []byte("other\nbillet-agent\n"), want: guestagentstate.SessionUp},
		"its session without a end": {list: []byte("billet-agent"), want: guestagentstate.SessionUp},
		"a list without it":         {list: []byte("billet-agent-x\nbillet\n"), want: guestagentstate.SessionDown},
		"an empty list":             {list: nil, want: guestagentstate.SessionDown},
		"tmux answered an error":    {err: errors.New("exit status 1"), want: guestagentstate.SessionUnknown},
	} {
		if got := sessionFrom(c.list, c.err); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// A LIST PAST ITS BOUND IS KEPT TO IT, and said to be.
func TestACappedBufferSaysItWasOverrun(t *testing.T) {
	t.Parallel()

	b := &cappedBuffer{limit: 4}
	if n, err := b.Write([]byte("abcdef")); n != 6 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}

	if b.b.String() != "abcd" || !b.over {
		t.Errorf("kept %q, over %t", b.b.String(), b.over)
	}
}
