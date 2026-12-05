package workspacectl

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/workspace"
)

const appCommit = "0123456789abcdef0123456789abcdef01234567"

// appDeclaration is an application's declaration within the test ceiling: its build reaches
// npm, and every workspace created from it reaches the example API and previews on 3000.
const appDeclaration = `version: 1
compose: {files: [compose.yaml], project: app}
build:
  egress: [registry.npmjs.org]
services:
  db: {class: warm, health: compose}
  api: {class: checkout, health: {http: "http://127.0.0.1:3000/healthz"}}
network:
  egress: [api.example.com]
  preview_ports: [3000]
`

func appRequest() alloc.GoldenBuildRequest {
	return alloc.GoldenBuildRequest{Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test"}
}

// declares makes the harness's repository hold declaration at appCommit.
func (h *networkHarness) declares(declaration string) {
	h.access.mu.Lock()
	defer h.access.mu.Unlock()

	h.access.golden = github.GoldenFile{RepositoryID: netRepoID, Repository: netRepository, Commit: appCommit,
		Raw: []byte(declaration), Found: true}
}

// A REPOSITORY'S DECLARATION IS READ AT THE REF ASKED AND HELD TO EVERY RULE (#518): what it
// gives a golden is its canonical encoding, the commit it was read at and the file's digest,
// and its network the golden's default when the request names none.
func TestADeclarationGivesItsGoldenWhatItDeclares(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	req := appRequest()
	req.RepositoryID = netRepoID

	admitted, err := admitDeclaration(t.Context(), h.cfg, h.access, req, "v1")
	if err != nil {
		t.Fatalf("admitDeclaration: %v", err)
	}

	spec, err := goldenspec.Parse([]byte(appDeclaration))
	if err != nil {
		t.Fatal(err)
	}

	want, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	switch {
	case admitted.Application != string(want):
		t.Errorf("the application recorded is %s, want %s", admitted.Application, want)
	case admitted.ApplicationCommit != appCommit:
		t.Errorf("the commit recorded is %q", admitted.ApplicationCommit)
	case admitted.ApplicationDigest != goldenspec.FileDigest([]byte(appDeclaration)):
		t.Errorf("the digest recorded is %q", admitted.ApplicationDigest)
	case admitted.Network == nil || !slices.Equal(admitted.Network.Allow, []string{"api.example.com"}) ||
		!slices.Equal(admitted.Network.PreviewPorts, []uint16{3000}):
		t.Errorf("the default network is %+v, want the declaration's", admitted.Network)
	}

	h.access.mu.Lock()
	refs := slices.Clone(h.access.refs)
	h.access.mu.Unlock()

	if !slices.Equal(refs, []string{"v1"}) {
		t.Errorf("the declaration was read at %q, want the ref asked", refs)
	}
}

// A DECLARATION THAT READS IS RECORDED WITH ITS GOLDEN (#518): admitted with the application
// it describes, at the commit it was read at, and recorded as the golden's.
func TestADeclaredApplicationIsAdmittedAndRecorded(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{Ref: "v1"})
	if err != nil || admitted.Application == "" || admitted.ApplicationCommit != appCommit {
		t.Errorf("AdmitGoldenBuild = %q at %q, %v, want the application admitted at its commit",
			admitted.Application, admitted.ApplicationCommit, err)
	}

	g, err := h.req.BuildGolden(t.Context(), appRequest(), DeclarationRead{Ref: "v1"})
	if err != nil || g.Application == "" || g.ApplicationCommit != appCommit {
		t.Errorf("BuildGolden = %+v, %v, want the application recorded", g, err)
	}
}

// WHAT A GOLDEN IS BUILT FROM IS WHAT WAS READ: a request bringing an application of its own,
// of a repository proved to hold none, leaves with none.
func TestARequestsOwnApplicationIsNeverKept(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	req := appRequest()
	req.Application, req.ApplicationCommit, req.ApplicationDigest = "{}", appCommit, "sha256:"+strings.Repeat("a", 64)

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, req, DeclarationRead{})
	if err != nil {
		t.Fatalf("AdmitGoldenBuild: %v", err)
	}

	if admitted.Application != "" || admitted.ApplicationCommit != "" || admitted.ApplicationDigest != "" {
		t.Errorf("a repository holding no declaration admitted application %q at %q (%q)", admitted.Application,
			admitted.ApplicationCommit, admitted.ApplicationDigest)
	}
}

// A REQUEST'S OWN NETWORK REPLACES THE DECLARATION'S WHOLE (#1013): nothing of the file's is
// merged into it.
func TestARequestsNetworkReplacesTheDeclarations(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	req := appRequest()
	req.RepositoryID = netRepoID
	req.Network = &workspace.Network{Allow: []string{"registry.npmjs.org"}}

	admitted, err := admitDeclaration(t.Context(), h.cfg, h.access, req, "")
	if err != nil {
		t.Fatalf("admitDeclaration: %v", err)
	}

	if !slices.Equal(admitted.Network.Allow, []string{"registry.npmjs.org"}) || len(admitted.Network.PreviewPorts) != 0 {
		t.Errorf("the network is %+v, want the request's alone", admitted.Network)
	}

	if admitted.Application == "" {
		t.Error("the declaration was not recorded beside the request's network")
	}
}

// WHAT A DECLARATION ASKS IS HELD TO THE CONFIGURATION: the build's egress and the default
// network each within server.workspaces.network, and a declaration the rules refuse refused.
func TestADeclarationIsHeldToTheConfiguration(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		declaration, want string
	}{
		"a build reaching past the ceiling": {strings.Replace(appDeclaration, "egress: [registry.npmjs.org]",
			"egress: [evil.example.org]", 1), "build.egress"},
		"a default network past the ceiling": {strings.Replace(appDeclaration, "egress: [api.example.com]",
			"egress: [evil.example.org]", 1), "the golden's default"},
		"a preview port past the ceiling": {strings.Replace(appDeclaration, "preview_ports: [3000]",
			"preview_ports: [8080]", 1), "the golden's default"},
		"a declaration the rules refuse": {strings.Replace(appDeclaration, "version: 1", "version: 2", 1),
			"version is 2"},
	} {
		h := newNetworkHarness(t, ceiling)
		h.declares(c.declaration)

		_, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{})
		if !errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.Contains(fmt.Sprint(err), c.want) {
			t.Errorf("%s: AdmitGoldenBuild = %v, want ErrWorkspaceRefused naming %q", name, err, c.want)
		}
	}

	// A BUILD'S EGRESS PAST THE CEILING IS REFUSED THOUGH THE REQUEST NAMES ITS OWN NETWORK:
	// the request replaces the default network, never what the build may reach.
	h := newNetworkHarness(t, ceiling)
	h.declares(strings.Replace(appDeclaration, "egress: [registry.npmjs.org]", "egress: [evil.example.org]", 1))

	req := appRequest()
	req.Network = &workspace.Network{Allow: []string{"registry.npmjs.org"}}

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, req, DeclarationRead{}); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "build.egress") {
		t.Errorf("a build reaching past the ceiling beside a request's network = %v, want it refused for its egress", err)
	}

	// AND SO IS A DECLARED NETWORK PAST IT: it is recorded within the application either way.
	h = newNetworkHarness(t, ceiling)
	h.declares(strings.Replace(appDeclaration, "preview_ports: [3000]", "preview_ports: [8080]", 1))

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, req, DeclarationRead{}); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "the golden's default") {
		t.Errorf("a declared network past the ceiling beside a request's network = %v", err)
	}
}

// A REPOSITORY WITHOUT A DECLARATION BUILDS A GOLDEN OF ITS IMAGE ALONE, as one always did;
// a ref names where a declaration is read, so a ref with none there is refused; and what
// GitHub could not answer, or answered of another repository, refuses the build.
func TestADeclarationThatIsNotThereIsAnswered(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{})
	if err != nil || admitted.Application != "" || admitted.ApplicationCommit != "" || admitted.Network != nil {
		t.Errorf("a repository with no declaration admitted %+v, %v, want a golden of its image alone", admitted, err)
	}

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{Ref: "v1"}); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "a ref names where") {
		t.Errorf("a ref with no declaration = %v, want it refused", err)
	}

	couldNotTell := errors.New("github: GitHub did not answer in full")

	h = newNetworkHarness(t, ceiling)
	h.access.goldenErr = couldNotTell

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{}); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !errors.Is(err, couldNotTell) {
		t.Errorf("a read GitHub could not answer = %v, want it refused, carrying GitHub's answer", err)
	}

	h = newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)
	h.access.golden.RepositoryID = netRepoID + 1

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{}); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "ask again") {
		t.Errorf("a declaration read from another repository = %v, want it refused", err)
	}
}

// A BUILD'S LIST IS GIVEN NO CODING AGENT'S HOSTS, so it is admitted to a node's whole bound
// within the ceiling (#1230), never held to a workspace's.
func TestABuildsListTakesANodesWholeBound(t *testing.T) {
	t.Parallel()

	names := make([]string, config.MaxEgressEntries)
	for i := range names {
		names[i] = fmt.Sprintf("b%03d.example.com", i)
	}

	h := newNetworkHarness(t, ceiling)
	h.declares(strings.Replace(appDeclaration, "  egress: [registry.npmjs.org]\n",
		"  egress: ["+strings.Join(names, ", ")+"]\n", 1))

	req := appRequest()
	req.RepositoryID = netRepoID

	admitted, err := admitDeclaration(t.Context(), h.cfg, h.access, req, "v1")
	if err != nil {
		t.Fatalf("a build listing %d hosts within the ceiling was refused: %v", len(names), err)
	}

	spec, err := goldenspec.Decode([]byte(admitted.Application))
	if err != nil || !slices.Equal(spec.Build.Egress, names) {
		t.Errorf("the build admitted lists %d hosts (%v), want all %d asked", len(spec.Build.Egress), err, len(names))
	}
}

// A DECLARED BUILD UNDER A FULL CEILING IS REFUSED A NETWORK EVERY WORKSPACE IS REFUSED (#1320),
// at admission, before anything is recorded: its tap is a bridge guest's, which neither the deny
// list nor a workspace's refusal of the host's networks reaches.
func TestADeclaredBuildUnderAFullCeilingIsRefusedTheDenyList(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.Network.Egress = &config.TierEgress{Allow: []string{}}
	h.cfg.Network.Level = config.EgressFull
	h.cfg.Network.Deny = []string{"203.0.113.7/32"}
	h.declares(strings.Replace(appDeclaration, "egress: [registry.npmjs.org]", "egress: [203.0.113.0/24]", 1))

	_, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{})
	if !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(fmt.Sprint(err), "build.egress: 203.0.113.0/24 overlaps 203.0.113.7/32") {
		t.Errorf("a declared build reaching a denied network under a full ceiling = %v, want refused", err)
	}
}

// A DECLARED BUILD UNDER A LIMITED CEILING IS REFUSED A NETWORK ITS OPERATOR'S DENY LIST CARVES A
// HOST OUT OF, at admission, though its ceiling's list allows the network (#1513): its tap is a
// bridge guest's, which the deny list does not reach.
func TestADeclaredBuildUnderALimitedCeilingIsRefusedTheDenyList(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.Network.Egress = &config.TierEgress{Allow: []string{"203.0.113.0/24", "registry.npmjs.org"}}
	h.cfg.Network.Deny = []string{"203.0.113.7/32"}
	h.declares(strings.Replace(appDeclaration, "egress: [registry.npmjs.org]", "egress: [203.0.113.0/24]", 1))

	_, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{})
	if !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(fmt.Sprint(err), "build.egress: 203.0.113.0/24 overlaps 203.0.113.7/32") {
		t.Errorf("a declared build reaching a denied host under a limited ceiling = %v, want refused", err)
	}
}
