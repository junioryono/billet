package metrics

import (
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
)

// EgressObserver counts what the node's egress host refused. It is told through a
// function the egress host is given, so neither package imports the other.
type EgressObserver struct {
	foreign prometheus.Counter
}

// EgressObserver registers and returns the egress host's counters, each reported from
// the start at zero.
func (r *Registry) EgressObserver() (*EgressObserver, error) {
	o := &EgressObserver{
		foreign: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "billet_node_egress_foreign_rules_refusals_total",
			Help: "Guests' network attaches this node refused because the interface they were given carries rules " +
				"an earlier process left that this node holds no record of, on a device that is there or could not " +
				"be told (#1197): perhaps another deployment's running guest. `billet check` names each.",
		}),
	}

	if err := r.reg.Register(o.foreign); err != nil {
		return nil, fmt.Errorf("metrics: register the egress host's: %w", err)
	}

	return o, nil
}

// ForeignRulesRefused counts one attach refused for rules this node holds no record of.
func (o *EgressObserver) ForeignRulesRefused() {
	o.foreign.Inc()
}
