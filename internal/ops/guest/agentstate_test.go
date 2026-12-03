package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestagentstate"
)

// cgroupWith is a cgroup directory whose events file says events.
func cgroupWith(t *testing.T, events string) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	return dir
}

// THE SERVICE READS WHAT THE HOOKS WRITE: a record `billet guest agent report` made is
// answered in its state, event and time, beside the session its unit's cgroup proves.
func TestTheAgentsStateServiceReadsWhatItsHooksWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	at := time.Date(2026, 12, 2, 9, 30, 15, 250, time.UTC)

	if err := writeAgentState(dir, "finished", strings.NewReader(`{"hook_event_name":"Stop","message":"done"}`),
		at); err != nil {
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

	empty := agentAnswer(agentServeConfig{state: t.TempDir(), cgroup: filepath.Join(t.TempDir(), "gone")})
	if got := empty(t.Context()); got != (guestagentstate.Answer{Session: guestagentstate.SessionDown,
		State: guestagentstate.StateNone}) {
		t.Errorf("no record and no unit answered %+v, want down and none", got)
	}
}

// A SESSION IS UP OR DOWN ONLY AS THE KERNEL SAYS: its unit's cgroup populated or not, or
// no such cgroup; a cgroup whose events cannot be read, or say anything else, is unknown,
// never down.
func TestAnAgentsSessionIsWhatItsUnitsCgroupSays(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		cgroup func(*testing.T) string
		want   guestagentstate.Session
	}{
		"populated": {cgroup: func(t *testing.T) string { return cgroupWith(t, "populated 1\nfrozen 0\n") },
			want: guestagentstate.SessionUp},
		"emptied": {cgroup: func(t *testing.T) string { return cgroupWith(t, "populated 0\nfrozen 0\n") },
			want: guestagentstate.SessionDown},
		"no such cgroup": {cgroup: func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") },
			want: guestagentstate.SessionDown},
		"a cgroup without its events": {cgroup: func(t *testing.T) string { return t.TempDir() },
			want: guestagentstate.SessionUnknown},
		"no populated line": {cgroup: func(t *testing.T) string { return cgroupWith(t, "frozen 0\n") },
			want: guestagentstate.SessionUnknown},
		"populated twice": {cgroup: func(t *testing.T) string { return cgroupWith(t, "populated 0\npopulated 1\n") },
			want: guestagentstate.SessionUnknown},
		"a value outside 0 and 1": {cgroup: func(t *testing.T) string { return cgroupWith(t, "populated yes\n") },
			want: guestagentstate.SessionUnknown},
		"past its bound": {cgroup: func(t *testing.T) string {
			return cgroupWith(t, "populated 1\n"+strings.Repeat("x", maxCgroupEvents))
		}, want: guestagentstate.SessionUnknown},
	} {
		if got := agentSessionOf(c.cgroup(t)); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// AN AGENT'S START CLEARS AN EARLIER SESSION'S RECORD before anything else of it runs, and
// removes the name it is given, never what a link there names.
func TestAnAgentsStartClearsAnEarlierRecord(t *testing.T) {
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

	cleared := strings.Index(body, "os.Remove(filepath.Join(c.state, agentRecord))")
	running := strings.Index(body, "agentRunning(ctx, c, account, environment)")
	started := strings.Index(body, "startAndWatch(c,")

	if cleared < 0 || running < 0 || started < 0 || cleared < running || cleared > started {
		t.Errorf("agentStart clears the record at %d, want after the running check (%d) and before the start (%d)",
			cleared, running, started)
	}
}
