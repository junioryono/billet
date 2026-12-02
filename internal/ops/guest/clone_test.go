package guest

import (
	"bytes"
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

	if err := Run(t.Context(), env, []string{"clone"}); err == nil || !strings.Contains(err.Error(), "<run|serve>") {
		t.Errorf("billet guest clone = %v, want its usage", err)
	}
}
