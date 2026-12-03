package workspace

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A WORKSPACE'S LEVEL IS WITHIN ITS CEILING'S OR REFUSED (#1320): a level past the ceiling's,
// the package managers' hosts the ceiling adds none of, an entry a limited ceiling does not
// cover; and under a full ceiling every list is covered, its preview ports still held to it.
func TestALevelIsHeldToItsCeiling(t *testing.T) {
	t.Parallel()

	limited := Network{Allow: []string{"*.example.com"}, PreviewPorts: []uint16{3000}, Level: config.EgressLimited,
		PackageManagers: true}
	legacy := Network{Allow: []string{"*.example.com"}, PreviewPorts: []uint16{3000}}
	full := Network{Allow: []string{}, PreviewPorts: []uint16{3000}, Level: config.EgressFull}

	for name, c := range map[string]struct {
		n, ceiling Network
		want       string
	}{
		"none under limited":            {Network{Level: config.EgressNone, Allow: []string{}}, limited, ""},
		"limited under full":            {Network{Level: config.EgressLimited, Allow: []string{"any.org"}}, full, ""},
		"packages under full":           {Network{Level: config.EgressLimited, PackageManagers: true}, full, ""},
		"full under full":               {Network{Level: config.EgressFull}, full, ""},
		"a legacy list under limited":   {Network{Allow: []string{"a.example.com"}}, limited, ""},
		"full under limited":            {Network{Level: config.EgressFull}, limited, "reaches further than"},
		"full under a legacy list":      {Network{Level: config.EgressFull}, legacy, "reaches further than"},
		"limited under none":            {Network{Level: config.EgressLimited}, Network{Level: config.EgressNone}, "reaches further than"},
		"packages under a legacy list":  {Network{Level: config.EgressLimited, PackageManagers: true}, legacy, "package_managers"},
		"an entry a limited list lacks": {Network{Allow: []string{"other.org"}}, limited, "reaches what"},
		"a port full does not name":     {Network{Level: config.EgressNone, PreviewPorts: []uint16{8080}}, full, "preview port 8080"},
	} {
		err := c.n.Within(c.ceiling)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: answered %v, want a refusal saying %q", name, err, c.want)
		}
	}
}

// EACH LEVEL'S START IS ITS OWN (#1320): full asks for no list, its node reaching every public
// destination and the agents' hosts with it; none, only the agents' hosts; limited, its list,
// the package managers' hosts when asked and the agents' hosts, each once.
func TestEachLevelsStartIsItsOwn(t *testing.T) {
	t.Parallel()

	claude := []config.ImageComponent{config.ComponentClaudeCode}
	agents := config.AgentHosts(config.ComponentClaudeCode)

	// A LIST BESIDE FULL IS NEVER SENT: full asks its node for every public destination alone.
	got, allowances, err := Network{Level: config.EgressFull, Allow: []string{"stray.example.com"}}.Effective(claude,
		nil)
	if err != nil || len(got.Allow) != 0 || got.Level != config.EgressFull || len(allowances) != 1 ||
		!slices.Equal(allowances[0].Covered, agents) {
		t.Errorf("full started as %+v, %+v (%v), want no list and the agent reached through it", got, allowances, err)
	}

	got, _, err = Network{Level: config.EgressNone, Allow: []string{}}.Effective(claude, nil)
	if err != nil || !slices.Equal(got.Allow, agents) {
		t.Errorf("none started with %v (%v), want the agent's hosts alone", got.Allow, err)
	}

	got, _, err = Network{Level: config.EgressLimited, Allow: []string{"registry.npmjs.org", "a.example.com"},
		PackageManagers: true}.Effective(claude, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := slices.Concat([]string{"registry.npmjs.org", "a.example.com"}, agents)
	for _, h := range config.PackageHosts() {
		if !slices.Contains(want, h) {
			want = append(want, h)
		}
	}

	if !slices.Equal(got.Allow, want) {
		t.Errorf("limited with the package managers started with %v, want %v", got.Allow, want)
	}

	// A LIST FROM BEFORE LEVELS ADDS NO PACKAGE MANAGER'S HOST, nor does limited without them.
	for _, n := range []Network{{Allow: []string{"a.example.com"}}, {Level: config.EgressLimited,
		Allow: []string{"a.example.com"}}} {
		got, _, err := n.Effective(nil, nil)
		if err != nil || !slices.Equal(got.Allow, []string{"a.example.com"}) {
			t.Errorf("%+v started with %v (%v), want its own list alone", n, got.Allow, err)
		}
	}
}

// A NETWORK WRITTEN BEFORE LEVELS ENCODES AS IT DID (#1320), and one that names a level reads
// back as written; one recorded with a list under full, or the package managers under none, is
// a record this cannot read as it says.
func TestALevelIsRecordedOnlyWhereItIsNamed(t *testing.T) {
	t.Parallel()

	raw, err := Network{Allow: []string{"a.example.com"}, PreviewPorts: []uint16{3000}}.Encode()
	if err != nil || raw != `{"allow":["a.example.com"],"preview_ports":[3000]}` {
		t.Errorf("a network with no level encodes as %s (%v), want what it always did", raw, err)
	}

	for _, n := range []Network{
		{Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressFull},
		{Allow: []string{"a.example.com"}, PreviewPorts: []uint16{}, Level: config.EgressLimited, PackageManagers: true},
		{Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressNone},
	} {
		raw, err := n.Encode()
		if err != nil {
			t.Fatal(err)
		}

		back, err := ParseNetwork(raw)
		if err != nil || back.Level != n.Level || back.PackageManagers != n.PackageManagers ||
			!slices.Equal(back.Allow, n.Allow) {
			t.Errorf("%s read back as %+v (%v), want %+v", raw, back, err, n)
		}
	}

	for _, raw := range []string{
		`{"allow":["a.example.com"],"preview_ports":[],"level":"full"}`,
		`{"allow":[],"preview_ports":[],"level":"none","package_managers":true}`,
		`{"allow":[],"preview_ports":[],"level":"open"}`,
	} {
		if n, err := ParseNetwork(raw); err == nil {
			t.Errorf("%s read as %+v, want refused", raw, n)
		}
	}
}
