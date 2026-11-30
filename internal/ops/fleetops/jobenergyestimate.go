package fleetops

import (
	"fmt"

	"github.com/junioryono/billet/internal/cloudenergy"
)

// estimateText is how a report words an estimate: the figure, then how it was
// made, so it is never read without the word estimated. Whether a job has one
// is jobrecord.EnergyEstimate's.
func estimateText(e cloudenergy.Estimate) string {
	return estimateJoules(e.Microjoules) + ", " + e.Method()
}

// estimateJoules words an estimate's energy as joules does, with the
// significant figures it would otherwise round to 0.0 J: an estimate is only
// ever made of something, so it never reads as nothing.
func estimateJoules(microjoules int64) string {
	if microjoules < 50_000 {
		return fmt.Sprintf("%.3g J", float64(microjoules)/1e6)
	}

	return joules(microjoules)
}
