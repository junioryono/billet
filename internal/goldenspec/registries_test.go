package goldenspec

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// withRegistries is theApplication with its build naming registries, given as written.
func withRegistries(t *testing.T, registries string) string {
	t.Helper()

	const egress = "  egress: [registry.npmjs.org, proxy.golang.org]\n"
	if !strings.Contains(theApplication, egress) {
		t.Fatalf("the declaration holds no %q", egress)
	}

	return strings.Replace(theApplication, egress, egress+"  registries: "+registries+"\n", 1)
}

// A BUILD NAMING REGISTRIES REACHES THEIR HOSTS beside its own list (#1513), each once, and
// its encoding carries them and reads back.
func TestABuildsRegistriesReachTheirHosts(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(withRegistries(t, "[docker-hub, ghcr]")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if !slices.Equal(s.Build.Registries, []config.Registry{config.RegistryDockerHub, config.RegistryGHCR}) {
		t.Fatalf("build.registries reads %v", s.Build.Registries)
	}

	docker, _ := config.RegistryHosts(config.RegistryDockerHub)
	ghcr, _ := config.RegistryHosts(config.RegistryGHCR)
	want := slices.Concat([]string{"registry.npmjs.org", "proxy.golang.org"}, docker, ghcr)

	if got := s.Build.Hosts(); !slices.Equal(got, want) {
		t.Fatalf("Hosts = %v, want %v", got, want)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(enc), `"egress":["registry.npmjs.org","proxy.golang.org"],"registries":["docker-hub","ghcr"]}`) {
		t.Fatalf("the encoding does not carry the registries as written: %s", enc)
	}

	back, err := Decode(enc)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if !slices.Equal(back.Build.Hosts(), want) {
		t.Fatalf("read back, Hosts = %v", back.Build.Hosts())
	}
}

// A DECLARATION NAMING NO REGISTRY ENCODES AS ONE DID BEFORE THEY WERE: every golden recorded
// before #1513 reads back as its canonical bytes.
func TestABuildWithoutRegistriesEncodesAsBefore(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	const build = `"build":{"warm_up":["bin/golden-warm-up","--seed"],"timeout":1800000000000,` +
		`"egress":["registry.npmjs.org","proxy.golang.org"]},`
	if !strings.Contains(string(enc), build) || strings.Contains(string(enc), "registries") {
		t.Fatalf("the encoding of a build with no registries changed: %s", enc)
	}

	if s.Build.Registries != nil || !slices.Equal(s.Build.Hosts(), s.Build.Egress) {
		t.Fatalf("a build with no registries reads %v, reaching %v", s.Build.Registries, s.Build.Hosts())
	}

	// AN EMPTY LIST IS NONE, and encodes as none.
	empty, err := Parse([]byte(withRegistries(t, "[]")))
	if err != nil {
		t.Fatal(err)
	}

	again, err := empty.Encode()
	if err != nil || !bytes.Equal(again, enc) {
		t.Fatalf("an empty registries encodes as %s (%v), want %s", again, err, enc)
	}
}

// A HOST THE BUILD'S OWN LIST REACHES ALREADY IS NOT LISTED AGAIN: by name, or by a
// wildcard above it.
func TestARegistrysHostListedAlreadyIsNotAddedAgain(t *testing.T) {
	t.Parallel()

	b := Build{Egress: []string{"ghcr.io", "*.githubusercontent.com"},
		Registries: []config.Registry{config.RegistryGHCR}}
	if got := b.Hosts(); !slices.Equal(got, []string{"ghcr.io", "*.githubusercontent.com"}) {
		t.Fatalf("Hosts = %v, want the list alone", got)
	}
}

// EVERY REGISTRY A BUILD NAMES IS ONE BILLET NAMES, ONCE, WRITTEN AS A LIST, and a refusal
// says which.
func TestABuildsRegistriesAreHeldToTheirRules(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ registries, want string }{
		"one billet does not name": {"[docker-hub, mcr]", `"mcr" is no registry billet names; it names docker-hub, ghcr, quay, ecr-public`},
		"one in another case":      {"[Docker-Hub]", `"Docker-Hub" is no registry`},
		"one twice":                {"[ghcr, quay, ghcr]", "build.registries names ghcr twice"},
		"a word, not a list":       {"docker-hub", "cannot unmarshal !!str `docker-hub` into []string"},
		"a null in the list":       {"[docker-hub, null]", "null"},
		"a number":                 {"[1]", `"1" is no registry`},
		"more than there are":      {"[docker-hub, ghcr, quay, ecr-public, docker-hub]", "names 5 registries, and there are 4"},
	} {
		_, err := Parse([]byte(withRegistries(t, tc.registries)))
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Parse = %v, want a refusal saying %q", name, err, tc.want)
		}
	}

	// AN ENCODING NAMING ONE IS REFUSED WHEN READ, as every rule is.
	s, err := Parse([]byte(withRegistries(t, "[quay]")))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	for name, raw := range map[string]string{
		"an unknown registry": strings.Replace(string(enc), `"registries":["quay"]`, `"registries":["mcr"]`, 1),
		"an empty list":       strings.Replace(string(enc), `"registries":["quay"]`, `"registries":[]`, 1),
	} {
		if raw == string(enc) {
			t.Fatalf("%s: the encoding holds no registries to change: %s", name, enc)
		}

		_, err := Decode([]byte(raw))
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: Decode = %v, want ErrRefused", name, err)
		}

		if name == "an unknown registry" && !strings.Contains(fmt.Sprint(err), `"mcr" is no registry`) {
			t.Errorf("%s: Decode = %v, want it refused for its registry", name, err)
		}
	}
}

// A BUILD'S LIST AND ITS REGISTRIES' HOSTS TOGETHER FIT A NODE'S BOUND: a list a node takes
// A BUILD'S LIST AND ITS REGISTRIES' HOSTS TOGETHER FIT A NODE'S BOUND AT ITS ADMISSION: a list
// a node takes whole is refused once the registries' hosts would take it past. A reader holds
// no such bound, since a later billet may name more of a registry's hosts: a recorded
// declaration past it still reads.
func TestABuildsRegistriesCountAgainstItsBoundAtAdmission(t *testing.T) {
	t.Parallel()

	names := make([]string, config.MaxEgressEntries)
	for i := range names {
		names[i] = fmt.Sprintf("h%d.example", i)
	}

	raw := strings.Replace(withRegistries(t, "[ecr-public]"), "  egress: [registry.npmjs.org, proxy.golang.org]\n",
		"  egress: ["+strings.Join(names, ", ")+"]\n", 1)

	_, err := Parse([]byte(raw))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "come to 258 entries, past the 256") {
		t.Fatalf("a full list with a registry: Parse = %v, want its count refused", err)
	}

	if err := checkReach(Build{Egress: names}); err != nil {
		t.Fatalf("a full list with no registries: %v", err)
	}

	// THE SAME BUILD, RECORDED: a reader's Check holds its names, never its reach.
	recorded := Build{Egress: names, Registries: []config.Registry{config.RegistryECRPublic},
		Timeout: DefaultBuildTimeout}
	if errs := checkRegistries(recorded); len(errs) != 0 {
		t.Fatalf("a recorded build past the bound: %v, want it read", errs)
	}
}
