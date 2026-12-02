package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestclone"
)

func TestARequestTheGuestDoesNotReadIsRecordedRefusedAndClonesNothing(t *testing.T) {
	t.Parallel()

	for name, stdin := range map[string]string{
		"a ref git would read as an option": `{"repository":"acme/api","ref":"--upload-pack=x"}`,
		"a field the request has not":       `{"repository":"acme/api","ref":"main","url":"https://elsewhere"}`,
		"past its bound":                    `{"repository":"acme/api","ref":"` + strings.Repeat("a", 5000) + `"}`,
	} {
		dir := filepath.Join(t.TempDir(), "clone")
		checkout := t.TempDir()

		var stderr bytes.Buffer

		env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &stderr, Stdin: strings.NewReader(stdin)}
		if err := Run(t.Context(), env, []string{"clone", "run", "--checkout", checkout, "--dir", dir}); err != nil {
			t.Fatalf("%s: the run failed (%v), and it fails only when it cannot record an outcome", name, err)
		}

		got, err := guestclone.ReadOutcome(dir)
		if err != nil || got != (guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.Failed}) {
			t.Errorf("%s: recorded %+v, %v; want refused failed", name, got, err)
		}

		if !strings.Contains(stderr.String(), "nothing is cloned") {
			t.Errorf("%s: the run did not say it cloned nothing: %s", name, stderr.String())
		}
	}
}

func TestAForkRequestTheGuestDoesNotReadIsRecordedRefusedAndCopiesNothing(t *testing.T) {
	t.Parallel()

	for name, stdin := range map[string]string{
		"a branch git would read as an option": `{"branch":"--upload-pack=x"}`,
		"a commit, not a branch":               `{"branch":"` + strings.Repeat("a", 40) + `"}`,
		"a field the request has not":          `{"branch":"b","view":"/elsewhere"}`,
	} {
		dir := filepath.Join(t.TempDir(), "clone")

		var stderr bytes.Buffer

		env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &stderr, Stdin: strings.NewReader(stdin)}
		if err := Run(t.Context(), env, []string{"clone", "fork", "--view", t.TempDir(), "--checkout", t.TempDir(),
			"--dir", dir}); err != nil {
			t.Fatalf("%s: the run failed (%v), and it fails only when it cannot record an outcome", name, err)
		}

		got, err := guestclone.ReadOutcome(dir)
		if err != nil || got != (guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.Failed}) {
			t.Errorf("%s: recorded %+v, %v; want refused failed", name, got, err)
		}

		if !strings.Contains(stderr.String(), "nothing is copied") {
			t.Errorf("%s: the run did not say it copied nothing: %s", name, stderr.String())
		}
	}
}

// A FORK'S RUN RECORDS WHAT ITS COPY ANSWERED: a view that is not there is unreadable.
func TestAForkRunRecordsItsCopysOutcome(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "clone")

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader(`{"branch":"b"}`)}
	if err := Run(t.Context(), env, []string{"clone", "fork", "--view", filepath.Join(t.TempDir(), "absent"),
		"--checkout", t.TempDir(), "--dir", dir}); err != nil {
		t.Fatal(err)
	}

	got, err := guestclone.ReadOutcome(dir)
	if err != nil || got != (guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.ViewUnreadable}) {
		t.Errorf("recorded %+v, %v; want refused for a view that could not be read", got, err)
	}
}

func TestAForkRunNamesItsViewAndCheckoutAndReadsStdin(t *testing.T) {
	t.Parallel()

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("{}")}

	for _, args := range [][]string{{"--checkout", t.TempDir()}, {"--view", t.TempDir()}} {
		if err := Run(t.Context(), env, append([]string{"clone", "fork"}, args...)); err == nil ||
			!strings.Contains(err.Error(), "--view and --checkout") {
			t.Errorf("a fork run given only %v = %v, want it refused", args, err)
		}
	}

	env.Stdin = nil
	if err := Run(t.Context(), env, []string{"clone", "fork", "--view", t.TempDir(), "--checkout",
		t.TempDir()}); err == nil || !strings.Contains(err.Error(), "stdin") {
		t.Errorf("a fork run with no stdin = %v, want it refused for stdin", err)
	}
}

func TestACloneRunNamesItsCheckoutAndReadsStdin(t *testing.T) {
	t.Parallel()

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("{}")}
	if err := Run(t.Context(), env, []string{"clone", "run"}); err == nil ||
		!strings.Contains(err.Error(), "--checkout") {
		t.Errorf("a run naming no checkout = %v, want it refused for --checkout", err)
	}

	env.Stdin = nil
	if err := Run(t.Context(), env, []string{"clone", "run", "--checkout", t.TempDir()}); err == nil ||
		!strings.Contains(err.Error(), "stdin") {
		t.Errorf("a run with no stdin = %v, want it refused for stdin", err)
	}

	if err := Run(t.Context(), env, []string{"clone"}); err == nil || !strings.Contains(err.Error(), "<run|fork|outcome|serve>") {
		t.Errorf("billet guest clone = %v, want its usage", err)
	}
}

// THE OUTCOME RECORDED IS SAID AS THE STATUS SERVICE WOULD SAY IT: pending for none, the
// state of one, and an error, never pending, for a record that cannot be read.
func TestACloneOutcomeIsSaidAsTheServiceWouldSayIt(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "clone")

	state := func() (string, error) {
		var stdout bytes.Buffer

		err := Run(t.Context(), cli.Env{Stdout: &stdout, Stderr: &bytes.Buffer{}},
			[]string{"clone", "outcome", "--dir", dir})

		return strings.TrimSpace(stdout.String()), err
	}

	if got, err := state(); err != nil || got != "pending" {
		t.Errorf("no outcome recorded reads as %q, %v; want pending", got, err)
	}

	if err := guestclone.WriteOutcome(dir, guestclone.Outcome{State: guestclone.Refused,
		Reason: guestclone.ViewUnsafe}); err != nil {
		t.Fatal(err)
	}

	if got, err := state(); err != nil || got != "refused" {
		t.Errorf("a refusal recorded reads as %q, %v; want refused", got, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "outcome.json"), []byte("not an outcome\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := state(); err == nil || got == "pending" {
		t.Errorf("a record that cannot be read reads as %q, %v; want an error", got, err)
	}
}
