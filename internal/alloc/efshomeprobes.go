package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// EFSHomeProbe is a node's last answer to whether its tunnel reaches the EFS homes
// (migration 109, #1184): the file system it was asked of, when the answer came, and each
// mount target's outcome, nodeapi's closed set.
type EFSHomeProbe struct {
	Node string
	// Incarnation is the node process that answered; only the one the node presents now
	// may record an answer, and only its answer is listed.
	Incarnation string
	FileSystem  string
	ProbedAt    time.Time
	Targets     []EFSHomeProbeTarget
	// Unreadable is why the row did not read back (one written by a later billet, say),
	// with nothing else of it read but the node: that node's tunnel is could-not-tell,
	// and every other node's is still read.
	Unreadable string
}

// EFSHomeProbeTarget is one mount target's outcome.
type EFSHomeProbeTarget struct {
	Target  netip.Addr
	Outcome string
}

// maxProbeTargets bounds a probe's targets, the wire's own bound.
const maxProbeTargets = 16

// RecordEFSHomeProbe records a node's answer, replacing the one before it: one statement,
// so a node's answer is never half written.
func (a *Allocator) RecordEFSHomeProbe(ctx context.Context, p EFSHomeProbe) error {
	packed, err := packProbeTargets(p.Targets)

	switch {
	case err != nil:
		return err
	case p.Node == "" || p.Incarnation == "" || p.FileSystem == "":
		return errors.New("alloc: an EFS home probe names its node, the process that answered and its file system")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).UpsertEFSHomeProbe(ctx, ledgerdb.UpsertEFSHomeProbeParams{Node: p.Node,
			Incarnation: p.Incarnation, FileSystemID: p.FileSystem, Outcomes: packed, ProbedAt: ts(a.now())})

		switch {
		case err != nil:
			return fmt.Errorf("alloc: record node %s's EFS home probe: %w", p.Node, err)
		case n == 0:
			return fmt.Errorf("alloc: node %s no longer presents the process that answered its EFS home probe, "+
				"which is not recorded", p.Node)
		}

		return nil
	})
}

// EFSHomeProbes is every node's last answer, by node. A row that does not read back is
// an error, never an answer of fewer targets.
func (a *Allocator) EFSHomeProbes(ctx context.Context) ([]EFSHomeProbe, error) {
	var out []EFSHomeProbe

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListEFSHomeProbes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the EFS home probes: %w", err)
		}

		for _, r := range rows {
			// A ROW THAT DOES NOT READ BACK IS NO ANSWER, never one of fewer targets, and one
			// node's says nothing of another's.
			targets, err := unpackProbeTargets(r.Outcomes)
			if err != nil {
				out = append(out, EFSHomeProbe{Node: r.Node, Unreadable: "its targets do not read: " + err.Error()})

				continue
			}

			at, err := time.Parse(timestampFormat, r.ProbedAt)
			if err != nil {
				out = append(out, EFSHomeProbe{Node: r.Node, Unreadable: "its time does not read"})

				continue
			}

			out = append(out, EFSHomeProbe{Node: r.Node, FileSystem: r.FileSystemID, ProbedAt: at, Targets: targets})
		}

		return nil
	})

	return out, err
}

// probeOutcomes are the outcomes a target's probe may record, nodeapi's.
var probeOutcomes = []string{"reached", "unreachable", "tls", "refused", "timeout"}

// packProbeTargets is targets as one column: "<address> <outcome>" joined by ";", in
// order, refusing what would not read back.
func packProbeTargets(targets []EFSHomeProbeTarget) (string, error) {
	if len(targets) == 0 || len(targets) > maxProbeTargets {
		return "", fmt.Errorf("alloc: an EFS home probe names %d mount targets, and it names 1 to %d", len(targets),
			maxProbeTargets)
	}

	parts := make([]string, 0, len(targets))

	for _, t := range targets {
		if !t.Target.Is4() || !slices.Contains(probeOutcomes, t.Outcome) {
			return "", errors.New("alloc: an EFS home probe's target is not an IPv4 address with an outcome billet " +
				"defines")
		}

		parts = append(parts, t.Target.String()+" "+t.Outcome)
	}

	return strings.Join(parts, ";"), nil
}

// unpackProbeTargets reads packProbeTargets' column back, refusing anything it would not
// have written.
func unpackProbeTargets(packed string) ([]EFSHomeProbeTarget, error) {
	parts := strings.Split(packed, ";")
	if len(parts) == 0 || len(parts) > maxProbeTargets {
		return nil, errors.New("not a probe's targets")
	}

	out := make([]EFSHomeProbeTarget, 0, len(parts))

	for _, p := range parts {
		addr, outcome, ok := strings.Cut(p, " ")

		target, err := netip.ParseAddr(addr)
		if !ok || err != nil || !target.Is4() || !slices.Contains(probeOutcomes, outcome) {
			return nil, errors.New("not a probe's targets")
		}

		out = append(out, EFSHomeProbeTarget{Target: target, Outcome: outcome})
	}

	return out, nil
}
