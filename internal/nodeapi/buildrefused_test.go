package nodeapi

import (
	"fmt"
	"strings"
	"testing"
)

// WHAT AN UNFIT BUILD'S RESOLVER REFUSED IS AN UNFIT HOLD'S ALONE, BOUNDED, AND NAMES (#1513):
// a held or a waiting one names none; past MaxHoldRefused, a name twice, or one a resolver does
// not keep as itself is refused, quoting none of them.
func TestAnUnfitHoldsRefusedNamesAreHeldToTheirRules(t *testing.T) {
	t.Parallel()

	nine := make([]string, MaxHoldRefused+1)
	for i := range nine {
		nine[i] = fmt.Sprintf("n%d.example", i)
	}

	unfit := func(names ...string) GoldenHold {
		return GoldenHold{State: HoldUnfit, Reason: UnfitBuild, Refused: names}
	}

	for name, c := range map[string]struct {
		hold GoldenHold
		ok   bool
	}{
		"unfit, naming one":            {unfit("production.cloudfront.docker.com"), true},
		"unfit, the most it names":     {unfit(nine[:MaxHoldRefused]...), true},
		"unfit, a lower bound":         {GoldenHold{State: HoldUnfit, Reason: UnfitTimedOut, RefusedIncomplete: true}, true},
		"unfit, past the bound":        {unfit(nine...), false},
		"unfit, one twice":             {unfit("a.example", "a.example"), false},
		"unfit, a wildcard":            {unfit("*.docker.com"), false},
		"unfit, upper case":            {unfit("A.example"), false},
		"unfit, a control byte":        {unfit("a\x1b[2J.example"), false},
		"unfit, an empty name":         {unfit(""), false},
		"unfit, a name past its bound": {unfit(strings.Repeat("a", 254)), false},
		"held, naming one":             {GoldenHold{State: HoldHeld, Refused: []string{"a.example"}}, false},
		"not yet, naming one":          {GoldenHold{State: HoldNotYet, Refused: []string{"a.example"}}, false},
		"not yet, a lower bound":       {GoldenHold{State: HoldNotYet, RefusedIncomplete: true}, false},
	} {
		err := c.hold.Check()
		if (err == nil) != c.ok {
			t.Errorf("%s: Check = %v, want ok %t", name, err, c.ok)
		}

		if err != nil && (strings.Contains(err.Error(), "example") || strings.Contains(err.Error(), "docker")) {
			t.Errorf("%s: the refusal quotes what it refused: %v", name, err)
		}
	}
}
