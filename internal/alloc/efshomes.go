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
// freed, so the range must be widened (or a new one named beside it) for another owner.
var ErrEFSHomeUIDsExhausted = errors.New("alloc: every uid of server.workspaces.homes.efs.uid_range is given")

// ErrEFSHomeUIDConflict is an owner whom EFS already holds an access point for, forcing
// a uid the ledger gives another owner: two owners' homes would share one identity, so
// neither is given that uid, and an operator decides.
var ErrEFSHomeUIDConflict = errors.New("alloc: EFS forces this owner's uid on an access point, and the ledger " +
	"gives that uid to another owner")

// EFSUIDRequest is how an owner's uid is first given (migration 104, #1176).
type EFSUIDRequest struct {
	// Range is server.workspaces.homes.efs's.
	Range config.UIDRange
	// Prefer is the uid an access point EFS holds for this owner already forces (one made
	// under their client token, which a ledger restored from before it does not know), and
	// zero for none: given them, so their files stay theirs, unless another owner holds it.
	Prefer int64
	// InUse are the uids every access point EFS holds forces, given to no new owner: a
	// ledger restored from before they were given would otherwise give one again.
	InUse []int64
}

// ReadEFSHomeUID is an owner's uid, and false for one given none yet: a read, outside the
// writer's lock, which every start and renewal makes.
func (a *Allocator) ReadEFSHomeUID(ctx context.Context, org, user int64) (int64, bool, error) {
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

	return uid, known, err
}

// EFSHomeUID is an owner's uid, given the first time it is asked for and the same ever
// after. The owner is named by their numeric GitHub ids.
//
// ONE TRANSACTION: the owner's row read again, then Prefer given if nobody holds it, or
// else the lowest uid of the range neither given nor InUse, inserted under the writer's
// lock, so two owners are never given one; and the uid's UNIQUE index refuses it besides.
// A uid is never freed and never reused, and config.EFSCheckUID, billet's own check
// access point's, is never given.
func (a *Allocator) EFSHomeUID(ctx context.Context, org, user int64, req EFSUIDRequest) (int64, error) {
	if org <= 0 || user <= 0 {
		return 0, errors.New("alloc: an EFS home's owner is a GitHub organisation and user, each by a positive id")
	}

	if uid, known, err := a.ReadEFSHomeUID(ctx, org, user); err != nil || known {
		return uid, err
	}

	r := req.Range
	if r.First <= 0 || r.Last < r.First {
		return 0, fmt.Errorf("alloc: %d to %d is not a range an owner's uid can come from", r.First, r.Last)
	}

	var uid int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		got, err := q.ReadEFSHomeOwner(ctx, ledgerdb.ReadEFSHomeOwnerParams{OrgID: org, UserID: user})

		switch {
		case err == nil:
			uid = got

			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the uid of owner %d/%d: %w", org, user, err)
		}

		next, err := a.nextEFSUID(ctx, q, req)
		if err != nil {
			return err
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

// nextEFSUID is the uid a new owner is given, inside the transaction that gives it.
func (a *Allocator) nextEFSUID(ctx context.Context, q state.WriteOps, req EFSUIDRequest) (int64, error) {
	if req.Prefer != 0 {
		// A UID A HOME MAY FORCE, AND ONE ACCESS POINT'S ALONE: an access point anyone with
		// CreateAccessPoint made under the owner's predictable token could otherwise name
		// root's uid, the guest's own account's, or another access point's.
		forcing := 0

		for _, u := range req.InUse {
			if u == req.Prefer {
				forcing++
			}
		}

		if req.Prefer <= 0 || req.Prefer > config.MaxEFSHomeUID || config.GuestImageID(req.Prefer) ||
			req.Prefer == config.EFSCheckUID || forcing != 1 {
			return 0, fmt.Errorf("%w: the access point made under this owner's token forces uid %d, which no "+
				"home may, or which another access point forces too", ErrEFSHomeUIDConflict, req.Prefer)
		}

		_, err := q.ReadEFSHomeUIDOwner(ctx, req.Prefer)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return req.Prefer, nil
		case err != nil:
			return 0, fmt.Errorf("alloc: read whose uid %d is: %w", req.Prefer, err)
		default:
			return 0, fmt.Errorf("%w: uid %d", ErrEFSHomeUIDConflict, req.Prefer)
		}
	}

	r := req.Range

	given, err := q.ListEFSHomeUIDsInRange(ctx, ledgerdb.ListEFSHomeUIDsInRangeParams{First: r.First, Last: r.Last})
	if err != nil {
		return 0, fmt.Errorf("alloc: read the uids given: %w", err)
	}

	taken := make(map[int64]bool, len(given)+len(req.InUse))
	for _, u := range given {
		taken[u] = true
	}

	for _, u := range req.InUse {
		taken[u] = true
	}

	// THE CHECK ACCESS POINT'S, in no range config accepts, is never given whatever the
	// range.
	taken[config.EFSCheckUID] = true

	// THE LOWEST FREE, at most one more than everything taken in the range is looked at.
	for next := r.First; next <= r.Last; next++ {
		if !taken[next] {
			return next, nil
		}
	}

	return 0, fmt.Errorf("%w: %d to %d", ErrEFSHomeUIDsExhausted, r.First, r.Last)
}

// EFSHomeUIDGiven reports whether the ledger gives uid to any owner: config.EFSCheckUID
// may be one a range main once accepted gave, which the check access point must not take.
func (a *Allocator) EFSHomeUIDGiven(ctx context.Context, uid int64) (bool, error) {
	given := false

	err := a.db.View(ctx, func(tx querier) error {
		_, err := state.ReadQueries(tx).ReadEFSHomeUIDOwner(ctx, uid)

		switch {
		case err == nil:
			given = true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read whose uid %d is: %w", uid, err)
		}

		return nil
	})

	return given, err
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
