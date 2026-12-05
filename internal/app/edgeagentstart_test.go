package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// AN OWNER'S START OF AN AGENT IS ASKED OF ITS WORKSPACE'S RUNNING GUEST, THROUGH THE NODE THAT
// RUNS IT, ONCE (#1462), as a restart only when asked: the guest's acceptance answers the identity
// it is carried out under, and every other answer, a relay's refusal among them, is a refusal in
// billet's words from a closed set, never the guest's.
func TestAnOwnersStartIsAskedOfItsGuestThroughItsNode(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}
	request := strings.Repeat("5e", 16)

	unsettled := func(why string) string { return `{"state":"unsettled","why":"` + why + `"}` + "\n" }

	for name, tc := range map[string]struct {
		ws      workspace.Workspace
		restart bool
		plane   *agentPlane
		want    *api.Refusal
		opens   int
	}{
		"accepted":   {ws: running, plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}, opens: 1},
		"a restart":  {ws: running, restart: true, plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}, opens: 1},
		"starting":   {ws: running, plane: &agentPlane{answer: unsettled("starting")}, want: refuseAgentStarting, opens: 1},
		"settling":   {ws: running, plane: &agentPlane{answer: unsettled("settling")}, want: refuseAgentSettling, opens: 1},
		"restarting": {ws: running, plane: &agentPlane{answer: unsettled("restarting")}, want: refuseAgentRestarting, opens: 1},
		"running":    {ws: running, plane: &agentPlane{answer: unsettled("running")}, want: refuseAgentRunning, opens: 1},
		"no agent":   {ws: running, plane: &agentPlane{answer: unsettled("no_agent")}, want: refuseAgentNone, opens: 1},
		"untold":     {ws: running, plane: &agentPlane{answer: unsettled("agent")}, want: refuseAgentUntold, opens: 1},
		"a guest that predates it": {ws: running, plane: &agentPlane{answer: `{"state":"unread","why":"request"}` + "\n"},
			want: refuseAgentGuestTooOld, opens: 1},
		"an answer of another request": {ws: running, plane: &agentPlane{answer: `{"state":"saved"}` + "\n"},
			want: refuseAgentUntold, opens: 1},
		"malformed": {ws: running, plane: &agentPlane{answer: `{"state":"accepted"}` + "\n"},
			want: refuseAgentUnreached, opens: 1},
		"silent": {ws: running, plane: &agentPlane{silent: true}, want: refuseAgentUnreached, opens: 1},
		"an older node": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			want: refuseAgentNodeTooOld, opens: 1},
		"a node that does not know the kind": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnknownKind)}, want: refuseAgentNodeTooOld,
			opens: 1},
		"a node that runs no such workspace": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotFound)}, want: refuseAgentNotRunning,
			opens: 1},
		"no listener": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNoListener)},
			want: refuseAgentUnreached, opens: 1},
		"suspended": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateSuspended, CurrentCompute: "c1"},
			plane: &agentPlane{}, want: refuseAgentNotRunning},
		"a compute the ledger cannot read": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateRunning,
			CurrentCompute: "gone"}, plane: &agentPlane{}, want: refuseAttachUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var forgot []string

				s := &agentStarter{computes: computes, plane: tc.plane,
					forget: func(compute string) { forgot = append(forgot, compute) }}

				got, err := s.start(t.Context(), tc.ws, tc.restart)

				if tc.want != nil {
					if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want || got != "" {
						t.Fatalf("answered %q, %v; want %v", got, err, tc.want)
					}

					if len(forgot) != 0 {
						t.Errorf("a start not accepted dropped the agent's state kept for %v", forgot)
					}
				} else {
					if err != nil || got != request {
						t.Fatalf("answered %q, %v; want %s", got, err, request)
					}

					if len(forgot) != 1 || forgot[0] != "c1" {
						t.Errorf("an accepted start dropped the agent's state kept for %v, want c1", forgot)
					}
				}

				if got := tc.plane.opened(); got != tc.opens {
					t.Fatalf("opened %d streams, want %d", got, tc.opens)
				}

				kind := nodeapi.StreamWorkspaceAgentStart
				if tc.restart {
					kind = nodeapi.StreamWorkspaceAgentRestart
				}

				if tc.opens > 0 && (tc.plane.nodes[0] != "node-7" || tc.plane.opens[0] != (nodeapi.StreamOpen{
					Kind: kind, Compute: "c1"})) {
					t.Errorf("opened %+v on %s, want %s of c1 on node-7", tc.plane.opens[0], tc.plane.nodes[0], kind)
				}

				synctest.Wait()
			})
		})
	}
}

// ownerProverOf answers every proof with err, recording what it was asked for.
type ownerProverOf struct {
	err  error
	what []string
}

func (p *ownerProverOf) ProveOwner(_ context.Context, _ workspace.Workspace, what string) error {
	p.what = append(p.what, what)

	return p.err
}

// AN OWNER'S START PROVES THE OWNER AGAIN BEFORE ITS GUEST IS ASKED, as a terminal's open does, in
// an agent's start's words: GitHub's no to the owner is forbidden, said as the owner's to a
// collaborator; GitHub not answering is could-not-tell; and a control plane with no wire starts
// nothing.
func TestAnOwnersStartProvesTheOwnerFirst(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	noWrite := fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess)

	for name, tc := range map[string]struct {
		proof  error
		shared bool
		noWire bool
		want   *api.Refusal
		asked  bool
	}{
		"proved":                       {asked: true},
		"no proof offered":             {proof: workspacectl.ErrNoWriteProof, want: refuseAgentNoProof},
		"the owner may not write":      {proof: noWrite, want: refuseAttachNotProved},
		"the owner, to a collaborator": {proof: noWrite, shared: true, want: refuseAgentOwnerNotProved},
		"GitHub did not answer":        {proof: errors.New("timeout"), want: refuseAttachUnproved},
		"no wire":                      {noWire: true, want: refuseAgentNoWire},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prover := &ownerProverOf{err: tc.proof}

			var asked bool

			e := &edgeWorkspaces{}
			if !tc.noWire {
				e.agentStart = func(context.Context, workspace.Workspace, bool) (string, error) {
					asked = true

					return "r", nil
				}
			}

			got, err := e.startAgentProved(t.Context(), prover, ws, tc.shared, false)

			if tc.want == nil {
				if err != nil || got != "r" || !asked {
					t.Fatalf("answered %q, %v (asked %t); want the guest asked", got, err, asked)
				}
			} else if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want || asked {
				t.Fatalf("answered %q, %v (asked %t); want %v and its guest never asked", got, err, asked, tc.want)
			}

			if !tc.noWire && (len(prover.what) != 1 || prover.what[0] != "start the agent of") {
				t.Errorf("the owner was proved for %v, want once, to start the agent of", prover.what)
			}
		})
	}
}

// A START ITS GUEST ACCEPTED IS NEVER SHOWN AS WHAT THE AGENT DID BEFORE IT: the answer kept for a
// compute answers every read within its freshness, until the accepted start drops it, and the
// next read asks the guest again.
func TestAnAcceptedStartIsReadAfresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
		plane := &agentPlane{answer: `{"session":"up","state":"none"}` + "\n"}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		r.read(t.Context(), running)
		r.read(t.Context(), running)

		if got := plane.opened(); got != 1 {
			t.Fatalf("two reads within the freshness asked %d times, want once", got)
		}

		r.forget("c1")
		r.read(t.Context(), running)

		if got := plane.opened(); got != 2 {
			t.Fatalf("a read after the start was accepted asked %d times in all, want twice", got)
		}

		synctest.Wait()
	})
}
