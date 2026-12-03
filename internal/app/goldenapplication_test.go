package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A GOLDEN THAT DECLARES AN APPLICATION IS NEVER BUILT AS ONE THAT DOES NOT (#518): until a
// node builds an application's stack, the controller fails it, saying why, and sends no
// build, so no golden of an image alone is published as though it held the stack it records.
func TestAGoldenDeclaringAnApplicationIsNotBuiltWithoutIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	g, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Application: string(encoded), ApplicationCommit: strings.Repeat("a", 40),
		ApplicationDigest: "sha256:" + strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if n := wire.count(nodeapi.CommandGoldenBuild); n != 0 {
		t.Errorf("the controller sent %d golden builds for an application it cannot build", n)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "declares an application") {
		t.Errorf("the golden is %s (%q), want failed, saying it declares an application", got.State, got.Detail)
	}
}
