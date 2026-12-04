package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
)

// THE AGENT'S START REFUSES WHILE ITS HOME IS SETTLED FOR A STOP, and only until the
// settle's deadline (#1316): a start queued at boot that runs after a settle answered never
// starts the writer again before the VMM is stopped, and a marker a refused removal left
// behind never keeps the agent down for good. Not parallel: it names the start's marker.
func TestAnAgentStartRefusesWhileItsHomeIsSettledForAStop(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "agent-settled")

	before := settledMarker
	settledMarker = marker

	t.Cleanup(func() { settledMarker = before })

	start := func() error {
		env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}

		run := t.TempDir()

		return agentStart(t.Context(), env, []string{"--checkout", t.TempDir(), "--name", "feature-x",
			"--claude", installedAgent(t), "--user", "nobody-billet-test", "--attempt",
			filepath.Join(run, "agent-attempt"), "--state", filepath.Join(run, "agent")})
	}

	// A SETTLE THAT FOUND NO AGENT, before this start queued at boot ran: the start it refuses
	// is owed, its deadline kept, so a refused removal starts the agent.
	deadline := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	if err := os.WriteFile(marker, []byte(deadline+" idle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ANSWERED DONE, never reaching its account (#1463): its unit stays active, for a refused
	// removal's reload, which a failed unit never could be.
	if err := start(); err != nil {
		t.Fatalf("a start while its home is settled for a stop answered %v, want it held back and done", err)
	}

	if raw, err := os.ReadFile(marker); err != nil || string(raw) != deadline+" owed\n" {
		t.Fatalf("the refused start left the marker %q (%v), want its start owed by %q", raw, err, deadline)
	}

	// PAST ITS DEADLINE: no stop is under way for that settle, and the start goes on to what
	// comes after (here, an account the test host does not have).
	if err := os.WriteFile(marker, []byte(strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	if err := start(); err == nil || strings.Contains(err.Error(), "settled for its VM's stop") ||
		!strings.Contains(err.Error(), "nobody-billet-test") {
		t.Fatalf("a start after the settle's deadline answered %v, want it to go on to its account", err)
	}

	// THE LAPSED MARKER IS CLEARED by the start it no longer held back.
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("a start past the settle's deadline left its marker (%v)", err)
	}

	// A MARKER THAT CANNOT BE LOOKED UP refuses, never taken as absent.

	if err := os.Symlink(marker, marker); err != nil {
		t.Fatal(err)
	}

	if err := start(); err == nil || !strings.Contains(err.Error(), "whether the home was settled") {
		t.Fatalf("a start whose marker could not be looked up answered %v, want it refused", err)
	}
}

// A RESTART A SETTLE HOLDS BACK ANSWERS ITS ASKER'S REQUEST BESIDE ITS RESTART, AND OWES THE SETTLE
// NOTHING (#1463): run as the unit's reload runs it, with the marker read under the start's own
// lock. Not parallel: it names the start's marker and who may write what it reads.
func TestARestartASettleHoldsBackAnswersItsAsker(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "agent-settled")

	before, roots := settledMarker, startRoots
	settledMarker, startRoots = marker, func(os.FileInfo) bool { return true }

	t.Cleanup(func() { settledMarker, startRoots = before, roots })

	run := t.TempDir()
	c := agentServeConfig{attempt: filepath.Join(run, "agent-attempt"), state: filepath.Join(run, "agent")}

	if err := os.MkdirAll(c.state, 0o700); err != nil {
		t.Fatal(err)
	}

	a := started(t, c)
	ticket := filepath.Join(run, "agent-restart")
	asked := agentRestart{Attempt: a.id, Request: strings.Repeat("cd", 16)}

	if err := writeRootRecord(ticket, asked); err != nil {
		t.Fatal(err)
	}

	const held = "4102444800 idle\n"
	if err := os.WriteFile(marker, []byte(held), 0o644); err != nil {
		t.Fatal(err)
	}

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}
	err := agentStart(t.Context(), env, []string{"--checkout", t.TempDir(), "--name", "feature-x",
		"--conversation", conversation, "--claude", installedAgent(t), "--user", "nobody-billet-test",
		"--attempt", c.attempt, "--state", c.state, "--restart", ticket})

	if err == nil || !strings.Contains(err.Error(), "its asker asks again") {
		t.Fatalf("a restart under a settle answered %v, want it held back for its asker", err)
	}

	answer, err := readRestart(heldPath(ticket), startRoots)
	if want := (agentRestart{Attempt: a.id, Request: asked.Request, Held: true}); err != nil || answer != want {
		t.Errorf("the held restart answered %+v (%v), want %+v", answer, err, want)
	}

	if raw, err := os.ReadFile(marker); err != nil || string(raw) != held {
		t.Errorf("the held restart left the marker %q (%v), want it as the settle wrote it, owing nothing", raw, err)
	}
}
