package guest

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
)

// THE LIST IS ONE JSON ARRAY OF PATHS THE RULE TAKES, as the host writes it, and nothing else:
// anything else links nothing. A list that does not parse is never quoted; one that parses is
// the operator's configuration, and the rule names the entry it refuses.
func TestAPersistListIsOneArrayTheRuleTakes(t *testing.T) {
	t.Parallel()

	got, err := parsePersistList(`[".aws/sso",".config/gcloud"]`)
	if err != nil || !slices.Equal(got, []string{".aws/sso", ".config/gcloud"}) {
		t.Fatalf("parsePersistList = %q, %v", got, err)
	}

	for name, tc := range map[string]struct{ raw, want string }{
		"empty":           {``, "not a JSON array"},
		"null":            {`null`, "not a JSON array"},
		"an object":       {`{"unparsed":1}`, "not a JSON array"},
		"not strings":     {`[1,2]`, "not a JSON array"},
		"two arrays":      {`[".aws/sso"]["unparsed"]`, "more than one array"},
		"trailing junk":   {`[".aws/sso"] unparsed`, "more than one array"},
		"a refused path":  {`["../x"]`, `".." component`},
		"a reserved path": {`[".ssh"]`, "billet sets itself"},
		"too long": {`["` + strings.Repeat("unparsed", maxPersistList) + `"]`,
			fmt.Sprintf("bytes, over %d", maxPersistList)},
	} {
		_, err := parsePersistList(tc.raw)

		switch {
		case err == nil || !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: %v, want a refusal saying %q", name, err, tc.want)
		case strings.Contains(err.Error(), "unparsed"):
			t.Errorf("%s: the refusal quotes what it could not read: %v", name, err)
		}
	}
}

// failingWriter refuses exactly its refuse'th write (from 1) and takes every other, as a /run
// that filled and then freed space would; writes counts every call.
type failingWriter struct {
	refuse, writes int
	written        strings.Builder
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.refuse {
		return 0, errors.New("no space left on device")
	}

	return w.written.Write(p)
}

// A LINE THE CLI COULD NOT WRITE IS A RUN THAT FAILED, naming its entry, and nothing is written
// after it: its start reads a run that said nothing of an entry as one whose outcome is
// unknown, never one that did nothing.
func TestALineThatCannotBeWrittenFailsTheRun(t *testing.T) {
	persist := persistHome
	t.Cleanup(func() { persistHome = persist })

	persistHome = func(_, _ string, entries []string, report func(agentguest.PersistOutcome)) (
		[]agentguest.PersistOutcome, error,
	) {
		var out []agentguest.PersistOutcome

		reasons := map[string]string{".npm": agentguest.PersistExists}

		for _, e := range entries {
			o := agentguest.PersistOutcome{Entry: e, Reason: cmp.Or(reasons[e], agentguest.PersistLinked)}
			out = append(out, o)
			report(o)
		}

		return out, nil
	}

	// THROUGH THE COMMAND'S OWN DISPATCH, as the start runs it.
	w := &failingWriter{refuse: 3}
	env := cli.Env{Stdout: w, Stderr: io.Discard}

	err := Run(t.Context(), env, []string{"home", "persist", "--entries", `[".aws/sso",".npm",".kube",".docker"]`,
		"--account-home", "/home/runner"})
	if err == nil || !strings.Contains(err.Error(), "what became of .kube could not be said") {
		t.Fatalf("billet guest home persist = %v, want the run failed naming .kube", err)
	}

	// EACH OUTCOME IN ITS OWN WORDS, and nothing written after the line that could not be, though
	// the writer would have taken it.
	if got := w.written.String(); got != "persisted .aws/sso\nnot persisted .npm: exists\n" || w.writes != 3 {
		t.Errorf("the run wrote %q in %d writes, want two lines and nothing after the third it could not", got,
			w.writes)
	}
}
