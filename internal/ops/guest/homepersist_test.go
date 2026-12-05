package guest

import (
	"slices"
	"strings"
	"testing"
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
