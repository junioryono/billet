package state

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ScaleSetRecord is a scale set billet created, and where.
//
// Target is the GitHub PATH of the target the scale set belongs to — `owner`
// for an organization, `owner/name` for a repository — never the target's
// config name, which an operator may rename. It is stored in the `org` column,
// which predates repository targets and keeps its name: every row written
// before them is an organization's and still reads as one, and a repository's
// path is simply a value that column had never carried.
//
// Label is the scale set's NAME, a tier's runs_on, which is its label unless
// the tier names another; the column predates runs_on and keeps its name.
type ScaleSetRecord struct {
	Target      string
	RunnerGroup string
	Label       string
	ID          int
}

// RecordScaleSet remembers that billet created this scale set.
//
// Idempotent by (runner_group, label): the server reconciles every tier on every
// start, so this runs constantly against rows that already exist. The id is
// refreshed rather than kept, because a scale set deleted and recreated outside
// billet keeps its name and takes a new id, and the stale one would send an
// operator looking for an object that is gone.
func (db *DB) RecordScaleSet(ctx context.Context, rec ScaleSetRecord) error {
	if rec.Target == "" {
		return fmt.Errorf("state: record scale set %q: no organization", rec.Label)
	}

	if rec.Label == "" {
		return fmt.Errorf("state: record scale set: no label")
	}

	if rec.ID <= 0 {
		return fmt.Errorf("state: record scale set %q: id %d is not one GitHub issued", rec.Label, rec.ID)
	}

	return db.Tx(ctx, func(tx *sql.Tx) error {
		q := WriteQueries(tx)

		if err := q.DeleteMovedScaleSet(ctx, ledgerdb.DeleteMovedScaleSetParams{
			Org:         rec.Target,
			ScaleSetID:  int64(rec.ID),
			RunnerGroup: rec.RunnerGroup,
			Label:       rec.Label,
		}); err != nil {
			return err
		}

		return q.UpsertScaleSet(ctx, ledgerdb.UpsertScaleSetParams{
			Org:         rec.Target,
			RunnerGroup: rec.RunnerGroup,
			Label:       rec.Label,
			ScaleSetID:  int64(rec.ID),
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		})
	})
}

// ForgetScaleSet drops the record for a scale set that is gone.
//
// Called when billet deletes one, so the orphan report stops naming something an
// operator has already cleaned up. Removing a record billet never had is not an
// error: teardown may be run against a deployment whose ledger predates this.
//
// EVERY SPELLING OF THE GROUP AND THE NAME, compared in Go as GitHub compares
// them, without case and beyond ASCII, and each row then deleted by its exact
// key: a record left under another spelling would refuse the next start over a
// set that is gone, and SQLite's LOWER folds ASCII alone, so a group named
// with a letter outside it would have survived a comparison made in SQL. The
// target is matched as ListScaleSets matches it; GitHub's owner and repository
// names are ASCII.
func (db *DB) ForgetScaleSet(ctx context.Context, target, group, label string) error {
	return db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := ReadQueries(tx).ListScaleSets(ctx, target)
		if err != nil {
			return fmt.Errorf("state: list scale sets to forget: %w", err)
		}

		for _, row := range rows {
			if !strings.EqualFold(row.RunnerGroup, group) || !strings.EqualFold(row.Label, label) {
				continue
			}

			if err := WriteQueries(tx).DeleteScaleSet(ctx, ledgerdb.DeleteScaleSetParams{
				Org:         row.Org,
				RunnerGroup: row.RunnerGroup,
				Label:       row.Label,
			}); err != nil {
				return err
			}
		}

		return nil
	})
}

// ForgetKeptAssignments ends every kept assignment of a scale set GitHub acknowledged
// deleting, by its target's GitHub path and its id (migration 103, #950), and returns
// how many it ended. GitHub sends no cancellation for an assignment of a scale set
// that is gone: at its pickup deadline it assigns the job again wherever a scale set
// has its label (measured, assignment-protocol.md U9), so nothing else would ever end
// the row.
func (db *DB) ForgetKeptAssignments(ctx context.Context, target string, scaleSetID int64) (int64, error) {
	var ended int64

	err := db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		ended, err = WriteQueries(tx).ForgetKeptAssignments(ctx, ledgerdb.ForgetKeptAssignmentsParams{
			Target: strings.ToLower(target), ScaleSetID: scaleSetID,
		})
		if err != nil {
			return fmt.Errorf("state: forget the kept assignments of scale set %d: %w", scaleSetID, err)
		}

		return nil
	})

	return ended, err
}

// ScaleSets returns every scale set billet recorded creating for one target.
//
// Through View, on the read-only pool: a read routed through Tx would reserve
// the single writer slot while it scans, and one outside View would skip the
// fence and the schema revalidation an inspection depends on. View translates a
// cancellation, which Server.Run needs: it calls this before any listener starts
// and returns what comes back, so a stop landing in that window used to leave
// the unit `failed` over a read the shutdown had interrupted.
func (db *DB) ScaleSets(ctx context.Context, target string) ([]ScaleSetRecord, error) {
	var rows []ledgerdb.ListScaleSetsRow

	if err := db.View(ctx, func(q Querier) error {
		var err error

		rows, err = ReadQueries(q).ListScaleSets(ctx, target)

		return err
	}); err != nil {
		return nil, fmt.Errorf("state: list scale sets: %w", err)
	}

	var out []ScaleSetRecord

	for _, r := range rows {
		out = append(out, ScaleSetRecord{
			Target:      r.Org,
			RunnerGroup: r.RunnerGroup,
			Label:       r.Label,
			ID:          int(r.ScaleSetID),
		})
	}

	return out, nil
}
