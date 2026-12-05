package guest

import (
	"errors"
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
		"too long":        {`["` + strings.Repeat("unparsed", maxPersistList) + `"]`, "bytes, over"},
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

// failingWriter takes its first n bytes and refuses the rest, as a /run that fills does.
type failingWriter struct {
	n       int
	written strings.Builder
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.written.Len()+len(p) > w.n {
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

		for _, e := range entries {
			o := agentguest.PersistOutcome{Entry: e, Reason: agentguest.PersistLinked}
			out = append(out, o)
			report(o)
		}

		return out, nil
	}

	w := &failingWriter{n: len("persisted .aws/sso\n")}
	env := cli.Env{Stdout: w, Stderr: io.Discard}

	err := homePersist(env, []string{"--entries", `[".aws/sso",".kube",".docker"]`, "--account-home", "/home/runner"})
	if err == nil || !strings.Contains(err.Error(), "what became of .kube could not be said") {
		t.Fatalf("homePersist = %v, want the run failed naming .kube", err)
	}

	if got := w.written.String(); got != "persisted .aws/sso\n" {
		t.Errorf("the run wrote %q, want the first line alone and nothing after the one it could not", got)
	}
}
