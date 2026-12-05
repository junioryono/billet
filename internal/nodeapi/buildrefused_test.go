package nodeapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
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

// AN APPLICATION'S REGISTRIES' HOSTS ARE ITS DECLARATION'S AND EXACT NAMES (#1513): carried
// only for a declaration naming registries, each one name written as itself and once, and
// with its list within a build's bound; none is a poll's or a capture's, and is whole.
func TestAnApplicationsRegistryHostsAreHeldToTheirRules(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  registries: [docker-hub]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	named := func(hosts ...string) GoldenApplication {
		a := agApplication(t)
		a.Declaration, a.RegistryHosts = string(raw), hosts

		return a
	}

	many := make([]string, 300)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example", i)
	}

	for name, c := range map[string]struct {
		app GoldenApplication
		ok  bool
	}{
		"named, its hosts":            {named("registry-1.docker.io", "auth.docker.io"), true},
		"named, none (a poll's)":      {named(), true},
		"named, a wildcard":           {named("*.docker.com"), false},
		"named, an address":           {named("203.0.113.7/32"), false},
		"named, a name in upper case": {named("Registry-1.docker.io"), false},
		"named, one twice":            {named("auth.docker.io", "auth.docker.io"), false},
		"named, past a build's bound": {named(many...), false},
		"none named, a host carried": {func() GoldenApplication {
			a := agApplication(t)
			a.RegistryHosts = []string{"auth.docker.io"}

			return a
		}(), false},
	} {
		err := c.app.Check()
		if (err == nil) != c.ok {
			t.Errorf("%s: Check = %v, want ok %t", name, err, c.ok)
		}

		if err != nil && strings.Contains(err.Error(), "docker") {
			t.Errorf("%s: the refusal quotes a host: %v", name, err)
		}
	}
}
