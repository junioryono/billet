package jobrecord

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/guestreport"
)

// Tests is what a job's kept test results say, already worded, or why there are
// none.
type Tests struct {
	Why     string
	Results *guestreport.TestResults
}

// ReadTests reads and decodes a lease's kept test results. No row and one that
// cannot be read each say so: neither is a job with no tests.
func ReadTests(ctx context.Context, a *alloc.Allocator, leaseID string) Tests {
	t, err := readTests(ctx, a, leaseID)
	if err != nil {
		return Tests{Why: "could not tell: the ledger's row could not be read: " + strconv.Quote(err.Error())}
	}

	return t
}

// readTests is ReadTests with a row the ledger could not read as an error.
func readTests(ctx context.Context, a *alloc.Allocator, leaseID string) (Tests, error) {
	rec, err := a.LeaseTestResults(ctx, leaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return Tests{Why: "no test cases recorded (the agent found none, the node or its VM's image is older " +
			"than this, or they were deleted past server.test_results_retention)"}, nil
	case err != nil:
		return Tests{}, err
	}

	return decodeTests(rec), nil
}

// decodeTests is a readable row's tests, or why there are none to show.
func decodeTests(rec alloc.RecordedTestResults) Tests {
	if rec.Codec != guestreport.Codec {
		return Tests{Why: fmt.Sprintf("could not tell: they are in codec %d, which this billet does not read", rec.Codec)}
	}
	results, err := guestreport.DecodeTestResults(rec.Data)
	if err != nil {
		// A REFUSAL QUOTES NOTHING THE GUEST WROTE: guestreport builds its text from its
		// own field names.
		return Tests{Why: "could not tell: they could not be decoded (" + err.Error() + ")"}
	}

	return Tests{Results: &results}
}

// TestsJSON is the tests member of a job's record: Results is null with Why
// saying why, and Notice labels them as the guest's.
type TestsJSON struct {
	Notice  string                   `json:"notice"`
	Why     string                   `json:"why,omitempty"`
	Results *guestreport.TestResults `json:"results"`
}

// TestsJSONOf is a job's tests member.
func TestsJSONOf(t Tests) TestsJSON {
	return TestsJSON{Notice: GuestBanner, Why: t.Why, Results: t.Results}
}
