package workspacectl

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A DECLARATION'S REGISTRIES ARE ADMITTED WITHIN THE CEILING (#1513), as its listed hosts are:
// a ceiling adding the package managers' hosts covers Docker Hub's and not ECR Public's, a
// list covers a registry only by covering each of its hosts, and the refusal names the
// registry and the host; what is admitted records them.
func TestADeclarationsRegistriesAreAdmittedWithinTheCeiling(t *testing.T) {
	t.Parallel()

	declaring := func(registries string) string {
		return strings.Replace(appDeclaration, "  egress: [registry.npmjs.org]\n",
			"  egress: [registry.npmjs.org]\n  registries: "+registries+"\n", 1)
	}

	ecr, _ := config.RegistryHosts(config.RegistryECRPublic)

	for name, c := range map[string]struct {
		registries string
		shape      func(*config.WorkspaceNetwork)
		want       string
	}{
		"docker hub under a list lacking it": {"[docker-hub]", nil,
			"build.registries' docker-hub reaches registry-1.docker.io, which server.workspaces.network.egress does " +
				"not: allow it, or turn on its package_managers"},
		"docker hub under the package managers": {"[docker-hub]", func(n *config.WorkspaceNetwork) {
			on := true
			n.Level, n.PackageManagers = config.EgressLimited, &on
		}, ""},
		"docker hub under the package managers and a deny list": {"[docker-hub]", func(n *config.WorkspaceNetwork) {
			on := true
			n.Level, n.PackageManagers, n.Deny = config.EgressLimited, &on, []string{"203.0.113.7/32"}
		}, "build.registries' docker-hub reaches registry-1.docker.io, which server.workspaces.network.egress " +
			"does not: allow it"},
		"ecr public under the package managers": {"[ecr-public]", func(n *config.WorkspaceNetwork) {
			on := true
			n.Level, n.PackageManagers = config.EgressLimited, &on
		}, "build.registries' ecr-public reaches public.ecr.aws, which server.workspaces.network.egress does not: allow it"},
		"ecr public under a list naming its hosts": {"[ecr-public]", func(n *config.WorkspaceNetwork) {
			n.Egress.Allow = append(n.Egress.Allow, ecr...)
		}, ""},
		"every registry under full": {"[docker-hub, ghcr, quay, ecr-public]", func(n *config.WorkspaceNetwork) {
			n.Egress.Allow, n.Level = []string{}, config.EgressFull
		}, ""},
	} {
		h := newNetworkHarness(t, ceiling)
		if c.shape != nil {
			c.shape(h.cfg.Network)
		}

		h.declares(declaring(c.registries))

		req := appRequest()
		req.RepositoryID = netRepoID

		admitted, err := admitDeclaration(t.Context(), h.cfg, h.access, req, "v1")

		switch {
		case c.want != "":
			// THE WHOLE REFUSAL TO ITS END: a hint ECR Public's has none of would be past it.
			if !errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.HasSuffix(fmt.Sprint(err), "build.egress: "+c.want) {
				t.Errorf("%s: admitDeclaration = %v, want ErrWorkspaceRefused saying %q", name, err, c.want)
			}
		case err != nil:
			t.Errorf("%s: admitDeclaration = %v, want admitted", name, err)
		default:
			spec, err := goldenspec.Decode([]byte(admitted.Application))
			if err != nil || len(spec.Build.Registries) == 0 {
				t.Errorf("%s: the admitted application records %v (%v), want its registries", name,
					spec.Build.Registries, err)
			}
		}
	}
}

// A BUILD'S FAILURE NAMES WHAT ITS RESOLVER REFUSED WITHIN WHAT A GOLDEN'S DETAIL KEEPS: names
// are added whole while they and what would follow them fit, and the rest counted, so nothing
// is cut through a name or a rune and a last name that fits exactly is named; a lower bound
// says so; a record that could not be read says that, never nothing; and a name that could
// carry a token is withheld and counted. Every hold here is one its wire carries.
func TestAnUnfitBuildsDetailFitsWhatAGoldenKeeps(t *testing.T) {
	t.Parallel()

	long := make([]string, nodeapi.MaxHoldRefused)
	for i := range long {
		long[i] = fmt.Sprintf("%d%s.example", i, strings.Repeat("a", 240))
	}

	const prefix = "its guest refused at its hold: build; its build's resolver refused "

	// name is a legal name of n bytes beginning with c.
	name := func(c string, n int) string { return c + strings.Repeat("x", n-len(c)-len(".example")) + ".example" }

	// EXACT FIT: three names whose detail is 512 bytes with nothing after the last; and the same
	// with a fourth after it, which then leaves no room for the third's tail.
	a := name("a", 200)
	b := name("b", 200)
	c := name("c", maxGoldenDetail-len(prefix)-len(a)-len(b)-2*len(", "))

	unfit := func(names []string, incomplete bool) nodeapi.GoldenHold {
		return nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, Refused: names,
			RefusedIncomplete: incomplete}
	}

	for name, tc := range map[string]struct {
		hold        nodeapi.GoldenHold
		bearers     []string
		unaccounted bool
		want        string
	}{
		"nothing refused": {nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitWarm}, nil, false,
			"its guest refused at its hold: warm"},
		"a record that could not be read": {unfit(nil, true), nil, false,
			"its guest refused at its hold: build; what its build's resolver refused it could not be read"},
		"a registry's host": {nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitTimedOut,
			Refused: []string{"cdn01.quay.io"}}, nil, false,
			"its guest refused at its hold: timed_out; its build's resolver refused cdn01.quay.io " +
				"(build.registries' quay reaches it)"},
		"a lower bound": {unfit([]string{"a.example"}, true), nil, false, prefix + "a.example, and perhaps more"},
		"eight long names, a lower bound": {unfit(long, true), nil, false,
			prefix + long[0] + "; and 7 more, at least"},
		"eight long names, all of them": {unfit(long, false), nil, false, prefix + long[0] + "; and 7 more"},
		"a last name that fits exactly": {unfit([]string{a, b, c}, false), nil, false,
			prefix + a + ", " + b + ", " + c},
		"a last name a byte too long": {unfit([]string{a, b, "z" + c}, false), nil, false,
			prefix + a + ", " + b + "; and 1 more"},
		"a list that fits only without what follows its last name": {unfit([]string{a, b, c, "d.example"}, false),
			nil, false, prefix + a + ", " + b + "; and 2 more"},
		"a name holding the build's token's body, lower-cased": {unfit([]string{"xabcdef12.attacker.example",
			"a.example"}, false), []string{"ghs_ABCDEF12"}, false, prefix + "a.example; and 1 more"},
		"a name holding another's token's body": {unfit([]string{"xabcdef12.attacker.example"}, false),
			[]string{"ghs_QQQQQQQQ"}, false, prefix + "xabcdef12.attacker.example"},
		"a name shaped as a token": {unfit([]string{"github_pat_x.example"}, false), nil, false,
			"its guest refused at its hold: build; its build's resolver refused 1 name it does not quote, since it " +
				"could carry a token"},
		"another controller's token handed to the build": {unfit([]string{"production.cloudfront.docker.com",
			"a.example", "b.example"}, false), nil, true,
			prefix + "production.cloudfront.docker.com (build.registries' docker-hub reaches it); and 2 more"},
	} {
		if err := tc.hold.Check(); err != nil {
			t.Fatalf("%s: the hold is none its wire carries: %v", name, err)
		}

		got := unfitDetail(tc.hold, tc.bearers, tc.unaccounted)
		if got != tc.want {
			t.Errorf("%s: detail = %q, want %q", name, got, tc.want)
		}

		if len(got) > maxGoldenDetail || !utf8.ValidString(got) {
			t.Errorf("%s: detail is %d bytes, past %d, or not UTF-8", name, len(got), maxGoldenDetail)
		}
	}

	if len(prefix+a+", "+b+", "+c) != maxGoldenDetail || len(c) > 253 {
		t.Fatalf("the exact case is %d bytes, not %d, or its last name %d bytes", len(prefix+a+", "+b+", "+c),
			maxGoldenDetail, len(c))
	}
}
