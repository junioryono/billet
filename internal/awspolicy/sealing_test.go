package awspolicy

import (
	"slices"
	"strings"
	"testing"
)

const sealingKey = "arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"

// THE SEALING GRANT IS THE THREE OPERATIONS BILLET CALLS, ON EXACTLY ITS KEYS: nothing
// that describes, lists, disables, schedules the deletion of or deletes a key.
func TestTheSealingGrantIsThreeOperationsOnExactlyItsKeys(t *testing.T) {
	t.Parallel()

	other := strings.Replace(sealingKey, "1234abcd", "ffffffff", 1)

	p, err := Inputs{NoCompute: true, Sealing: &Sealing{KMSKeyARNs: []string{other, sealingKey, other}}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	var found []Statement

	for _, s := range p.Statement {
		for _, a := range s.Action {
			if strings.HasPrefix(a, "kms:") {
				found = append(found, s)

				break
			}
		}
	}

	if len(found) != 1 {
		t.Fatalf("%d statements grant kms actions, want one: %+v", len(found), p.Statement)
	}

	s := found[0]

	if want := []string{"kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey"}; !slices.Equal(s.Action, want) ||
		s.Effect != "Allow" {
		t.Errorf("the sealing grant is %s %v, want Allow %v", s.Effect, s.Action, want)
	}

	if want := []string{sealingKey, other}; !slices.Equal(s.Resource, []string{sealingKey, other}) &&
		!slices.Equal(s.Resource, []string{other, sealingKey}) {
		t.Errorf("the sealing grant names %v, want exactly %v", s.Resource, want)
	}
}

// A SEALING KEY THAT IS NOT ONE KMS KEY'S ARN IS REFUSED, as is a grant of no key.
func TestASealingKeyThatIsNotAKeysARNIsRefused(t *testing.T) {
	t.Parallel()

	for name, keys := range map[string][]string{
		"no key":            nil,
		"an alias":          {"alias/billet"},
		"an alias's ARN":    {"arn:aws:kms:us-west-2:000000000000:alias/billet"},
		"a wildcard":        {"arn:aws:kms:us-west-2:000000000000:key/*"},
		"another service":   {"arn:aws:s3:us-west-2:000000000000:key/x"},
		"another partition": {strings.Replace(sealingKey, "arn:aws:", "arn:aws-cn:", 1)},
		"no account":        {"arn:aws:kms:us-west-2::key/1234abcd"},
	} {
		if _, err := (Inputs{NoCompute: true, Sealing: &Sealing{KMSKeyARNs: keys}}).Build(); err == nil {
			t.Errorf("%s: built", name)
		}
	}

	// WHAT ONLY THE LITERAL-ARN RULE REFUSES, and says so.
	for name, key := range map[string]string{
		"a policy variable":     "arn:aws:kms:us-west-2:000000000000:key/${aws:username}",
		"an account of letters": "arn:aws:kms:us-west-2:00000000000a:key/1234abcd",
	} {
		if _, err := (Inputs{NoCompute: true, Sealing: &Sealing{KMSKeyARNs: []string{key}}}).Build(); err == nil ||
			!strings.Contains(err.Error(), "not one key's literal ARN") {
			t.Errorf("%s: %v, want it refused as not one key's literal ARN", name, err)
		}
	}
}
