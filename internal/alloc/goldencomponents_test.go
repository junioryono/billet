package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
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

	// A RECORD THAT DOES NOT READ, JSON's null among them: an error, never none and never an
	// empty list, from a read of the golden and from every list that holds it.
	for _, raw := range []string{"not json", "null", `{"claude-code":1}`} {
		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE goldens SET components = '`+raw+`' WHERE id = '`+gID+`'`)

			return err
		}); err != nil {
			t.Fatalf("damage the golden's components: %v", err)
		}

		if back, err := a.Golden(ctx, gID); err == nil || !strings.Contains(err.Error(), "does not read") {
			t.Errorf("a components record %q read as %v (%v), want an error", raw, back.Components, err)
		}

		if list, err := a.Goldens(ctx, true, 100); err == nil {
			t.Errorf("a components record %q listed as %d goldens, want an error", raw, len(list))
		}

		if list, err := a.UnsettledGoldens(ctx); err == nil {
			t.Errorf("a components record %q listed as %d unsettled goldens, want an error", raw, len(list))
		}
	}
}
