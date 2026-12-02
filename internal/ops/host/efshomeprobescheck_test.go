package host

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE'S TUNNEL IS PROVED ONLY BY ITS OWN RECENT ANSWER, OF THIS FILE SYSTEM, EVERY TARGET
// REACHED: anything else is a refusal naming the node, and a node that runs no workspace,
// or one no longer listed, is not asked about. No node yet is said, and passes.
func TestTheCheckJudgesEachNodesTunnelByItsLastAnswer(t *testing.T) {
	t.Parallel()

	const fs = "fs-0123456789abcdef0"

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	a, b := netip.MustParseAddr("10.2.0.10"), netip.MustParseAddr("10.2.1.10")

	node := func(name string, wire int) alloc.WorkspaceNode {
		return alloc.WorkspaceNode{Name: name, Runs: true, Wire: wire}
	}

	probe := func(name, fileSystem string, age time.Duration, outcomes ...string) alloc.EFSHomeProbe {
		p := alloc.EFSHomeProbe{Node: name, FileSystem: fileSystem, ProbedAt: now.Add(-age)}
		for i, o := range outcomes {
			p.Targets = append(p.Targets, alloc.EFSHomeProbeTarget{Target: []netip.Addr{a, b}[i], Outcome: o})
		}

		return p
	}

	run := func(nodes []alloc.WorkspaceNode, probes []alloc.EFSHomeProbe) (string, error) {
		var out bytes.Buffer

		err := reportEFSHomeProbes(cli.Env{Stdout: &out}, fs, nodes, probes, now)

		return out.String(), err
	}

	// PASSES: every target reached, recently, of this file system; a node that runs no
	// workspace and a row of a node no longer listed are passed over.
	idle := alloc.WorkspaceNode{Name: "builder", Wire: nodeapi.VersionHomesProbe}

	out, err := run([]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe), idle},
		[]alloc.EFSHomeProbe{probe("node-a", fs, 2*time.Minute, nodeapi.ProbeReached, nodeapi.ProbeReached),
			probe("gone", fs, time.Hour, nodeapi.ProbeUnreachable)})
	if err != nil {
		t.Fatalf("a node that reached every target was refused: %v", err)
	}

	if !strings.Contains(out, "node node-a reached 10.2.0.10, 10.2.1.10 over TLS, 2m0s ago") ||
		strings.Contains(out, "proved") {
		t.Errorf("the check said %q", out)
	}

	if out, err := run(nil, nil); err != nil || !strings.Contains(out, "no node runs workspaces yet") {
		t.Errorf("with no node the check answered %v and said %q", err, out)
	}

	for name, c := range map[string]struct {
		nodes  []alloc.WorkspaceNode
		probes []alloc.EFSHomeProbe
		says   string
	}{
		"no answer": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)}, nil,
			"has not answered a probe"},
		"an old answer": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, 31*time.Minute, nodeapi.ProbeReached)}, "more than 30m0s ago"},
		"another file system": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", "fs-00000000000000000", time.Minute, nodeapi.ProbeReached)},
			"last probed against fs-00000000000000000"},
		"an older wire": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe-1)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeReached)}, "older than the probe's"},
		"a target unreachable": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeReached, nodeapi.ProbeUnreachable)},
			"did not reach mount target 10.2.1.10: no TCP connection"},
		"a target refused at TLS": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeTLS)}, "its TLS handshake failed"},
	} {
		if _, err := run(c.nodes, c.probes); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: the check answered %v, want it refused saying %q", name, err, c.says)
		}
	}
}
