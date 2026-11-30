package jobrecord

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/alloc"
)

// Priors answers the runtime history a controller refreshing hourly would have
// held at a moment, which a job's prediction is read from.
type Priors func(asOf time.Time) (*alloc.RuntimePriors, error)

// errNoPriors is the prediction's absence when a read was given no history.
var errNoPriors = errors.New("not predicted: no runtime history was read for this record")

// ReadOptions is what a read is asked for beyond the lease.
type ReadOptions struct {
	// Priors is where the prediction is read from; a nil one predicts nothing
	// and says so.
	Priors Priors
	// Window, when set, adds what the series shows between its two ends.
	Window *Window
	// Between runs between a record's first build and the read of its
	// retirement marker; nil outside a test that commits a retirement there.
	Between func()
}

// Read builds one job's record from the ledger, consistently (Consistently).
// An unknown lease is alloc.ErrLeaseNotFound, and a read that fails is its own
// error, never a record of what could be read.
func Read(ctx context.Context, a *alloc.Allocator, leaseID string, opts ReadOptions) (Record, error) {
	var out Record

	err := Consistently(ctx, a, leaseID, func() (string, error) {
		r, err := build(ctx, a, leaseID, opts)
		out = r

		return r.DetailRetiredAt, err
	}, opts.Between)
	if err != nil {
		return Record{}, err
	}

	return out, nil
}

// build reads every part of one job's record once.
func build(ctx context.Context, a *alloc.Allocator, leaseID string, opts ReadOptions) (Record, error) {
	rec, err := a.Job(ctx, leaseID)
	if err != nil {
		return Record{}, err
	}

	// A PREDICTION THAT CANNOT BE READ IS SAID, NOT FATAL: the record is the
	// ledger's, and what the history would have predicted is a figure beside it.
	// Without priors it is one that could not be read, and only for a job that
	// started: PredictJob asks for none for a job that never did.
	priors := opts.Priors
	if priors == nil {
		priors = func(time.Time) (*alloc.RuntimePriors, error) { return nil, errNoPriors }
	}
	if err := alloc.PredictJob(&rec, priors); err != nil {
		rec.NotPredicted = err.Error()
	}

	measured, err := ReadUsage(ctx, a, leaseID)
	if err != nil {
		return Record{}, err
	}

	// IN THE ORDER `billet jobs show --json` HAS ALWAYS READ THEM: each is a read
	// of its own, so the order decides which of two reports committing beside the
	// build a record can show.
	guest := ReadGuest(ctx, a, leaseID)
	network := ReadEgress(ctx, a, leaseID)
	tl, unaligned := Timeline(ctx, a, rec, measured)
	parts := Parts{Job: rec, Usage: measured, Timeline: tl, Unaligned: unaligned, Guest: guest, Egress: network}
	if opts.Window != nil {
		parts.Window = WindowJSONOf(tl, unaligned, *opts.Window)
	}
	parts.Tests = ReadTests(ctx, a, leaseID)

	return Build(parts), nil
}

// ReadUsage is a lease's usage report, nil when none was recorded. A read that
// fails is an error, never no report.
func ReadUsage(ctx context.Context, a *alloc.Allocator, leaseID string) (*alloc.RecordedUsage, error) {
	u, err := a.LeaseUsage(ctx, leaseID)
	switch {
	case err == nil:
		return &u, nil
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, nil
	default:
		return nil, err
	}
}

// Consistently runs build, which builds one job's report and answers the
// retirement marker it was built with, so that the report is never missing
// detail it does not say was retired.
//
// A RETIREMENT THAT COMMITS WHILE THE REPORT IS READ takes the detail and
// writes its marker in one transaction, and a report's reads are separate, so
// the report is built first and the marker read again after: if it was written
// meanwhile, the report is built once more, now with the marker, which is never
// unset.
//
// A BUILD THAT FAILED is rebuilt too when the job is now retired: on PostgreSQL
// a usage summary and its destinations are two reads at read committed, and a
// retirement between them reads as a summary claiming rows it has not, which a
// rebuild over the retired job does not.
func Consistently(ctx context.Context, a *alloc.Allocator, leaseID string, build func() (string, error),
	between func(),
) error {
	retired, err := build()
	if between != nil {
		between()
	}
	if retired == "" {
		again, readErr := a.Job(ctx, leaseID)
		switch {
		case readErr != nil && err != nil:
			return err
		case readErr != nil:
			return readErr
		case again.DetailRetiredAt != "":
			_, err = build()
		}
	}

	return err
}
