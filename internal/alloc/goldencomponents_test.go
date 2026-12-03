package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A GOLDEN'S COMPONENTS ARE RECORDED WITH ITS EVIDENCE, ONCE (#1230): sorted and once each,
// read back as written; none recorded reads as none; an unknown name refuses the record and
// writes nothing; a repeat with the same evidence changes nothing, components included; and a
// record that does not read is its golden's could-not-tell alone.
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

	if list, recorded, err := back.Components.Read(); err != nil || !recorded || !slices.Equal(list,
		[]config.ImageComponent{config.ComponentClaudeCode, config.ComponentCodex}) {
		t.Errorf("the golden's components read back as %v (%v, %v)", list, recorded, err)
	}

	// A REPEAT WITH THE SAME EVIDENCE CHANGES NOTHING, other components or none.
	other := []config.ImageComponent{config.ComponentFirefox}
	for _, repeat := range []*[]config.ImageComponent{nil, &other} {
		if err := a.RecordGoldenEvidenceWith(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID),
			repeat); err != nil {
			t.Fatalf("a repeat: %v", err)
		}

		again, err := a.Golden(ctx, gID)
		if err != nil {
			t.Fatal(err)
		}

		if list, recorded, err := again.Components.Read(); err != nil || !recorded || len(list) != 2 {
			t.Errorf("a repeat changed the components to %v (%v, %v)", list, recorded, err)
		}
	}

	// NONE RECORDED: nil, which adds no agent's hosts.
	gID, bID, epoch = build()
	if g, err = a.Golden(ctx, gID); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordGoldenEvidence(ctx, bID, epoch, wsHolder, wsDeployment, evidenceFor(g, bID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if back, err := a.Golden(ctx, gID); err != nil {
		t.Fatal(err)
	} else if list, recorded, err := back.Components.Read(); err != nil || recorded {
		t.Errorf("a golden recorded with no components read back as %v (%v, %v), want none recorded", list,
			recorded, err)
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

	if back, err := a.Golden(ctx, gID); err != nil || back.Evidence.Record != "" {
		t.Errorf("a refused record left the golden's evidence %+v (%v), want none written", back.Evidence, err)
	} else if list, recorded, err := back.Components.Read(); err != nil || recorded {
		t.Errorf("a refused record left the golden's components %v (%v, %v), want none", list, recorded, err)
	}

	// A RECORD THAT DOES NOT READ, JSON's null as the list or an element of it among them:
	// that golden's could-not-tell, never none, never an empty list and never a list read past
	// what it could not; and only its own, so every read and list of goldens still answers.
	for _, raw := range []string{"not json", "null", `{"claude-code":1}`, `[null]`, `[null,"codex"]`, `[""]`,
		`[" "]`, `["codex"," "]`, `["Codex"]`} {
		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE goldens SET components = '`+raw+`' WHERE id = '`+gID+`'`)

			return err
		}); err != nil {
			t.Fatalf("damage the golden's components: %v", err)
		}

		back, err := a.Golden(ctx, gID)
		if err != nil {
			t.Fatalf("a components record %q made the golden unreadable: %v", raw, err)
		}

		if list, _, err := back.Components.Read(); err == nil || !strings.Contains(err.Error(), "does not read") {
			t.Errorf("a components record %q read as %v (%v), want could-not-tell", raw, list, err)
		}

		listed, err := a.Goldens(ctx, true, 100)
		if err != nil || len(listed) != 3 {
			t.Errorf("a components record %q listed %d goldens (%v), want all three", raw, len(listed), err)
		}

		if unsettled, err := a.UnsettledGoldens(ctx); err != nil || len(unsettled) == 0 {
			t.Errorf("a components record %q listed %d unsettled goldens (%v)", raw, len(unsettled), err)
		}
	}

	// ITS BUILDER IS STILL RELEASED ON PROOF it is gone: nothing of the golden's lifecycle
	// reads its components.
	if err := a.MarkComputeGone(ctx, bID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Errorf("the builder of a golden whose components do not read was not released: %v", err)
	}
}

// A NAME A NEWER BILLET KNOWS AND THIS ONE DOES NOT STILL READS (#1230), in the components'
// grammar, and adds no agent's hosts: only a record outside the grammar is could-not-tell.
func TestAComponentNameThisBilletDoesNotKnowStillReads(t *testing.T) {
	t.Parallel()

	got, err := decodeComponents(`["claude-code","gemini-cli"]`)
	if err != nil || !slices.Equal(got, []config.ImageComponent{config.ComponentClaudeCode, "gemini-cli"}) {
		t.Errorf("a record naming one component this billet does not know read as %v (%v)", got, err)
	}
}
