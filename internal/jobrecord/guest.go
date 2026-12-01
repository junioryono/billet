package jobrecord

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/guestreport"
	"github.com/junioryono/billet/internal/humanize"
)

// GuestBanner is said wherever a number the job's guest reported is shown.
const GuestBanner = "Reported by the job's own VM. The job runs as root there and can change any " +
	"of it; billet does not act on it."

// GuestNeverContacted is the verdict of a row that saw neither the agent's hello
// nor any batch from it.
const GuestNeverContacted = "the guest never contacted the node (an image older than the agent, " +
	"or an agent that did not start)"

// GuestVerdict is what a lease's guest report row says, as one word a program
// reads.
type GuestVerdict string

// The verdicts. Every one but the last three is could-not-tell about the guest's
// numbers, each for its own reason.
const (
	GuestUnreadable      GuestVerdict = "unreadable"
	GuestSilent          GuestVerdict = "never_contacted"
	GuestNothingAccepted GuestVerdict = "nothing_accepted"
	GuestNotKept         GuestVerdict = "not_kept"
	GuestUndecodable     GuestVerdict = "undecodable"
	GuestNodeRestarted   GuestVerdict = "node_restarted"
	GuestPartial         GuestVerdict = "partial"
	GuestComplete        GuestVerdict = "complete"
)

// Guest is a lease's guest report row as read and judged. A lease with no row
// has none (nil).
type Guest struct {
	// Row is the ledger's row; unset when it could not be read.
	Row      alloc.RecordedGuestReport
	Readable bool
	Verdict  GuestVerdict
	Why      string
	// Report is the guest's decoded report, nil unless the verdict is
	// GuestNodeRestarted, GuestPartial or GuestComplete.
	Report *guestreport.Report
	// FinalKept says the agent's last batch is in the report, so what only it
	// carries (the test results) can be told.
	FinalKept bool
}

// ReadGuest reads and judges what a lease's guest reported. Nil is no row; a
// row the ledger cannot read back is a verdict of its own, never no row.
func ReadGuest(ctx context.Context, a *alloc.Allocator, leaseID string) *Guest {
	g, err := readGuest(ctx, a, leaseID)
	if err != nil {
		return &Guest{Verdict: GuestUnreadable,
			Why: "the ledger's row could not be read: " + strconv.Quote(err.Error())}
	}

	return g
}

// readGuest is ReadGuest with a row the ledger could not read as an error.
func readGuest(ctx context.Context, a *alloc.Allocator, leaseID string) (*Guest, error) {
	row, err := a.LeaseGuestReport(ctx, leaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, nil //nolint:nilnil // no report recorded is a state, not an error
	case err != nil:
		return nil, err
	}

	return JudgeGuest(row), nil
}

// JudgeGuest is a readable row's verdict, and its report when it has one that
// decodes.
//
// NOTHING ACCEPTED IS NEVER A REPORT OF ZEROS, and data that does not decode is
// never an empty report: each says why there is nothing to show.
func JudgeGuest(row alloc.RecordedGuestReport) *Guest { return judgeGuest(row, guestreport.Decode) }

// JudgeGuestHead is JudgeGuest from the report's head alone (guestreport.DecodeHead),
// and a Report holding the head and its samples, with no process samples, steps or
// tests. Its verdict is JudgeGuest's, which reads only the head, for every report
// but one whose only fault lies after its samples: that DecodeHead reads, so this
// judges it on its head where JudgeGuest calls it undecodable. What reads a job's
// samples for many jobs reads them here, never the whole report each time (#1016).
func JudgeGuestHead(row alloc.RecordedGuestReport) *Guest {
	return judgeGuest(row, guestreport.DecodeHead)
}

func judgeGuest(row alloc.RecordedGuestReport, decode func([]byte) (guestreport.Report, error)) *Guest {
	g := &Guest{Row: row, Readable: true}
	switch {
	case row.Accepted == 0 && !row.Hello:
		g.Verdict, g.Why = GuestSilent, GuestNeverContacted
		return g
	case row.Accepted == 0:
		g.Verdict = GuestNothingAccepted
		g.Why = fmt.Sprintf("the agent asked the node for its limits, and the node accepted none of its "+
			"batches (%d refused), so there is no report to show", row.Refused)
		return g
	case len(row.Data) == 0:
		g.Verdict = GuestNotKept
		g.Why = fmt.Sprintf("the node accepted %d batches and could not keep them (%s dropped), so there "+
			"is no report to show", row.Accepted, humanize.Bytes(row.DroppedBytes))
		return g
	case row.Codec != guestreport.Codec:
		g.Verdict = GuestUndecodable
		g.Why = fmt.Sprintf("the report is in codec %d, which this billet does not read, so there is "+
			"nothing to show", row.Codec)
		return g
	}
	r, err := decode(row.Data)
	if err != nil {
		// A REFUSAL QUOTES NOTHING THE GUEST WROTE: guestreport builds its text
		// from its own field names.
		g.Verdict = GuestUndecodable
		g.Why = "the report could not be decoded (" + err.Error() + "), so there is nothing to show"
		return g
	}
	g.Report = &r

	// THE LAST BATCH ARRIVING IS NOT ITS BEING KEPT: the node counts it final as
	// it accepts it, and then can drop it past what it assembles, or the merge can
	// refuse it. It is in the report only when every batch the node accepted is:
	// the kept and the repeated account for all of them, since a batch the merge
	// refused, a resend with other content and one dropped past the assembly each
	// leave one unaccounted for.
	whole := r.Batches+r.Duplicates == row.Accepted
	g.FinalKept = row.FinalSeen && whole
	notKept := fmt.Sprintf("not every batch the node accepted is in the report (%d accepted, %d kept, %d "+
		"refused by the merge), so it may end before the job did", row.Accepted, r.Batches, r.Refused)
	missing := ""
	if r.Missing > 0 {
		missing = fmt.Sprintf("; %d of the agent's batch numbers between its first and last are carried by "+
			"no batch the node merged", r.Missing)
	}
	// WHAT THE NODE RECORDED, NEVER WHAT THE AGENT DID: a last batch the node
	// refused, or accepted before a restart, leaves no record of it, so its
	// absence says the node did not accept it, not that it never arrived.
	switch {
	case row.NodeRestarted:
		g.Verdict = GuestNodeRestarted
		g.Why = "node restarted: the node restarted while the job ran, so the batches it held before then " +
			"were lost and the report starts after the restart"
		switch {
		case !row.FinalSeen:
			g.Why += "; the node has no record of accepting the agent's last batch either, so the report may " +
				"end before the job did"
		case !whole:
			g.Why += "; and " + notKept
		}
	case !row.FinalSeen:
		g.Verdict = GuestPartial
		g.Why = "partial: the node has no record of accepting the agent's last batch, so the report may end " +
			"before the job did"
	case !whole:
		g.Verdict = GuestPartial
		g.Why = "partial: the node accepted the agent's last batch, but " + notKept
	default:
		g.Verdict = GuestComplete
		g.Why = "complete: the node accepted the agent's last batch, the report holds every batch the node " +
			"accepted, and the node did not restart while the job ran"
	}
	g.Why += missing

	return g
}

// GuestJSON is the guest member of a job's record: null when no row was
// recorded.
type GuestJSON struct {
	Notice  string `json:"notice"`
	Verdict string `json:"verdict"`
	Why     string `json:"why"`
	// Channel is what the node counted, null when the row could not be read.
	Channel *GuestChannelJSON `json:"channel"`
	// Report is the guest's decoded report, null when there is none to show.
	Report *guestreport.Report `json:"report"`
}

// GuestChannelJSON is the row's own fields. An empty time is one the node did
// not record.
type GuestChannelJSON struct {
	Node          string `json:"node"`
	RecordedAt    string `json:"recorded_at"`
	AgentVersion  string `json:"agent_version"`
	Schema        int    `json:"schema"`
	Codec         int    `json:"codec"`
	EncodedBytes  int    `json:"encoded_bytes"`
	Accepted      int64  `json:"accepted"`
	Refused       int64  `json:"refused"`
	DroppedBytes  int64  `json:"dropped_bytes"`
	Hello         bool   `json:"hello"`
	FinalSeen     bool   `json:"final_seen"`
	NodeRestarted bool   `json:"node_restarted"`
	FirstReceived string `json:"first_received"`
	LastReceived  string `json:"last_received"`
}

// GuestJSONOf is a lease's guest member: nil with no row.
func GuestJSONOf(g *Guest) *GuestJSON {
	if g == nil {
		return nil
	}
	out := &GuestJSON{Notice: GuestBanner, Verdict: string(g.Verdict), Why: g.Why, Report: g.Report}
	if g.Readable {
		row := g.Row
		at := func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.UTC().Format(time.RFC3339Nano)
		}
		out.Channel = &GuestChannelJSON{Node: row.Node, RecordedAt: row.RecordedAt, AgentVersion: row.AgentVersion,
			Schema: row.Schema, Codec: row.Codec, EncodedBytes: len(row.Data), Accepted: row.Accepted,
			Refused: row.Refused, DroppedBytes: row.DroppedBytes, Hello: row.Hello, FinalSeen: row.FinalSeen,
			NodeRestarted: row.NodeRestarted, FirstReceived: at(row.FirstReceived), LastReceived: at(row.LastReceived)}
	}

	return out
}
