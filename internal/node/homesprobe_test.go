package node

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// aHomeProbe is the plane's probe of an EFS node, at two mount targets.
func aHomeProbe() *nodeapi.HomeProbe {
	d := anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01").Home.EFS

	return &nodeapi.HomeProbe{EFS: d}
}

// A NODE ANSWERS THE PLANE'S PROBE WITH EACH MOUNT TARGET'S OUTCOME, IN THE PROBE'S ORDER,
// asked of its EFS attacher under the probe's own credential, and touches no workspace.
func TestANodeAnswersTheProbeOfItsEFSHomes(t *testing.T) {
	t.Parallel()

	homes := &efsTestHomes{}
	r, host := efsRunner(t, homes)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandHomesProbe,
		nodeapi.WorkspaceCommand{HomeProbe: aHomeProbe()}, false)
	if !res.OK {
		t.Fatalf("the probe answered %+v (%s)", res.Workspace, res.Error)
	}

	got := res.Workspace.Probes
	if len(got) != 2 || got[0].Target != "10.2.0.10" || got[1].Target != "10.2.1.10" ||
		got[0].Outcome != nodeapi.ProbeReached {
		t.Errorf("the node answered %+v, want each target reached in the probe's order", got)
	}

	if len(homes.probed) != 1 || homes.probed[0].AccessKeyID != "ASIAEXAMPLEEXAMPLE01" ||
		homes.probed[0].SessionToken.Reveal() != "tokenEXAMPLE" {
		t.Errorf("the attacher was asked %v, not the probe's credential", homes.probed)
	}

	if specs := host.specs(); len(specs) != 0 || len(homes.attached) != 0 {
		t.Errorf("a probe started %d specs and attached %d homes", len(specs), len(homes.attached))
	}
}

// A PROBE THE NODE CANNOT ANSWER AS ASKED IS REFUSED: none named, one that is not whole, a
// node that attaches no EFS home, and an attacher's answer that is not one outcome for
// each target the probe named.
func TestAProbeTheNodeCannotAnswerIsRefused(t *testing.T) {
	t.Parallel()

	noCredential := aHomeProbe()
	noCredential.EFS.SessionToken = nil

	for name, c := range map[string]struct {
		cmd    nodeapi.WorkspaceCommand
		homes  HomeAttacher
		answer []nodeapi.HomeProbeTarget
		says   string
	}{
		"no probe":             {nodeapi.WorkspaceCommand{}, &efsTestHomes{}, nil, "names nothing to probe"},
		"no credential":        {nodeapi.WorkspaceCommand{HomeProbe: noCredential}, &efsTestHomes{}, nil, "refused"},
		"no EFS attacher":      {nodeapi.WorkspaceCommand{HomeProbe: aHomeProbe()}, &recordingHomes{where: efsWhere}, nil, "provisions no home"},
		"a target too few":     {nodeapi.WorkspaceCommand{HomeProbe: aHomeProbe()}, &efsTestHomes{}, []nodeapi.HomeProbeTarget{{Target: "10.2.0.10", Outcome: nodeapi.ProbeReached}}, "answered 1"},
		"another target":       {nodeapi.WorkspaceCommand{HomeProbe: aHomeProbe()}, &efsTestHomes{}, []nodeapi.HomeProbeTarget{{Target: "10.2.0.10", Outcome: nodeapi.ProbeReached}, {Target: "10.9.9.9", Outcome: nodeapi.ProbeReached}}, "another address"},
		"an undefined outcome": {nodeapi.WorkspaceCommand{HomeProbe: aHomeProbe()}, &efsTestHomes{}, []nodeapi.HomeProbeTarget{{Target: "10.2.0.10", Outcome: "proved"}, {Target: "10.2.1.10", Outcome: nodeapi.ProbeReached}}, "does not define"},
	} {
		if e, ok := c.homes.(*efsTestHomes); ok {
			e.probeAnswer = c.answer
		}

		r, _ := efsRunner(t, c.homes)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandHomesProbe, c.cmd, false)
		if res.OK || !strings.Contains(res.Error, c.says) {
			t.Errorf("%s: the probe answered %+v (%s), want it refused saying %q", name, res.Workspace, res.Error, c.says)
		}
	}
}
