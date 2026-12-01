package config

import (
	"strings"
	"testing"
)

// A KMS KEY IS NAMED BY ONE KEY'S LITERAL ARN, in a partition whose endpoint billet
// derives for its region, and by nothing else.
func TestAKMSKeyIsNamedByOneKeysLiteralARN(t *testing.T) {
	t.Parallel()

	for _, good := range []string{
		"arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		"arn:aws:kms:eu-west-1:123456789012:key/mrk-1234abcd12ab34cd56ef1234567890ab",
		"arn:aws-us-gov:kms:us-gov-west-1:123456789012:key/1234abcd",
		"arn:aws-cn:kms:cn-north-1:123456789012:key/1234abcd",
	} {
		if !ValidKMSKeyARN(good) {
			t.Errorf("%q refused", good)
		}
	}

	for name, bad := range map[string]string{
		"an alias":                        "arn:aws:kms:us-west-2:000000000000:alias/billet",
		"a policy variable":               "arn:aws:kms:us-west-2:000000000000:key/${aws:username}",
		"a host in the region":            "arn:aws:kms:x@attacker.example/?:000000000000:key/1234abcd",
		"an account of letters":           "arn:aws:kms:us-west-2:00000000000a:key/1234abcd",
		"a short account":                 "arn:aws:kms:us-west-2:0000:key/1234abcd",
		"no key id":                       "arn:aws:kms:us-west-2:000000000000:key/",
		"another service":                 "arn:aws:s3:us-west-2:000000000000:key/1234abcd",
		"a partition billet derives none": "arn:aws-iso-e:kms:eu-isoe-west-1:000000000000:key/1234abcd",
		"an ISO region in aws":            "arn:aws:kms:us-iso-east-1:000000000000:key/1234abcd",
		"a China region in aws":           "arn:aws:kms:cn-north-1:000000000000:key/1234abcd",
		"a commercial region in aws-cn":   "arn:aws-cn:kms:us-west-2:000000000000:key/1234abcd",
		"a GovCloud region in aws":        "arn:aws:kms:us-gov-west-1:000000000000:key/1234abcd",
		"a made-up partition":             "arn:aws-x:kms:us-west-2:000000000000:key/1234abcd",
		"no partition, an ISO region":     "arn::kms:us-iso-east-1:000000000000:key/1234abcd",
		"a European Sovereign Cloud key":  "arn:aws:kms:eusc-de-east-1:000000000000:key/1234abcd",
		"its own partition":               "arn:aws-eusc:kms:eusc-de-east-1:000000000000:key/1234abcd",
		"too long":                        "arn:aws:kms:us-west-2:000000000000:key/" + strings.Repeat("a", 2048),
	} {
		if ValidKMSKeyARN(bad) {
			t.Errorf("%s: %q accepted", name, bad)
		}
	}
}
