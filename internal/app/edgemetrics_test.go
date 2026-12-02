package app

import (
	"testing"

	"github.com/junioryono/billet/internal/metrics"
)

// EDGEMETRICS' ATTACH POINTS THE CONTROL PLANE'S COUNTER AT THE ENDPOINT (ADR-045).
// That the edge it then serves counts on it is internal/e2e's
// TestAWorkspacesPreviewReachesItsGuestOverTheRelay, which breaches a preview and
// reads the endpoint.
func TestEdgeMetricsPointsThePlanesCounterAtTheEndpoint(t *testing.T) {
	t.Parallel()

	reg, err := metrics.New("server")
	if err != nil {
		t.Fatal(err)
	}
	cp := &ControlPlane{previewObserver: &previewCounter{}}
	if err := cp.EdgeMetrics().attach(reg); err != nil {
		t.Fatal(err)
	}
	if cp.previewObserver.to.Load() == nil {
		t.Fatal("EdgeMetrics' attach left the control plane's counter counting nowhere")
	}
}
