//go:build unix

package fleetops

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

// keysCreateChild names the configuration a re-executed test binary makes a key
// under, and so that it is the child.
const keysCreateChild = "BILLET_TEST_KEYS_CREATE_CONFIG"

// A KEY'S CREATION SURVIVES A CLOSED STREAM (#1108): with stdout's reader gone the
// command fails naming the key to revoke, and with stderr's reader gone the key
// still reaches stdout. Without the signal policy either write ends the process
// with SIGPIPE, after the key is committed and before either recovery runs. Each
// runs in a child process, where the standard streams are real descriptors.
func TestAKeysCreationSurvivesAClosedStream(t *testing.T) {
	if cfg := os.Getenv(keysCreateChild); cfg != "" {
		env := cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: os.Stdin, Getenv: os.Getenv}
		if err := runApplications(t.Context(), env, []string{"keys", "create", "backend", "--scopes",
			"browser:sessions", "--config", cfg}, acmeOwner); err != nil {
			// THE COMMAND'S OWN ANSWER goes where cmd/billet's main sends it: stderr.
			_, _ = os.Stderr.WriteString("billet: " + err.Error() + "\n")
			os.Exit(3)
		}
		os.Exit(0)
	}

	cfg := writeJobsConfig(t, t.TempDir())
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	for _, closed := range []string{"stdout", "stderr"} {
		// A PIPE WHOSE READER HAS GONE: every write to it is a broken pipe.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}

		var other bytes.Buffer
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAKeysCreationSurvivesAClosedStream$")
		cmd.Env = append(os.Environ(), keysCreateChild+"="+cfg)
		if closed == "stdout" {
			cmd.Stdout, cmd.Stderr = w, &other
		} else {
			cmd.Stdout, cmd.Stderr = &other, w
		}
		runErr := cmd.Run()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		var exit *exec.ExitError
		switch {
		case closed == "stdout" && (!errors.As(runErr, &exit) || exit.ExitCode() != 3 ||
			!strings.Contains(other.String(), "could not be written out") ||
			!strings.Contains(other.String(), "keys revoke")):
			t.Errorf("stdout closed: %v, stderr %q; want the command's failure naming the key to revoke", runErr,
				other.String())
		case closed == "stderr" && (runErr != nil || !strings.HasPrefix(other.String(), "bak_")):
			t.Errorf("stderr closed: %v, stdout %q; want the key on stdout", runErr, other.String())
		}
	}
}
