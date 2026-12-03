package alloc

import (
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A GOLDEN'S COMPONENTS ARE RECORDED WITH ITS EVIDENCE, ONCE (#1230): sorted and once each,
// read back as written; none recorded reads as nil; an unknown name refuses the record; and a
// repeat with the same evidence changes nothing, components included.
func TestAGoldensComponentsAreRecordedWithItsEvidenceOnce(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	build := func() (string, string, int64) {
		g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
			Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB,
			RequestedBy: "test",
		})
		if err != nil {
			t.Fatalf("RequestGoldenBuild: %v", err)
		}

		return g.ID, b.ID, launchedAndRunning(t, a, b.ID, b.Epoch)
	}

	// RECORDED: sorted, once each.
	gID, bID, epoch := build()
	g, err := a.Golden(ctx, gID)
	if err != nil {
		t.Fatal(err)
	}

	carried := []config.ImageComponent{config.ComponentCodex, config.ComponentClaudeCode, config.ComponentCodex}
	if err := a.RecordGoldenEvidenceWith(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID),
		&carried); err != nil {
		t.Fatalf("RecordGoldenEvidenceWith: %v", err)
	}

	back, err := a.Golden(ctx, gID)
	if err != nil {
		t.Fatal(err)
	}

	if back.Components == nil || !slices.Equal(*back.Components,
		[]config.ImageComponent{config.ComponentClaudeCode, config.ComponentCodex}) {
		t.Errorf("the golden's components read back as %v", back.Components)
	}

	// A REPEAT WITH THE SAME EVIDENCE CHANGES NOTHING, other components or none.
	if err := a.RecordGoldenEvidenceWith(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID),
		nil); err != nil {
		t.Fatalf("a repeat: %v", err)
	}

	if again, err := a.Golden(ctx, gID); err != nil || again.Components == nil || len(*again.Components) != 2 {
		t.Errorf("a repeat changed the components to %v (%v)", again.Components, err)
	}

	// NONE RECORDED: nil, which adds no agent's hosts.
	gID, bID, epoch = build()
	if g, err = a.Golden(ctx, gID); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordGoldenEvidence(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if back, err := a.Golden(ctx, gID); err != nil || back.Components != nil {
		t.Errorf("a golden recorded with no components read back as %v (%v), want nil", back.Components, err)
	}

	// AN UNKNOWN NAME: refused, nothing written.
	gID, bID, epoch = build()
	if g, err = a.Golden(ctx, gID); err != nil {
		t.Fatal(err)
	}

	unknown := []config.ImageComponent{"gemini"}
	if err := a.RecordGoldenEvidenceWith(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID),
		&unknown); !errors.Is(err, ErrEvidenceRefused) {
		t.Errorf("an unknown component answered %v, want ErrEvidenceRefused", err)
	}
}
