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

		return agentStart(t.Context(), env, []string{"--checkout", t.TempDir(), "--name", "feature-x",
			"--claude", installedAgent(t), "--user", "nobody-billet-test"})
	}

	if err := os.WriteFile(marker, []byte(strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	if err := start(); err == nil || !strings.Contains(err.Error(), "settled for its VM's stop") {
		t.Fatalf("a start while its home is settled for a stop answered %v, want it refused", err)
	}

	// PAST ITS DEADLINE: no stop is under way for that settle, and the start goes on to what
	// comes after (here, an account the test host does not have).
	if err := os.WriteFile(marker, []byte(strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	if err := start(); err != nil && strings.Contains(err.Error(), "settled for its VM's stop") {
		t.Fatalf("a start after the settle's deadline was refused for it: %v", err)
	}
}
