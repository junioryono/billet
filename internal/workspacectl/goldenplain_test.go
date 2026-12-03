package workspacectl

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/workspace"
)

// A PLAIN BUILD IS ITS IMAGE ALONE, ON THE OPERATOR'S EXPLICIT WORD: a repository that declares
// an application still builds a golden of its image, its declaration never read, recording no
// application and no default network but the request's own. Without that word the refusal
// stands, and a plain build that names a ref is refused, since it reads no declaration.
func TestAPlainBuildIsItsImageAloneOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	req := appRequest()
	req.Network = &workspace.Network{Allow: []string{}, PreviewPorts: []uint16{3002}}

	g, err := h.req.BuildGolden(t.Context(), req, DeclarationRead{Plain: true})
	if err != nil {
		t.Fatalf("a plain build: %v", err)
	}

	if g.Application != "" || g.ApplicationCommit != "" || g.ApplicationDigest != "" {
		t.Errorf("a plain build recorded application %q at %q (%q)", g.Application, g.ApplicationCommit,
			g.ApplicationDigest)
	}

	recorded, err := workspace.ParseNetwork(g.Network)
	if err != nil || !slices.Equal(recorded.PreviewPorts, []uint16{3002}) || len(recorded.Allow) != 0 {
		t.Errorf("a plain build recorded the network %+v (%v), want the request's own", recorded, err)
	}

	if n := h.access.read.Load(); n != 0 {
		t.Errorf("a plain build read the declaration %d times", n)
	}

	// NOR ONE THE CALLER BROUGHT.
	brought := appRequest()
	brought.Application, brought.ApplicationCommit, brought.ApplicationDigest = "{}", appCommit,
		"sha256:"+strings.Repeat("a", 64)

	admitted, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, brought, DeclarationRead{Plain: true})
	if err != nil || admitted.Application != "" || admitted.ApplicationCommit != "" ||
		admitted.ApplicationDigest != "" || admitted.Network != nil {
		t.Errorf("a plain build bringing an application admitted %q at %q (%q), %v", admitted.Application,
			admitted.ApplicationCommit, admitted.ApplicationDigest, err)
	}

	// THE ZERO VALUE READS IT, and is refused.
	if _, err := h.req.BuildGolden(t.Context(), appRequest(), DeclarationRead{}); !errors.Is(err,
		ErrApplicationUnbuilt) || !strings.Contains(err.Error(), "a plain build") {
		t.Errorf("a build that did not ask to be plain: %v, want ErrApplicationUnbuilt naming a plain build", err)
	}

	if _, err := AdmitGoldenBuild(t.Context(), h.cfg, h.access, appRequest(), DeclarationRead{Ref: "v1",
		Plain: true}); !errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "a ref") {
		t.Errorf("a plain build naming a ref: %v, want refused", err)
	}

	if goldens, err := h.a.Goldens(t.Context(), true, 0); err != nil || len(goldens) != 1 {
		t.Errorf("the ledger holds %d goldens (%v), want the plain one alone", len(goldens), err)
	}
}
