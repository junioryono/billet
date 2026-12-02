package app

import (
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/metrics"
)

// The edge tells its breaches of the preview contract through edge.PreviewObserver,
// which internal/metrics satisfies without importing the edge.
var _ edge.PreviewObserver = (*metrics.EdgeObserver)(nil)

// EdgeMetrics is the edge's breaches of the preview contract (ADR-045) as metrics:
// what a front end covering the preview domain adds, counted by reason as the edge
// takes it out. Attached before the edge is served, which reads it then; a control
// plane that serves no edge, or no previews, counts none.
func (cp *ControlPlane) EdgeMetrics() MetricsSource {
	return MetricsSource{
		name: "edge",
		attach: func(reg *metrics.Registry) error {
			o, err := reg.EdgeObserver(edge.PreviewBreaches())
			if err != nil {
				return err
			}
			cp.previewObserver = o

			return nil
		},
	}
}
