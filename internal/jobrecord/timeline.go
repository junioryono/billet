package jobrecord

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/usage"
)

// Timeline is a lease's stored series on the host's clock, or why there is
// none.
func Timeline(ctx context.Context, a *alloc.Allocator, rec alloc.JobRecord, measured *alloc.RecordedUsage,
) (*usage.Timeline, string) {
	tl, why, err := timeline(ctx, a, rec, measured)
	if err != nil {
		return nil, "the usage series could not be read: " + strconv.Quote(err.Error())
	}

	return tl, why
}

// timeline is Timeline with a series the ledger could not read as an error.
func timeline(ctx context.Context, a *alloc.Allocator, rec alloc.JobRecord, measured *alloc.RecordedUsage,
) (*usage.Timeline, string, error) {
	if measured == nil {
		return nil, "no usage report was recorded", nil
	}
	series, err := a.LeaseUsageSeries(ctx, rec.LeaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound) && rec.DetailRetiredAt != "":
		return nil, DetailRetired(rec), nil
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, "the usage report came with no series", nil
	case err != nil:
		return nil, "", err
	}
	tl, err := usage.TimelineOf(series.Codec, series.Data)
	switch {
	case errors.Is(err, usage.ErrNoClock):
		return nil, "the series was recorded without its start on the host's clock (by a node, or for a " +
			"control plane, older than wire 28), so no step can be placed on it", nil
	case err != nil:
		return nil, "the usage series could not be decoded: " + strconv.Quote(err.Error()), nil
	}

	return &tl, "", nil
}

// DetailRetired says that a job's per-sample series, destinations and guest
// report were deleted past the deployment's retention, and when.
func DetailRetired(rec alloc.JobRecord) string {
	return "retired " + rec.DetailRetiredAt + ", past server.job_detail_retention: the per-sample series, " +
		"the destinations, the egress report and the guest report are gone, and the usage summary is kept"
}

// MaxGapsListed bounds the gaps a JSON record lists; past it, the rest are a
// count and a total. A series whose sampler failed every other read marks tens
// of thousands, and a record of them would bury everything else.
const MaxGapsListed = 1000

// SeriesJSON is the series' account of its own sampling in a JSON record: its
// first and last sample on the host's clock, how many samples it holds, how
// long it did not see in all, and each interval it did not see, the first
// MaxGapsListed of them, with GapsMore the count past those.
type SeriesJSON struct {
	First        string    `json:"first"`
	Last         string    `json:"last"`
	Samples      int       `json:"samples"`
	UnseenMillis int64     `json:"unseen_ms"`
	Gaps         []GapJSON `json:"gaps"`
	GapsMore     int       `json:"gaps_more"`
}

// GapJSON is one interval the series did not see.
type GapJSON struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Millis int64  `json:"ms"`
	Cause  string `json:"cause"`
}

// SeriesJSONOf is a series' account of its own sampling, or nil with no series
// on the host's clock.
func SeriesJSONOf(tl *usage.Timeline) *SeriesJSON {
	if tl == nil || len(tl.Points) == 0 {
		return nil
	}
	at := func(p usage.Point) string {
		return WallStamp(tl.First.Add(time.Duration(p.OffsetMillis) * time.Millisecond))
	}
	out := &SeriesJSON{First: at(tl.Points[0]), Last: at(tl.Points[len(tl.Points)-1]), Samples: len(tl.Points)}
	out.Gaps, out.GapsMore, out.UnseenMillis = GapsJSONOf(tl.Gaps())

	return out
}

// SeriesUnavailable is why a record has no series on the host's clock, empty
// when it has one or nothing is known of why.
func SeriesUnavailable(tl *usage.Timeline, unaligned string) string {
	switch {
	case tl == nil:
		return unaligned
	case len(tl.Points) == 0:
		return "the series holds no samples"
	default:
		return ""
	}
}

// GapsJSONOf lists gaps for a JSON record, the first MaxGapsListed of them,
// and answers how many more there are and how long all of them lasted. An
// empty list is an empty array, never null: a series that saw everything says
// so.
func GapsJSONOf(gaps []usage.Gap) ([]GapJSON, int, int64) {
	out := []GapJSON{}
	var unseen time.Duration
	for i, g := range gaps {
		unseen += g.Length()
		if i < MaxGapsListed {
			out = append(out, GapJSON{From: WallStamp(g.From), To: WallStamp(g.To),
				Millis: g.Length().Milliseconds(), Cause: g.Cause.String()})
		}
	}

	return out, max(len(gaps)-MaxGapsListed, 0), unseen.Milliseconds()
}

// GapsWithin is every gap that overlaps from..to, cut to it.
func GapsWithin(gaps []usage.Gap, from, to time.Time) []usage.Gap {
	var out []usage.Gap
	for _, g := range gaps {
		lo, hi := g.From, g.To
		if lo.Before(from) {
			lo = from
		}
		if hi.After(to) {
			hi = to
		}
		if hi.After(lo) {
			out = append(out, usage.Gap{From: lo, To: hi, Cause: g.Cause})
		}
	}

	return out
}

// WallStamp is a wall time as a JSON record writes it.
func WallStamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
