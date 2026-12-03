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

// cgroupWith is a unit's cgroup directory, beneath a slice that is a cgroup2 directory too,
// whose events file says events.
func cgroupWith(t *testing.T, events string) string {
	t.Helper()

	dir := filepath.Join(sliceDir(t), "unit.service")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	return dir
}

// sliceDir is a slice's cgroup2 directory: one that holds its own events.
func sliceDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	return dir
}

const conversation = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

// THE SERVICE READS WHAT THE HOOKS WRITE: a record the started agent's own session made is
// answered in its state, event and time, beside the session its unit's cgroup proves.
func TestTheAgentsStateServiceReadsWhatItsHooksWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	at := time.Date(2026, 12, 2, 9, 30, 15, 250, time.UTC)

	if err := writeAgentState(dir, "finished", conversation, strings.NewReader(
		`{"hook_event_name":"Stop","message":"done","session_id":"`+conversation+`"}`), at); err != nil {
		t.Fatal(err)
	}

	got := agentAnswer(agentServeConfig{state: dir, cgroup: cgroupWith(t, "populated 1\nfrozen 0\n")})(t.Context())

	want := guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateFinished,
		Event: guestagentstate.EventStop, At: "2026-12-02T09:30:15Z"}
	if got != want {
		t.Errorf("the service answered %+v, want %+v", got, want)
	}

	if err := got.Check(); err != nil {
		t.Errorf("the service's answer is one Check refuses: %v", err)
	}

	empty := agentAnswer(agentServeConfig{state: t.TempDir(), cgroup: filepath.Join(sliceDir(t), "gone.service")})
	if got := empty(t.Context()); got != (guestagentstate.Answer{Session: guestagentstate.SessionDown,
		State: guestagentstate.StateNone}) {
		t.Errorf("no record and no unit answered %+v, want down and none", got)
	}
}

// ONLY THE STARTED AGENT'S OWN SESSION IS RECORDED: the managed hooks run for every Claude
// Code in the guest, and another's finished must never read as the agent's. A start that
// named no conversation records any.
func TestOnlyTheStartedAgentsSessionIsRecorded(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)
	other := "11111111-2222-4333-8444-555555555555"

	for name, c := range map[string]struct {
		conversation, input string
		recorded            bool
	}{
		"the agent's own":          {conversation, `{"hook_event_name":"Stop","session_id":"` + conversation + `"}`, true},
		"another session's":        {conversation, `{"hook_event_name":"Stop","session_id":"` + other + `"}`, false},
		"one that names none":      {conversation, `{"hook_event_name":"Stop"}`, false},
		"one not shaped as an id":  {conversation, `{"hook_event_name":"Stop","session_id":"` + conversation + `x"}`, false},
		"no input at all":          {conversation, ``, false},
		"a start naming no one":    {"", `{"hook_event_name":"Stop","session_id":"` + other + `"}`, true},
		"a start naming no one, 2": {"", `{"hook_event_name":"Stop"}`, true},
	} {
		dir := t.TempDir()

		err := writeAgentState(dir, "finished", c.conversation, strings.NewReader(c.input), at)

		state, _, _ := guestagentstate.ReadRecord(filepath.Join(dir, agentRecord))

		switch {
		case c.recorded && (err != nil || state != guestagentstate.StateFinished):
			t.Errorf("%s: not recorded (%v, %s)", name, err, state)
		case !c.recorded && (!errors.Is(err, errOtherSession) || state != guestagentstate.StateNone):
			t.Errorf("%s: recorded (%v, %s)", name, err, state)
		}
	}
}

// A SESSION IS UP OR DOWN ONLY AS THE KERNEL SAYS: its unit's cgroup populated or not, or no
// such cgroup beneath a cgroup2 slice; a cgroup whose events cannot be read or say anything
// else, or a unit absent where no cgroup2 slice is, is unknown, never down.
func TestAnAgentsSessionIsWhatItsUnitsCgroupSays(t *testing.T) {
	t.Parallel()

	// The fixtures by kind: a unit's cgroup with these events; a unit absent beneath a cgroup2
	// slice; a unit absent beneath a directory that is no cgroup2 slice; no hierarchy at all;
	// a unit's cgroup without its events.
	const (
		withEvents = iota
		absentUnderSlice
		absentUnderPlainDir
		noHierarchy
		withoutEvents
	)

	for name, c := range map[string]struct {
		kind   int
		events string
		want   guestagentstate.Session
	}{
		"populated":                            {withEvents, "populated 1\nfrozen 0\n", guestagentstate.SessionUp},
		"emptied":                              {withEvents, "populated 0\nfrozen 0\n", guestagentstate.SessionDown},
		"no such cgroup beneath a slice":       {absentUnderSlice, "", guestagentstate.SessionDown},
		"a slice that is no cgroup2 directory": {absentUnderPlainDir, "", guestagentstate.SessionUnknown},
		"no slice, no hierarchy":               {noHierarchy, "", guestagentstate.SessionUnknown},
		"a cgroup without its events":          {withoutEvents, "", guestagentstate.SessionUnknown},
		"no populated line":                    {withEvents, "frozen 0\n", guestagentstate.SessionUnknown},
		"populated twice":                      {withEvents, "populated 0\npopulated 1\n", guestagentstate.SessionUnknown},
		"a malformed second populated":         {withEvents, "populated 1\npopulated\n", guestagentstate.SessionUnknown},
		"a value outside 0 and 1":              {withEvents, "populated yes\n", guestagentstate.SessionUnknown},
		"past its bound": {withEvents, "populated 1\n" + strings.Repeat("x", maxCgroupEvents),
			guestagentstate.SessionUnknown},
	} {
		var cgroup string

		switch c.kind {
		case withEvents:
			cgroup = cgroupWith(t, c.events)
		case absentUnderSlice:
			cgroup = filepath.Join(sliceDir(t), "gone.service")
		case absentUnderPlainDir:
			cgroup = filepath.Join(t.TempDir(), "gone.service")
		case noHierarchy:
			cgroup = filepath.Join(t.TempDir(), "system.slice", "gone.service")
		case withoutEvents:
			cgroup = filepath.Join(sliceDir(t), "unit.service")
			if err := os.Mkdir(cgroup, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		if got := agentSessionOf(cgroup); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// A START CLEARS AN EARLIER RECORD: the name is removed and never followed, an absent one is
// nothing to clear, and one that cannot be removed starts no agent.
func TestAStartClearsAnEarlierRecord(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	kept := filepath.Join(t.TempDir(), "kept.json")

	if err := os.WriteFile(kept, []byte(`{"state":"finished"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(kept, filepath.Join(dir, agentRecord)); err != nil {
		t.Fatal(err)
	}

	if err := clearRecord(dir); err != nil {
		t.Fatalf("clearRecord = %v", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, agentRecord)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("what a link in the record's place named was touched: %v", err)
	}

	if err := clearRecord(dir); err != nil {
		t.Errorf("clearing no record = %v", err)
	}

	stuck := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stuck, agentRecord, "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := clearRecord(stuck); err == nil {
		t.Error("a record that cannot be removed was answered cleared")
	}
}

// EVERY ATTEMPT OF A START CLEARS THE RECORD FIRST: the resume startAndWatch makes of a begin
// that ended goes through the same start function, which clears it before the session.
func TestEveryAttemptOfAStartClearsTheRecordFirst(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("agent.go")
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\nfunc agentStart(")
	if !found {
		t.Fatal("agent.go has no agentStart")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	_, attempt, found := strings.Cut(body, "startAndWatch(c, func(c agentStartConfig) error {")
	if !found {
		t.Fatal("agentStart passes startAndWatch no start function")
	}

	attempt, _, _ = strings.Cut(attempt, "}, func(c agentStartConfig) (bool, error) {")

	cleared, started := strings.Index(attempt, "clearRecord(c.state)"),
		strings.Index(attempt, "startAgentSession(ctx, c, account, environment)")
	if cleared < 0 || started < 0 || cleared > started {
		t.Errorf("the start function clears the record at %d, want before the session's start (%d)", cleared,
			started)
	}

	if strings.Count(body, "clearRecord(") != 1 {
		t.Error("agentStart clears the record outside the start function too, which its retry would skip")
	}
}
