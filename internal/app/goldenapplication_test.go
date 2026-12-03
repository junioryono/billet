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

	// NOR PUBLISHED, captured of its image alone by a release that did not know to refuse it.
	p, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Application: string(encoded), ApplicationCommit: strings.Repeat("a", 40),
		ApplicationDigest: "sha256:" + strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err == nil {
		epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
			Deployment: ctlDeployment, Builder: b.ID, Scope: p.Scope, Disk: "golden-" + b.ID + "@g1",
			Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err != nil {
		t.Fatalf("capture the golden of its image alone: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Logf("the pass reported: %v", err)
	}

	if got, err := a.Golden(ctx, p.ID); err != nil || got.State != workspace.GoldenFailed {
		t.Errorf("a captured golden declaring an application is %s (%v), want failed, never published", got.State, err)
	}
}
