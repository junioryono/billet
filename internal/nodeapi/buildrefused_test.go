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

// WHAT AN APPLICATION'S BUILD REACHES IS ITS DECLARATION'S (#1513): carried only for a
// declaration naming registries, beginning with its build.egress as written, each registry's
// host one name written as itself and once, and within a build's bound; none is a poll's or a
// capture's, and is whole.
func TestAnApplicationsBuildHostsAreHeldToTheirRules(t *testing.T) {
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

	withList, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  egress: [a.example]\n  registries: [docker-hub]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	listed, err := withList.Encode()
	if err != nil {
		t.Fatal(err)
	}

	named := func(hosts ...string) GoldenApplication {
		a := agApplication(t)
		a.Declaration, a.BuildHosts = string(raw), hosts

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
		"named, its list not first": {func() GoldenApplication {
			a := named("auth.docker.io")
			a.Declaration = string(listed)

			return a
		}(), false},
		"named, a host of its list again": {func() GoldenApplication {
			a := named("a.example", "a.example")
			a.Declaration = string(listed)

			return a
		}(), false},
		"named, its list first": {func() GoldenApplication {
			a := named("a.example", "auth.docker.io")
			a.Declaration = string(listed)

			return a
		}(), true},
		"none named, a host carried": {func() GoldenApplication {
			a := agApplication(t)
			a.BuildHosts = []string{"auth.docker.io"}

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

// THE WIRE A COMMAND CARRYING AN APPLICATION IS SENT AT (#1513): an application's build's, the
// wire that reads registries for a declaration naming them or a command carrying what they
// reach, and the newer for a declaration that does not read.
func TestAnApplicationsWireIsTheOneThatReadsIt(t *testing.T) {
	t.Parallel()

	plain := agApplication(t)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n  registries: [quay]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	named := agApplication(t)
	named.Declaration = string(raw)

	carrying := agApplication(t)
	carrying.BuildHosts = []string{"quay.io"}

	unread := agApplication(t)
	unread.Declaration = "{"

	for name, c := range map[string]struct {
		app  GoldenApplication
		want int
	}{
		"none named":         {plain, VersionApplicationStarts},
		"registries named":   {named, VersionBuildRegistries},
		"carrying a reach":   {carrying, VersionBuildRegistries},
		"one that is unread": {unread, VersionBuildRegistries},
	} {
		if got := c.app.Wire(); got != c.want {
			t.Errorf("%s: Wire = %d, want %d", name, got, c.want)
		}
	}
}
