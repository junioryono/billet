package jobrecord

import (
	"context"
	"errors"
	"strconv"

	"github.com/junioryono/billet/internal/alloc"
)

// Egress is what the ledger holds of a job's network: a report, none, or a row
// it could not read, which is not none.
type Egress struct {
	Row        *alloc.RecordedEgress
	Unreadable string
}

// ReadEgress reads what the host saw of a lease's network.
func ReadEgress(ctx context.Context, a *alloc.Allocator, leaseID string) Egress {
	e, err := readEgress(ctx, a, leaseID)
	if err != nil {
		return Egress{Unreadable: "the ledger's row could not be read: " + strconv.Quote(err.Error())}
	}

	return e
}

// readEgress is ReadEgress with a row the ledger could not read as an error.
func readEgress(ctx context.Context, a *alloc.Allocator, leaseID string) (Egress, error) {
	row, err := a.LeaseEgress(ctx, leaseID)

	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return Egress{}, nil
	case err != nil:
		return Egress{}, err
	}

	return Egress{Row: &row}, nil
}

// Names is what each address answered for, or nil when nothing watched the job's
// resolver, in which case a destination has nothing to say about its name.
func (e Egress) Names() map[string][]string {
	if e.Row == nil {
		return nil
	}

	out := make(map[string][]string, len(e.Row.Names))
	for _, n := range e.Row.Names {
		out[n.Addr] = n.Names
	}

	return out
}

// EgressJSON is the job's network in its record.
type EgressJSON struct {
	Node       string `json:"node"`
	RecordedAt string `json:"recorded_at"`
	alloc.JobEgress
}
