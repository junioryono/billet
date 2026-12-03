package guest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// A HOOK'S SESSION IS READ STRICTLY, AND NOTHING ELSE OF IT DECIDES: a session named twice, or
// spelled otherwise, cannot be told and records unknown; a message of another type is left
// out, so the session beside it still decides, its own recorded and another's recording
// nothing.
func TestAHooksSessionIsReadStrictlyAndAloneDecides(t *testing.T) {
	t.Parallel()

	other := "11111111-2222-4333-8444-555555555555"
	a := agentAttempt{id: strings.Repeat("ab", 16), conversation: conversation}

	for name, c := range map[string]struct {
		input string
		want  guestagentstate.State
	}{
		"a session named twice": {`{"hook_event_name":"Stop","session_id":"` + other + `","session_id":"` +
			conversation + `"}`, guestagentstate.StateUnknown},
		"a session spelled otherwise": {`{"hook_event_name":"Stop","SESSION_ID":"` + conversation + `"}`,
			guestagentstate.StateUnknown},
		"its own, beside a message that is no string": {`{"hook_event_name":"Stop","message":{"x":1},` +
			`"session_id":"` + conversation + `"}`, guestagentstate.StateFinished},
		"another's, beside a message that is no string": {`{"hook_event_name":"Stop","message":{"x":1},` +
			`"session_id":"` + other + `"}`, guestagentstate.StateWorking},
		"two objects": {`{"session_id":"` + conversation + `"}{}`, guestagentstate.StateUnknown},
	} {
		dir := t.TempDir()

		// WHAT WAS RECORDED BEFORE, which a hook of another session leaves as it was.
		if err := writeAgentState(dir, "working", a, hook("UserPromptSubmit", conversation), time.Now()); err != nil {
			t.Fatal(err)
		}

		err := writeAgentState(dir, "finished", a, strings.NewReader(c.input), time.Now())
		if c.want == guestagentstate.StateWorking && !errors.Is(err, errOtherSession) {
			t.Errorf("%s: another session's hook answered %v, want errOtherSession", name, err)
		}

		if got := guestagentstate.ReadRecord(filepath.Join(dir, recordName(a.id))); got.State != c.want {
			t.Errorf("%s: recorded %+v, want %s", name, got, c.want)
		}
	}
}

// failingReader is a hook's input that cannot be read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("the input could not be read") }

// AN INPUT THAT CANNOT BE READ RECORDS UNKNOWN UNDER ITS ATTEMPT, as the record says it, never
// a record malformed into unknown: the replacement is decoded as the hooks wrote it.
func TestAnUnreadableHookInputRecordsUnknownUnderItsAttempt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	a := agentAttempt{id: strings.Repeat("ab", 16), conversation: conversation}

	if err := writeAgentState(dir, "working", a, hook("UserPromptSubmit", conversation), time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentState(dir, "finished", a, failingReader{}, time.Now()); err != nil {
		t.Fatalf("an unreadable input failed the hook: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, recordName(a.id)))
	if err != nil {
		t.Fatal(err)
	}

	var got agentState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("the replacement is not a record: %v (%q)", err, raw)
	}

	if got.State != string(guestagentstate.StateUnknown) || got.Attempt != a.id || got.Event != "" ||
		got.Session != "" {
		t.Errorf("an unreadable input recorded %+v, want unknown under attempt %s and nothing else", got, a.id)
	}

	if rec := guestagentstate.ReadRecord(filepath.Join(dir, recordName(a.id))); rec.State !=
		guestagentstate.StateUnknown {
		t.Errorf("the service reads %+v, want unknown", rec)
	}
}
