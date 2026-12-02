package host

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// probeLedger is the ledger the check reads: a node that runs workspaces, at the probe's
// wire, which has not answered a probe.
type probeLedger struct {
	// probesErr fails the read of the probes, as a row that does not read back does.
	probesErr error
}

func (probeLedger) WorkspaceNodes(context.Context) ([]alloc.WorkspaceNode, error) {
	return []alloc.WorkspaceNode{{Name: "node-a", Runs: true, Wire: nodeapi.VersionHomesProbe}}, nil
}

func (l probeLedger) EFSHomeProbes(context.Context) ([]alloc.EFSHomeProbe, error) {
	return nil, l.probesErr
}

// A NODE'S UNPROVED TUNNEL IS REPORTED AND NEVER REFUSED, in maintenance or out: the
// converge that upgrades a control plane before its nodes, and the one that starts a
// controller stopped long enough for every answer to age, run billet check before the
// controller that asks them is running. An unreadable probe the same.
func TestTheNodesTunnelsAreReportedNeverRefused(t *testing.T) {
	t.Parallel()

	e := checkEFSConfig()
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir(),
		Workspaces: &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &e}}}}

	var out bytes.Buffer

	if err := checkEFSHomes(t.Context(), cli.Env{Stdout: &out}, cfg, probeLedger{}, true); err != nil {
		t.Fatalf("a node's unproved tunnel refused the check: %v", err)
	}

	if !strings.Contains(out.String(), "UNCHECKED") || !strings.Contains(out.String(), "node-a") ||
		strings.Contains(out.String(), "proved") || strings.Contains(out.String(), "NOT REACHED") {
		t.Errorf("the check said %q, without the node's unproved tunnel", out.String())
	}

	// AN UNREADABLE PROBE THE SAME: said, and never read as reached.
	unreadable := probeLedger{probesErr: errors.New("alloc: node node-a's EFS home probe: a malformed outcome")}

	out.Reset()

	if err := checkEFSHomes(t.Context(), cli.Env{Stdout: &out}, cfg, unreadable, true); err != nil ||
		!strings.Contains(out.String(), "UNCHECKED") || !strings.Contains(out.String(), "could not read") ||
		strings.Contains(out.String(), "proved") {
		t.Errorf("an unreadable probe = %v, said %q", err, out.String())
	}

	if notReached, unchecked := checkEFSHomeProbes(t.Context(), cli.Env{Stdout: &out}, e.FileSystemID, nil,
		unreadable); notReached != nil || unchecked == nil {
		t.Errorf("an unreadable probe was judged %v not reached and %v unchecked, want could-not-tell", notReached,
			unchecked)
	}
}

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

	targets := []string{a.String(), b.String()}

	run := func(nodes []alloc.WorkspaceNode, probes []alloc.EFSHomeProbe) (string, error) {
		var out bytes.Buffer

		notReached, unchecked := reportEFSHomeProbes(cli.Env{Stdout: &out}, fs, targets, nodes, probes, now)

		return out.String(), errors.Join(notReached, unchecked)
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
		"an older wire": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe-1)}, nil,
			"older than the probe's"},
		"an old answer": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, 31*time.Minute, nodeapi.ProbeReached)}, "more than 30m0s ago"},
		"another file system": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", "fs-00000000000000000", time.Minute, nodeapi.ProbeReached)},
			"last probed against fs-00000000000000000"},
		"a target unreachable": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeReached, nodeapi.ProbeUnreachable)},
			"did not reach mount target 10.2.1.10: no TCP connection"},
		"a target refused at TLS": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeTLS, nodeapi.ProbeReached)},
			"did not reach mount target 10.2.0.10: its TLS handshake failed"},
		"a mount target added since": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, time.Minute, nodeapi.ProbeReached)},
			"did not ask mount target 10.2.1.10"},
		"an answer from the future": {[]alloc.WorkspaceNode{node("node-a", nodeapi.VersionHomesProbe)},
			[]alloc.EFSHomeProbe{probe("node-a", fs, -10*time.Minute, nodeapi.ProbeReached, nodeapi.ProbeReached)},
			"later than this clock"},
	} {
		if _, err := run(c.nodes, c.probes); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: the check answered %v, want it refused saying %q", name, err, c.says)
		}

		// EACH IN ITS OWN ANSWER: only a target a node did not reach is NOT REACHED, and
		// everything else could not be told.
		notReached, unchecked := reportEFSHomeProbes(cli.Env{Stdout: &bytes.Buffer{}}, fs, targets, c.nodes,
			c.probes, now)

		wantNotReached := strings.HasPrefix(c.says, "did not reach")
		if (notReached != nil) != wantNotReached || (unchecked != nil) == wantNotReached {
			t.Errorf("%s: answered not reached %v and unchecked %v", name, notReached, unchecked)
		}
	}
}
