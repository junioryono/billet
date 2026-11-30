package fleetops

import (
	"io"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/usage"
)

// renderJobJSON writes one job's record from its parts as `billet jobs show
// --json` does, through jobrecord, which builds the record for the command and
// the control plane's API alike.
func renderJobJSON(w io.Writer, rec alloc.JobRecord, u *alloc.RecordedUsage, tl *usage.Timeline, unaligned string,
	g *jobrecord.Guest, network jobrecord.Egress, tests jobrecord.Tests, win *jobrecord.WindowJSON,
) error {
	return jobrecord.Build(jobrecord.Parts{Job: rec, Usage: u, Timeline: tl, Unaligned: unaligned, Guest: g,
		Egress: network, Tests: tests, Window: win}).Encode(w)
}

// jobJSON and cacheJSON are the record and its cache member as these tests
// decode `billet jobs show --json`.
type (
	jobJSON   = jobrecord.Record
	cacheJSON = jobrecord.Cache
)
