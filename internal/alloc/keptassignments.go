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

// KeptEnd is GitHub's word that a kept assignment is over: the job id a start or a
// completion named, and the run it named, zero for none.
type KeptEnd struct {
	JobID string
	RunID int64
}

// EndKeptAssignments ends the tier's kept assignments these name, on GitHub's word that
// a runner started each or that each is over, and returns how many it ended: never one
// of another run than an end that names one. A job id with no kept assignment is no
// error: most starts name a job billet launched for at once.
func (a *Allocator) EndKeptAssignments(ctx context.Context, tier string, ends []KeptEnd) (int64, error) {
	if len(ends) == 0 {
		return 0, nil
	}

	var b strings.Builder
	b.Grow(len(ends) * (keptJobIDWidth + keptNumberWidth))

	for _, end := range ends {
		if err := ValidKeptJobID(end.JobID); err != nil {
			return 0, err
		}

		if end.RunID < 0 {
			return 0, fmt.Errorf("alloc: the end of kept assignment %s names a negative run %d", end.JobID,
				end.RunID)
		}

		fmt.Fprintf(&b, "%-*s%0*d", keptJobIDWidth, end.JobID, keptNumberWidth, end.RunID)
	}

	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		ended, err = state.WriteQueries(tx).EndKeptAssignments(ctx, ledgerdb.EndKeptAssignmentsParams{
			Tier: tier, Packed: b.String(), RowCount: int64(len(ends)),
		})
		if err != nil {
			return fmt.Errorf("alloc: end kept assignment(s) of %s: %w", tier, err)
		}

		return nil
	})

	return ended, err
}

// KeptCover is what a tier's runners cover of its kept assignments, read in one
// statement: every runner GitHub can route a job to, and how many of those are busy
// with a job or being retired, the rest being free to take the oldest assignment.
func (a *Allocator) KeptCover(ctx context.Context, tier string) (active, claimed int, err error) {
	var row ledgerdb.CountKeptCoverRow

	err = a.db.View(ctx, func(tx querier) error {
		var err error
		row, err = state.ReadQueries(tx).CountKeptCover(ctx, tier)

		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("alloc: count what covers the kept assignments of %s: %w", tier, err)
	}

	return int(row.Active), int(row.Claimed), nil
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

// packKept writes kept assignments as keptassignments.sql's fixed-width records.
func packKept(kept []KeptAssignment) (string, error) {
	var b strings.Builder
	b.Grow(len(kept) * keptRecordWidth)

	for _, k := range kept {
		if err := ValidKeptJobID(k.JobID); err != nil {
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

// ValidKeptJobID refuses a job id a fixed-width record cannot carry whole: empty,
// longer than 64 characters, or holding anything but printable ASCII other than a
// space. GitHub's are UUIDs. A record is cut by character on both engines and padded
// by byte here, so a character outside ASCII would shift every field after it.
func ValidKeptJobID(id string) error {
	if id == "" {
		return errors.New("alloc: a kept assignment needs a job id")
	}

	if len(id) > keptJobIDWidth {
		return fmt.Errorf("alloc: job id %q is longer than the %d characters a kept assignment holds", id,
			keptJobIDWidth)
	}

	for i := range len(id) {
		if id[i] <= ' ' || id[i] > '~' {
			return fmt.Errorf("alloc: job id %q holds a character a kept assignment cannot carry", id)
		}
	}

	return nil
}
