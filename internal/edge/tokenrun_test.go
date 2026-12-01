package edge

import (
	"strings"
	"testing"
)

// A RUN IS COUNTED NO FURTHER THAN ONE PAST A MINTED TOKEN'S LENGTH, so a value
// packed with prefixes inside one long run ("x" and bak_ sixteen thousand times,
// a 64 KiB field a guest's page can send) is read in linear time: counted to its
// end at every prefix it took 1.8 s of one core, against 3 ms counted so (measured
// on the development Mac, 2026-12-01).
func TestARunIsCountedOnlyAsFarAsTheRuleAsks(t *testing.T) {
	t.Parallel()

	if n := tokenRun(strings.Repeat("a", 4096)); n != mintedTokenChars+1 {
		t.Errorf("a run of 4096 counted to %d; want %d", n, mintedTokenChars+1)
	}
	if n := tokenRun(strings.Repeat("a", 43) + "."); n != mintedTokenChars {
		t.Errorf("a run of 43 counted to %d", n)
	}
	if holdsBilletToken("x" + strings.Repeat("bak_", 16000)) {
		t.Error("prefixes packed in one run, none a whole token, were taken for one")
	}
}
