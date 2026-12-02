package metrics

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// THE EGRESS HOST'S REFUSALS ARE COUNTED AS THEY ARE TOLD, from zero at the start (#1197),
// so a node that never refused one says so rather than saying nothing.
func TestTheEgressHostsRefusalsAreCountedAsTheyAreTold(t *testing.T) {
	t.Parallel()

	reg, err := New("node")
	if err != nil {
		t.Fatal(err)
	}

	o, err := reg.EgressObserver()
	if err != nil {
		t.Fatal(err)
	}

	srv, err := Listen(t.Context(), "127.0.0.1:0", reg.Handler(false))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()

		if err := srv.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	const family = "billet_node_egress_foreign_rules_refusals_total"

	if code, body := get(t, srv, "/metrics"); code != http.StatusOK || !strings.Contains(body, family+" 0\n") {
		t.Fatalf("/metrics answered %d without the refusals at zero:\n%s", code, body)
	}

	o.ForeignRulesRefused()
	o.ForeignRulesRefused()

	if _, body := get(t, srv, "/metrics"); !strings.Contains(body, family+" 2\n") {
		t.Errorf("two refusals told, and /metrics says:\n%s", body)
	}
}
