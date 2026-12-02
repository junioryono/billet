package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ErrEFSHomeUIDsExhausted is a range with no uid left to give an owner. A uid is never
// freed, so the range must be widened (or a new one named above it) for another owner.
var ErrEFSHomeUIDsExhausted = errors.New("alloc: every uid of server.workspaces.homes.efs.uid_range is given")

// EFSHomeUID is an owner's uid, allocated from r the first time it is asked for and the
// same ever after (migration 102, #1176). The owner is named by their numeric GitHub
// ids.
//
// READ FIRST, outside the writer's lock, since every start and renewal asks it; only an
// owner given none yet takes the lock. THEN ONE TRANSACTION: the owner's row read again,
// the range's highest uid read and one above it inserted under the writer's lock, so two
// owners are never given one; and the uid's UNIQUE index refuses it besides. A uid is
// never freed and never reused, the check access point's (EFSCheckUID) among them.
func (a *Allocator) EFSHomeUID(ctx context.Context, org, user int64, r config.UIDRange) (int64, error) {
	if org <= 0 || user <= 0 {
		return 0, errors.New("alloc: an EFS home's owner is a GitHub organisation and user, each by a positive id")
	}

	return a.efsUID(ctx, org, user, r)
}

// EFSCheckUID is billet's own check access point's uid (#1184), allocated from r once
// and recorded as organisation 0 and user 0, which GitHub never assigns, so it is never
// any owner's whatever the range becomes.
func (a *Allocator) EFSCheckUID(ctx context.Context, r config.UIDRange) (int64, error) {
	return a.efsUID(ctx, 0, 0, r)
}

func (a *Allocator) efsUID(ctx context.Context, org, user int64, r config.UIDRange) (int64, error) {
	var (
		uid   int64
		known bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		got, err := state.ReadQueries(tx).ReadEFSHomeOwner(ctx, ledgerdb.ReadEFSHomeOwnerParams{OrgID: org,
			UserID: user})

		switch {
		case err == nil:
			uid, known = got, true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the uid of owner %d/%d: %w", org, user, err)
		}

		return nil
	})
	if err != nil || known {
		return uid, err
	}

	if r.First <= 0 || r.Last <= r.First {
		return 0, fmt.Errorf("alloc: %d to %d is not a range an owner's uid can come from", r.First, r.Last)
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		got, err := q.ReadEFSHomeOwner(ctx, ledgerdb.ReadEFSHomeOwnerParams{OrgID: org, UserID: user})

		switch {
		case err == nil:
			uid = got

			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the uid of owner %d/%d: %w", org, user, err)
		}

		highest, err := q.HighestEFSHomeUID(ctx, ledgerdb.HighestEFSHomeUIDParams{First: r.First, Last: r.Last})
		if err != nil {
			return fmt.Errorf("alloc: read the highest uid given: %w", err)
		}

		next := highest + 1
		if next < r.First || next > r.Last {
			return fmt.Errorf("%w: %d to %d", ErrEFSHomeUIDsExhausted, r.First, r.Last)
		}

		if err := q.InsertEFSHomeOwner(ctx, ledgerdb.InsertEFSHomeOwnerParams{OrgID: org, UserID: user, Uid: next,
			CreatedAt: ts(a.now())}); err != nil {
			return fmt.Errorf("alloc: give owner %d/%d uid %d: %w", org, user, next, err)
		}

		uid = next

		return nil
	})

	return uid, err
}

// EFSHomeAccessPoint is the access point recorded as an owner's proved home on one
// file system.
type EFSHomeAccessPoint struct {
	ID  string
	ARN string
}

// ReadEFSHomeAccessPoint is the access point recorded for an owner on fileSystem, and
// false for none recorded yet.
func (a *Allocator) ReadEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64,
) (EFSHomeAccessPoint, bool, error) {
	var (
		out   EFSHomeAccessPoint
		found bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).ReadEFSHomeAccessPoint(ctx, ledgerdb.ReadEFSHomeAccessPointParams{
			FileSystemID: fileSystem, OrgID: org, UserID: user})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read owner %d/%d's access point on %s: %w", org, user, fileSystem, err)
		}

		out, found = EFSHomeAccessPoint{ID: row.AccessPointID, ARN: row.AccessPointArn}, true

		return nil
	})

	return out, found, err
}

// RecordEFSHomeAccessPoint records ap as an owner's home on fileSystem, which the caller
// has read back from EFS and proved (efshome.Spec.Prove) outside any transaction.
func (a *Allocator) RecordEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64,
	ap EFSHomeAccessPoint,
) error {
	if fileSystem == "" || ap.ID == "" || ap.ARN == "" || org < 0 || user < 0 {
		return errors.New("alloc: an EFS home's access point names its file system, its owner, its id and its ARN")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).UpsertEFSHomeAccessPoint(ctx, ledgerdb.UpsertEFSHomeAccessPointParams{
			FileSystemID: fileSystem, OrgID: org, UserID: user, AccessPointID: ap.ID, AccessPointArn: ap.ARN,
			ProvedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record owner %d/%d's access point %s: %w", org, user, ap.ID, err)
		}

		return nil
	})
}
