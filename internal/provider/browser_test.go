package provider

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/egress"
)

// A BROWSER SESSION'S EGRESS IS A FULL WORKSPACE'S, AND NOTHING ELSE (#1469): every public
// destination, with or without a deny list, is a session's; no policy, an open one, a list,
// and a public one reaching a storage network are refused, each for its egress.
func TestABrowserSessionsEgressIsAFullWorkspacesAlone(t *testing.T) {
	t.Parallel()

	session := "fedcba9876543210fedcba9876543210"
	spec := func(p *egress.Policy) Spec {
		return Spec{
			Name: "billet-0123456789abcdef0123456789abcdef", Workload: WorkloadBrowser, Egress: p,
			Workspace: &WorkspaceSpec{WorkspaceID: session}, Browser: &BrowserSpec{SessionID: session},
		}
	}

	list, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	denied, err := egress.Public().WithDeny([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	storage, err := egress.Public().WithStorage([]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	for name, p := range map[string]*egress.Policy{"public": egress.Public(), "public with a deny list": denied} {
		if err := CheckBrowser(spec(p)); err != nil {
			t.Errorf("%s: CheckBrowser = %v, want it a session's", name, err)
		}
	}

	for name, p := range map[string]*egress.Policy{
		"no policy": nil, "open": egress.Observe(), "a list": list, "a storage network": storage,
	} {
		if err := CheckBrowser(spec(p)); err == nil || !strings.Contains(err.Error(), "not every public destination") {
			t.Errorf("%s: CheckBrowser = %v, want it refused for its egress", name, err)
		}
	}
}
