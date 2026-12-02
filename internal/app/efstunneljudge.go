package app

import (
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
)

// EFSProbeStale is how old a node's last answer to a probe of its EFS tunnel may be: three
// of the controller's probes, asked every ten minutes, missed. An older answer is
// could-not-tell, never reached.
const EFSProbeStale = 30 * time.Minute

// efsProbeSkew is how far ahead of the reader's clock an answer may be dated before the two
// clocks are taken to disagree.
const efsProbeSkew = time.Minute

// EFSTunnelVerdict is what a node's last answer says of its tunnel to the EFS homes
// (#1184): the mount targets it reached over TLS and those it did not, or, when its tunnel
// could not be told, why, with neither list.
type EFSTunnelVerdict struct {
	Reached    []alloc.EFSHomeProbeTarget
	NotReached []alloc.EFSHomeProbeTarget
	// Unchecked is why the tunnel could not be told, "" when it was.
	Unchecked string
}

// JudgeEFSTunnel is a node's verdict from its last answer, the one rule billet check and
// the control plane's gauge both read: an answer of the node's current process (answered,
// as alloc.EFSHomeProbes lists only those), of this file system, within EFSProbeStale and
// not dated after now, from a node at the probe's wire. Anything else is could-not-tell.
func JudgeEFSTunnel(n alloc.WorkspaceNode, p alloc.EFSHomeProbe, answered bool, fileSystem string, now time.Time,
) EFSTunnelVerdict {
	switch {
	case n.Wire < nodeapi.VersionHomesProbe:
		return EFSTunnelVerdict{Unchecked: fmt.Sprintf("it speaks wire %d, older than the probe's %d: upgrade it",
			n.Wire, nodeapi.VersionHomesProbe)}
	case !answered:
		return EFSTunnelVerdict{Unchecked: "it has not answered a probe since it registered: is node.efs_homes " +
			"set, and is the controller running?"}
	case p.Unreadable != "":
		return EFSTunnelVerdict{Unchecked: "its last answer does not read back (" + p.Unreadable + "), as one " +
			"a later billet wrote would not"}
	case p.FileSystem != fileSystem:
		return EFSTunnelVerdict{Unchecked: fmt.Sprintf("it was last probed against %s, not %s", p.FileSystem,
			fileSystem)}
	case now.Sub(p.ProbedAt) > EFSProbeStale:
		return EFSTunnelVerdict{Unchecked: fmt.Sprintf("it last answered at %s, more than %s ago: is the "+
			"controller running?", p.ProbedAt.UTC().Format(time.RFC3339), EFSProbeStale)}
	case p.ProbedAt.After(now.Add(efsProbeSkew)):
		return EFSTunnelVerdict{Unchecked: fmt.Sprintf("its last answer is dated %s, later than this clock, so how "+
			"old it is could not be told", p.ProbedAt.UTC().Format(time.RFC3339))}
	}

	var v EFSTunnelVerdict

	for _, t := range p.Targets {
		if t.Outcome == nodeapi.ProbeReached {
			v.Reached = append(v.Reached, t)
		} else {
			v.NotReached = append(v.NotReached, t)
		}
	}

	return v
}
