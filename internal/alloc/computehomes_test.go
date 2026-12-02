package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/workspace"
)

const (
	homePlace  = "cephfs 3ca15a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	homeEntity = "billet-home-homes-billet-h1-c"
)

// A HOME'S KEY IS OWED UNTIL ITS COMPUTE IS PROVED GONE (#1214): recorded while the
// compute is charged, listed for revocation only once a proof closes it, and recorded
// revoked only then; a second record or a second revocation changes nothing.
func TestAComputesHomeKeyIsOwedUntilItsComputeIsProvedGone(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, epoch := newWorkspaceAllocator(t, WithClock(func() time.Time { return now }))
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "homed")
	ctx := t.Context()

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 9919, 583231); err != nil {
		t.Fatalf("RecordComputeHome: %v", err)
	}

	// THE SAME RECORD AGAIN, and a second place beside it.
	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 9919, 583231); err != nil {
		t.Fatalf("RecordComputeHome again: %v", err)
	}

	if err := a.RecordComputeHome(ctx, c.ID, "cephfs another homes/billet", homeEntity, 9919, 583231); err != nil {
		t.Fatalf("RecordComputeHome at another place: %v", err)
	}

	// ANOTHER OWNER AT A PLACE ALREADY RECORDED IS REFUSED: its key would be named for the
	// first owner, and revoked by that name.
	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 1, 2); !errors.Is(err, ErrComputeHomeRefused) {
		t.Fatalf("another owner at the same place answered %v, want ErrComputeHomeRefused", err)
	}

	// SO IS ANOTHER NAME: a revocation proves the absence of the name recorded first, and a
	// key authorized under a second would outlive it.
	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity+"2", 9919, 583231); !errors.Is(err,
		ErrComputeHomeRefused) {
		t.Fatalf("another entity at the same place answered %v, want ErrComputeHomeRefused", err)
	}

	homes, err := a.ComputeHomes(ctx, c.ID)
	if err != nil || len(homes) != 2 || homes[0].Revoked || homes[0].Org != 9919 || homes[0].User != 583231 ||
		homes[0].Workspace != c.WorkspaceID || homes[0].Entity != homeEntity || homes[1].Entity != homeEntity {
		t.Fatalf("ComputeHomes = %+v, %v, want two owed places for the workspace's owner", homes, err)
	}

	// NOTHING IS OWED A REVOCATION WHILE ITS COMPUTE RUNS, and none is recorded.
	if owed, err := a.OwedClosedComputeHomes(ctx); err != nil || len(owed) != 0 {
		t.Fatalf("a running compute's key is listed for revocation: %+v, %v", owed, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); !errors.Is(err, ErrNoProof) {
		t.Fatalf("a running compute's key recorded revoked: %v, want ErrNoProof", err)
	}

	if n, err := a.OwedComputeHomes(ctx); err != nil || n != 2 {
		t.Fatalf("OwedComputeHomes = %d, %v, want 2", n, err)
	}

	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	owed, err := a.OwedClosedComputeHomes(ctx)
	if err != nil || len(owed) != 2 {
		t.Fatalf("after its compute's proof, owed = %+v, %v, want both places", owed, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	var firstRevokedAt string

	if homes, err := a.ComputeHomes(ctx, c.ID); err == nil {
		for _, h := range homes {
			if h.Place == homePlace {
				firstRevokedAt = h.RevokedAt
			}
		}
	}

	if firstRevokedAt == "" {
		t.Fatal("the revocation recorded no time")
	}

	// A SECOND PROOF CHANGES NOTHING, not even when the key was revoked.
	now = now.Add(time.Minute)

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("a second revocation: %v", err)
	}

	owed, err = a.OwedClosedComputeHomes(ctx)
	if err != nil || len(owed) != 1 || owed[0].Place != "cephfs another homes/billet" {
		t.Fatalf("after one revocation, owed = %+v, %v, want the other place alone", owed, err)
	}

	// A REVOKED KEY IS NEVER OWED AGAIN, and no key is recorded for a compute proved gone.
	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 9919, 583231); !errors.Is(err, ErrComputeHomeRefused) {
		t.Fatalf("a record for a compute proved gone answered %v, want ErrComputeHomeRefused", err)
	}

	homes, err = a.ComputeHomes(ctx, c.ID)
	if err != nil || len(homes) != 2 {
		t.Fatalf("ComputeHomes = %+v, %v, want two places", homes, err)
	}

	byPlace := map[string]ComputeHome{}
	for _, h := range homes {
		byPlace[h.Place] = h
	}

	revoked, other := byPlace[homePlace], byPlace["cephfs another homes/billet"]
	if !revoked.Revoked || revoked.RevokedAt == "" || other.Revoked || other.RevokedAt != "" {
		t.Fatalf("ComputeHomes = %+v, want %s revoked and the other owed", homes, homePlace)
	}

	if revoked.RevokedAt != firstRevokedAt {
		t.Fatalf("a second revocation rewrote when the key was revoked: %s, then %s", firstRevokedAt, revoked.RevokedAt)
	}
}

// A KEY IS RECORDED ONLY FOR A CHARGED WORKSPACE VMM, NAMING A PLACE AND ITS OWNER.
func TestAComputeHomeIsRecordedOnlyForAWorkspacesVMM(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := createWorkspace(t, a, g, "placed")
	ctx := t.Context()

	for name, rec := range map[string]struct {
		compute, place, entity string
		org, user              int64
	}{
		"no place":         {c.ID, " ", homeEntity, 9919, 583231},
		"no entity":        {c.ID, homePlace, " ", 9919, 583231},
		"no owner":         {c.ID, homePlace, homeEntity, 0, 583231},
		"a golden builder": {g.BuilderCompute, homePlace, homeEntity, 9919, 583231},
	} {
		if err := a.RecordComputeHome(ctx, rec.compute, rec.place, rec.entity, rec.org, rec.user); !errors.Is(err,
			ErrComputeHomeRefused) {
			t.Errorf("%s: %v, want ErrComputeHomeRefused", name, err)
		}
	}

	if err := a.RecordComputeHome(ctx, "0123456789abcdef0123456789abcdef", homePlace, homeEntity, 9919,
		583231); !errors.Is(err, ErrComputeNotFound) {
		t.Errorf("a compute that is not one: %v, want ErrComputeNotFound", err)
	}

	// A PLACED COMPUTE IS CHARGED, and its start's key is recorded before it is asked.
	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 9919, 583231); err != nil {
		t.Fatalf("a placed workspace VMM: %v", err)
	}
}
