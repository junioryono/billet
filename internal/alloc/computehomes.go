package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// A WORKSPACE COMPUTE'S CEPHFS HOME KEY IS OWED ITS REVOCATION (#1157, #1214). The control
// plane authorizes a key per compute for its owner's home, and records the obligation
// first, so no key exists that no row names; the key is revoked by the control plane
// once its compute is proved gone, never on a timer and never by trusting a node to.

// ComputeHome is one place a compute's key to its owner's home may have been given.
type ComputeHome struct {
	Compute   string
	Place     string
	Workspace string
	Backend   string
	Org       int64
	User      int64
	// Entity is the cephx name the key was authorized under.
	Entity string
	// Revoked says the key's absence at Place was proved.
	Revoked    bool
	RecordedAt string
	RevokedAt  string
}

// ErrComputeHomeRefused is an obligation refused before any key is given: its compute is
// not a charged workspace VMM, so no key may be authorized for it.
var ErrComputeHomeRefused = errors.New("alloc: a home's key is given only to a charged workspace VMM")

// RecordComputeHome records, before a key is authorized, that compute's key to its
// owner's CephFS home may be given at place. Asking again is the same record; a record
// already revoked is never made owed again.
func (a *Allocator) RecordComputeHome(ctx context.Context, compute, place, entity string, org, user int64) error {
	switch {
	case strings.TrimSpace(place) == "":
		return fmt.Errorf("%w: it names no place", ErrComputeHomeRefused)
	case strings.TrimSpace(entity) == "":
		return fmt.Errorf("%w: it names no entity", ErrComputeHomeRefused)
	case org <= 0 || user <= 0:
		return fmt.Errorf("%w: its owner is not GitHub's organisation and user by positive ids", ErrComputeHomeRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, compute)
		if err != nil {
			return err
		}

		// CHARGED, AND A WORKSPACE'S: a compute proved gone may already have had its key
		// revoked, so none is authorized for it again.
		if c.Kind != workspace.KindWorkspace || !c.Phase.Charged() {
			return fmt.Errorf("%w: compute %s is a %s, %s", ErrComputeHomeRefused, compute, c.Kind, c.Phase)
		}

		if err := q.InsertComputeHome(ctx, ledgerdb.InsertComputeHomeParams{
			ComputeID: compute, Place: place, WorkspaceID: c.WorkspaceID, Backend: config.HomesCephFS,
			OwnerOrg: org, OwnerUser: user, Entity: entity, RecordedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record compute %s's home at %s: %w", compute, place, err)
		}

		// THE OWNER AND THE ENTITY ARE THE ONES RECORDED FIRST: a second record for the same
		// place naming another would be a key no row could revoke by its name.
		rows, err := q.ListComputeHomes(ctx, compute)
		if err != nil {
			return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
		}

		for i := range rows {
			if r := &rows[i]; r.Place == place && (r.OwnerOrg != org || r.OwnerUser != user || r.Entity != entity) {
				return fmt.Errorf("%w: compute %s's home at %s is recorded for %d/%d as %s, not %d/%d as %s",
					ErrComputeHomeRefused, compute, place, r.OwnerOrg, r.OwnerUser, r.Entity, org, user, entity)
			}
		}

		return nil
	})
}

// ComputeHomes is every place compute's key was recorded as may be given.
func (a *Allocator) ComputeHomes(ctx context.Context, compute string) ([]ComputeHome, error) {
	var out []ComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListComputeHomes(ctx, compute)
		if err != nil {
			return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
		}

		out = computeHomesFrom(rows)

		return nil
	})

	return out, err
}

// OwedClosedComputeHomes is every key still owed its revocation whose compute is proved
// gone, oldest first.
func (a *Allocator) OwedClosedComputeHomes(ctx context.Context) ([]ComputeHome, error) {
	var out []ComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOwedClosedComputeHomes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the homes' keys owed their revocation: %w", err)
		}

		out = computeHomesFrom(rows)

		return nil
	})

	return out, err
}

// OwedComputeHomes counts the keys still owed their revocation, whatever their compute.
func (a *Allocator) OwedComputeHomes(ctx context.Context) (int64, error) {
	var n int64

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		n, err = state.ReadQueries(tx).CountOwedComputeHomes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: count the homes' keys owed their revocation: %w", err)
		}

		return nil
	})

	return n, err
}

// MarkComputeHomeRevoked records compute's key proved revoked at place, which is refused
// while its compute is not proved gone: a revocation is the compute's proof's to follow.
func (a *Allocator) MarkComputeHomeRevoked(ctx context.Context, compute, place string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, compute)
		if err != nil {
			return err
		}

		if c.Phase.Charged() {
			return fmt.Errorf("%w: compute %s is %s, so its home's key is not revoked", ErrNoProof, compute, c.Phase)
		}

		if _, err := q.MarkComputeHomeRevoked(ctx, ledgerdb.MarkComputeHomeRevokedParams{
			ComputeID: compute, Place: place, RevokedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record compute %s's home revoked at %s: %w", compute, place, err)
		}

		return nil
	})
}

func computeHomesFrom(rows []ledgerdb.WorkspaceComputeHome) []ComputeHome {
	out := make([]ComputeHome, 0, len(rows))

	for i := range rows {
		r := &rows[i]
		out = append(out, ComputeHome{Compute: r.ComputeID, Place: r.Place, Workspace: r.WorkspaceID,
			Backend: r.Backend, Org: r.OwnerOrg, User: r.OwnerUser, Entity: r.Entity, Revoked: r.State == "revoked",
			RecordedAt: r.RecordedAt, RevokedAt: r.RevokedAt})
	}

	return out
}
