//go:build unix

package fleetops

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/webauth"
)

// keysCreateChild names the configuration a re-executed test binary makes a key
// under, and so that it is the child; signalChild asks a child to report what a
// process it starts inherits.
const (
	keysCreateChild = "BILLET_TEST_KEYS_CREATE_CONFIG"
	signalChild     = "BILLET_TEST_BROKEN_PIPES_EXEC"
)

// A KEY'S CREATION SURVIVES A CLOSED STREAM (#1108): with stdout's reader gone the
// command fails naming the key to revoke, and with stderr's reader gone the key
// still reaches stdout. Without the signal policy either write ends the process
// with SIGPIPE, after the key is committed and before either recovery runs. Each
// runs in a child process, where the standard streams are real descriptors.
func TestAKeysCreationSurvivesAClosedStream(t *testing.T) {
	if os.Getenv(signalChild) != "" {
		// A SHELL THIS PROCESS STARTS sends itself SIGPIPE: under the default
		// disposition it ends there, and only an ignored one, inherited across exec,
		// lets it say it lived.
		cli.ReportBrokenPipes()
		out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", "kill -PIPE $$; echo lived").Output()
		// THE SHELL'S OWN END, said in one word: only its death by SIGPIPE is the
		// default disposition, never a shell that failed to start or died otherwise.
		status, signaled := pipeDeath(err)
		switch {
		case signaled:
			_, _ = os.Stdout.WriteString("died of SIGPIPE")
		case len(out) > 0:
			_, _ = os.Stdout.Write(out)
		default:
			_, _ = os.Stdout.WriteString("ended otherwise: " + status)
		}
		os.Exit(0)
	}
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
		case closed == "stderr":
			// THE KEY ITSELF, proved against the ledger by its hash and never printed.
			key := strings.TrimSpace(other.String())
			_, err := ledgerOf(t, cfg).ApplicationKeyByHash(t.Context(), webauth.HashOf(key))
			if runErr != nil || err != nil {
				t.Errorf("stderr closed: %v; the %d bytes on stdout are a key the ledger holds: %v", runErr,
					len(key), err)
			}
		}
	}

	// AND NOTHING THIS PROCESS STARTS INHERITS AN IGNORED SIGPIPE.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAKeysCreationSurvivesAClosedStream$")
	cmd.Env = append(os.Environ(), signalChild+"=1")
	out, err := cmd.Output()
	if err != nil || string(out) != "died of SIGPIPE" {
		t.Errorf("a shell started after ReportBrokenPipes: %q, %v; want it to die of SIGPIPE, as one that did not "+
			"inherit an ignored SIGPIPE does", out, err)
	}
}

// pipeDeath says a process's end was death by SIGPIPE, and how it ended
// otherwise.
func pipeDeath(err error) (string, bool) {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return fmt.Sprint(err), false
	}
	ws, ok := exit.Sys().(syscall.WaitStatus)

	return exit.String(), ok && ws.Signaled() && ws.Signal() == syscall.SIGPIPE
}
