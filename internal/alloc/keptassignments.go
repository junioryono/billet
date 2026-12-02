package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// KeptAssignment is a job GitHub.com assigned to a tier's scale set that billet has
// acknowledged and no runner has started yet (migration 102, #950). billet owes it a
// runner: GitHub hands a direct assignment over with no acquisition and no way to give
// it back, cancels it after five minutes if no runner took it, and assigns it again
// under a new job id.
type KeptAssignment struct {
	// JobID is GitHub's workflow-job id for this assignment, which a reassignment
	// changes.
	JobID string
	// RunID is the workflow run, for a reader.
	RunID int64
	// RequestID is the negative scheduler identity the job id holds.
	RequestID int64
	// ReceivedAt is when billet first received the assignment, on the listener's
	// clock, and is kept on a redelivery.
	ReceivedAt time.Time
}

// The packed record a kept assignment is written as: see keptassignments.sql.
// keptStampWidth is ts's width for a UTC time, whose zone it writes as "Z".
const (
	keptJobIDWidth  = 64
	keptNumberWidth = 19
	keptStampWidth  = 30
	keptRecordWidth = keptJobIDWidth + 2*keptNumberWidth + keptStampWidth
)

// KeepAssignments records a tier's kept assignments in one statement. One already
// recorded keeps its first receipt time, so a redelivered message does not restart
// its five minutes.
func (a *Allocator) KeepAssignments(ctx context.Context, tier string, kept []KeptAssignment) error {
	if strings.TrimSpace(tier) == "" {
		return errors.New("alloc: a kept assignment needs a tier")
	}

	if len(kept) == 0 {
		return nil
	}

	packed, err := packKept(kept)
	if err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).KeepAssignments(ctx, ledgerdb.KeepAssignmentsParams{
			Tier: tier, Packed: packed, RowCount: int64(len(kept)),
		}); err != nil {
			return fmt.Errorf("alloc: keep %d assignment(s) of %s: %w", len(kept), tier, err)
		}

		return nil
	})
}

// EndKeptAssignments ends the tier's kept assignments with these job ids, on GitHub's
// word that a runner started each or that each is over, and returns how many it ended.
// A job id with no kept assignment is no error: most starts name a job billet launched
// for at once.
func (a *Allocator) EndKeptAssignments(ctx context.Context, tier string, jobIDs []string) (int64, error) {
	if len(jobIDs) == 0 {
		return 0, nil
	}

	var b strings.Builder
	b.Grow(len(jobIDs) * keptJobIDWidth)

	for _, id := range jobIDs {
		if err := validKeptJobID(id); err != nil {
			return 0, err
		}

		fmt.Fprintf(&b, "%-*s", keptJobIDWidth, id)
	}

	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		ended, err = state.WriteQueries(tx).EndKeptAssignments(ctx, ledgerdb.EndKeptAssignmentsParams{
			Tier: tier, Packed: b.String(), RowCount: int64(len(jobIDs)),
		})
		if err != nil {
			return fmt.Errorf("alloc: end kept assignment(s) of %s: %w", tier, err)
		}

		return nil
	})

	return ended, err
}

// KeptAssignments is a tier's kept assignments, the first received first.
func (a *Allocator) KeptAssignments(ctx context.Context, tier string) ([]KeptAssignment, error) {
	var rows []ledgerdb.ListKeptAssignmentsRow

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		rows, err = state.ReadQueries(tx).ListKeptAssignments(ctx, tier)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: list the kept assignments of %s: %w", tier, err)
	}

	out := make([]KeptAssignment, 0, len(rows))

	for _, row := range rows {
		at, err := time.Parse(timestampFormat, row.ReceivedAt)
		if err != nil {
			return nil, fmt.Errorf("alloc: kept assignment %s of %s has an unreadable receipt time %q: %w",
				row.JobID, tier, row.ReceivedAt, err)
		}

		out = append(out, KeptAssignment{JobID: row.JobID, RunID: row.RunID, RequestID: row.RequestID,
			ReceivedAt: at})
	}

	return out, nil
}

// ForgetKeptAssignments ends every kept assignment of a tier whose scale set GitHub
// acknowledged deleting, and returns how many it ended.
func (a *Allocator) ForgetKeptAssignments(ctx context.Context, tier string) (int64, error) {
	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		ended, err = state.WriteQueries(tx).ForgetKeptAssignments(ctx, tier)
		if err != nil {
			return fmt.Errorf("alloc: forget the kept assignments of %s: %w", tier, err)
		}

		return nil
	})

	return ended, err
}

// packKept writes kept assignments as keptassignments.sql's fixed-width records.
func packKept(kept []KeptAssignment) (string, error) {
	var b strings.Builder
	b.Grow(len(kept) * keptRecordWidth)

	for _, k := range kept {
		if err := validKeptJobID(k.JobID); err != nil {
			return "", err
		}

		if k.RunID < 0 {
			return "", fmt.Errorf("alloc: kept assignment %s has a negative run id %d", k.JobID, k.RunID)
		}

		// A DIRECT ASSIGNMENT'S IDENTITY IS NEGATIVE, and the record holds its
		// magnitude: zero is never a scheduler identity, and a positive one is an
		// offer's, which is never kept.
		if k.RequestID >= 0 {
			return "", fmt.Errorf("alloc: kept assignment %s has request id %d, not a direct assignment's",
				k.JobID, k.RequestID)
		}

		if k.ReceivedAt.IsZero() {
			return "", fmt.Errorf("alloc: kept assignment %s has no receipt time", k.JobID)
		}

		fmt.Fprintf(&b, "%-*s%0*d%0*d%s", keptJobIDWidth, k.JobID, keptNumberWidth, k.RunID,
			keptNumberWidth, -k.RequestID, ts(k.ReceivedAt))
	}

	if b.Len() != len(kept)*keptRecordWidth {
		return "", fmt.Errorf("alloc: %d kept assignment(s) packed to %d characters, not %d",
			len(kept), b.Len(), len(kept)*keptRecordWidth)
	}

	return b.String(), nil
}

// validKeptJobID refuses a job id a fixed-width record cannot carry whole.
func validKeptJobID(id string) error {
	switch {
	case strings.TrimSpace(id) == "":
		return errors.New("alloc: a kept assignment needs a job id")
	case len(id) > keptJobIDWidth:
		return fmt.Errorf("alloc: job id %q is longer than the %d characters a kept assignment holds", id,
			keptJobIDWidth)
	case strings.ContainsAny(id, " \t\r\n"):
		return fmt.Errorf("alloc: job id %q holds whitespace a kept assignment cannot carry", id)
	}

	return nil
}
