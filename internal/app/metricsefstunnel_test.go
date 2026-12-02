package app

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/nodeapi"
)

// EACH NODE'S EFS TUNNEL IS A GAUGE, JUDGED AS billet check JUDGES IT: a node that reached
// every target counts them reached, one that missed one counts it not reached, and one
// that never answered, or speaks an older wire, is unchecked with both counts zero; a node
// that runs no workspace is not a series, and every sample names the family with its two
// labels.
func TestEachNodesEFSTunnelIsAGauge(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)

	register := func(name string, wire int) {
		t.Helper()

		if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
			Name: name, Provider: config.ProviderFirecracker, VCPU: 4, Memory: 8 * config.GiB,
			WireMin: nodeapi.MinVersion, WireMax: wire, WireVersion: wire, RunsWorkspaces: true,
			Incarnation: name + "-1",
		}); err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}
	}

	register("reaching", nodeapi.VersionHomesProbe)
	register("missing", nodeapi.VersionHomesProbe)
	register("silent", nodeapi.VersionHomesProbe)
	register("older", nodeapi.VersionHomesProbe-1)

	const fs = "fs-0123456789abcdef0"

	a1, a2 := netip.MustParseAddr("10.2.1.10"), netip.MustParseAddr("10.2.2.10")

	for name, outcomes := range map[string][]string{
		"reaching": {nodeapi.ProbeReached, nodeapi.ProbeReached},
		"missing":  {nodeapi.ProbeReached, nodeapi.ProbeUnreachable},
	} {
		if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: name, Incarnation: name + "-1",
			FileSystem: fs, Targets: []alloc.EFSHomeProbeTarget{
				{Target: a1, Outcome: outcomes[0]}, {Target: a2, Outcome: outcomes[1]}}}); err != nil {
			t.Fatalf("RecordEFSHomeProbe %s: %v", name, err)
		}
	}

	cfg := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{FileSystemID: fs}}}}}

	base := MetricsSource{name: "ledger", read: func(context.Context) (metrics.Snapshot, error) {
		return metrics.Snapshot{}, nil
	}}

	source := withEFSTunnels(base, a, cfg, time.Now)

	if len(source.families) != 1 || source.families[0].Name != familyEFSHomeTunnel {
		t.Fatalf("the source declares %+v", source.families)
	}

	snap, err := source.read(t.Context())
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	got := map[[2]string]float64{}

	for _, s := range snap[familyEFSHomeTunnel] {
		if len(s.Labels) != len(efsTunnelFamily.Labels) {
			t.Fatalf("a sample has labels %v, the family declares %v", s.Labels, efsTunnelFamily.Labels)
		}

		got[[2]string{s.Labels[0], s.Labels[1]}] = s.Value
	}

	want := map[[2]string]float64{
		{"reaching", "reached"}: 2, {"reaching", "not_reached"}: 0, {"reaching", "unchecked"}: 0,
		{"missing", "reached"}: 1, {"missing", "not_reached"}: 1, {"missing", "unchecked"}: 0,
		{"silent", "reached"}: 0, {"silent", "not_reached"}: 0, {"silent", "unchecked"}: 1,
		{"older", "reached"}: 0, {"older", "not_reached"}: 0, {"older", "unchecked"}: 1,
		// THE LEDGER'S OWN WORKSPACE NODE, which never answered.
		{ctlNode, "reached"}: 0, {ctlNode, "not_reached"}: 0, {ctlNode, "unchecked"}: 1,
	}

	if len(got) != len(want) {
		t.Errorf("the gauge has %d series, want %d: %v", len(got), len(want), got)
	}

	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s %s = %v, want %v", k[0], k[1], got[k], v)
		}
	}

	// HOMES NOT ON EFS: the source is as it was.
	if plain := withEFSTunnels(base, a, &config.Config{}, time.Now); len(plain.families) != 0 {
		t.Errorf("a deployment without EFS homes declares %+v", plain.families)
	}
}
