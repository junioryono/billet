package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/mcp"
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
		took    time.Duration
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
		"silent": {ws: running, plane: &agentPlane{silent: true}, want: refuseAgentUnreached, opens: 1,
			took: agentStartWait},
		"no listener in the guest": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNoListener)}, want: refuseAgentNoService,
			opens: 1},
		"an older node": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			want: refuseAgentNodeTooOld, opens: 1},
		"a node that does not know the kind": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnknownKind)}, want: refuseAgentNodeTooOld,
			opens: 1},
		"a workspace not proved running yet": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotRunning)},
			want:  refuseAgentNotYetRunning, opens: 1},
		"an open the node could not carry": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnavailable)}, want: refuseAgentUnreached,
			opens: 1},
		"a node that runs no such workspace": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotFound)}, want: refuseAgentNotRunning,
			opens: 1},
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

				begun := time.Now()
				got, err := s.start(t.Context(), tc.ws, tc.restart)

				// A GUEST THAT NEVER ANSWERS IS LET GO AT THE ASK'S OWN BOUND, past the guest's own.
				if took := time.Since(begun); took != tc.took {
					t.Errorf("the ask took %v, want %v", took, tc.took)
				}

				if tc.want != nil {
					if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want || got != "" {
						t.Fatalf("answered %q, %v; want %v", got, err, tc.want)
					}

					// A START WHOSE ANSWER WAS LOST DROPS WHAT WAS KEPT FROM BEFORE IT, as an accepted one
					// does; a start refused keeps it.
					if lost := tc.want == refuseAgentUnreached; lost != (len(forgot) == 1 && forgot[0] == "c1") ||
						!lost && len(forgot) != 0 {
						t.Errorf("a start refused as %q dropped the agent's state kept for %v", tc.want.Message, forgot)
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
// collaborator; GitHub not answering is could-not-tell; an owner never recorded by GitHub's ids has
// no agent started; and a control plane with no wire says so, asking GitHub nothing.
func TestAnOwnersStartProvesTheOwnerFirst(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	noWrite := fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess)

	for name, tc := range map[string]struct {
		proof  error
		shared bool
		noWire bool
		want   *api.Refusal
	}{
		"proved":                       {},
		"no proof offered":             {proof: workspacectl.ErrNoWriteProof, want: refuseAgentNoProof},
		"the owner may not write":      {proof: noWrite, want: refuseAttachNotProved},
		"the owner, to a collaborator": {proof: noWrite, shared: true, want: refuseAgentOwnerNotProved},
		"GitHub did not answer":        {proof: errors.New("timeout"), want: refuseAttachUnproved},
		"an owner never recorded":      {proof: fmt.Errorf("x: %w", alloc.ErrWorkspaceRefused), want: refuseAgentUnrecorded},
		"no wire":                      {noWire: true, want: refuseAgentNoWire},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prover := &ownerProverOf{err: tc.proof}

			e := &edgeWorkspaces{}
			if !tc.noWire {
				e.agentStart = func(context.Context, workspace.Workspace, bool) (string, error) { return "r", nil }
			}

			err := e.proveAgentStart(t.Context(), prover, ws, tc.shared)

			if tc.want == nil {
				if err != nil {
					t.Fatalf("answered %v; want the owner proved", err)
				}
			} else if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want {
				t.Fatalf("answered %v; want %v", err, tc.want)
			}

			wantAsked := 1
			if tc.noWire {
				wantAsked = 0
			}

			if len(prover.what) != wantAsked || wantAsked == 1 && prover.what[0] != "start the agent of" {
				t.Errorf("the owner was proved for %v, want %d times, to start the agent of", prover.what, wantAsked)
			}

			// AND ITS START ASKS THE GUEST, or says there is no wire.
			got, err := e.StartAgent(t.Context(), ws, false)
			if tc.noWire && !errors.Is(err, refuseAgentNoWire) || !tc.noWire && (err != nil || got != "r") {
				t.Errorf("the start answered %q, %v", got, err)
			}
		})
	}
}

// THE EDGE'S OWNER'S START IS PROVED THROUGH THE WORKSPACE CONTROLLER'S REQUESTS, AND ITS ACCEPTED
// START DROPS WHAT THE AGENT READER KEPT, where a unit test cannot reach the call.
func TestTheEdgesAgentStartIsWired(t *testing.T) {
	t.Parallel()

	if body := bodyOfFunc(t, "edgeagentstart.go", "func (e *edgeWorkspaces) ProveAgentStart("); !strings.Contains(body,
		"return e.proveAgentStart(ctx, e.req, ws, shared)") {
		t.Errorf("ProveAgentStart does not prove the owner through the workspace controller's requests:\n%s", body)
	}

	if body := bodyOfFunc(t, "edge.go", "func serveEdge("); !strings.Contains(body,
		"workspaces.agentStart = (&agentStarter{computes: a, plane: plane, forget: agents.forget}).start") ||
		!strings.Contains(body, "workspaces.agent = agents.read") {
		t.Errorf("serveEdge does not give the start the reader whose kept answers it drops:\n%s", body)
	}

	// MCP'S CALL, ITS ASK AMONG IT, FITS WITHIN WHAT THE EDGE WAITS TO WRITE AN ANSWER, with room for
	// the answer's own writing.
	if agentStartWait >= mcp.StartCallFor || mcp.StartCallFor+10*time.Second > edgeWriteTimeout {
		t.Errorf("an ask's %v and MCP's call's %v do not fit the edge's write timeout of %v", agentStartWait,
			mcp.StartCallFor, edgeWriteTimeout)
	}
}

// bodyOfFunc is the body of the function whose declaration begins with decl in file, up to the
// first closing brace at the start of a line.
func bodyOfFunc(t *testing.T, file, decl string) string {
	t.Helper()

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\n"+decl)
	if !found {
		t.Fatalf("%s has no %q", file, decl)
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	return body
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

// A READ IN FLIGHT AS A START IS ACCEPTED KEEPS NOTHING FOR ANYONE AFTER: its own readers are
// answered, a reader after the start is not joined to it, and the read after it ends asks the guest
// afresh.
func TestAReadInFlightAsAStartIsAcceptedKeepsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
		release := make(chan struct{})
		plane := &agentPlane{answer: `{"session":"down","state":"none"}` + "\n", release: release}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		before := make(chan api.AgentState, 1)

		go func() { before <- r.read(t.Context(), running) }()

		synctest.Wait()
		r.forget("c1")

		if got := r.read(t.Context(), running); got.Read != apiwire.AgentUnknown || got.Why != apiwire.AgentWhyBusy {
			t.Fatalf("a read joined to one from before the start answered %+v, want busy", got)
		}

		close(release)

		if got := <-before; got.Read != apiwire.AgentRead || got.Session != "down" {
			t.Fatalf("the read's own reader was answered %+v", got)
		}

		synctest.Wait()

		plane.mu.Lock()
		plane.answer = `{"session":"up","state":"none"}` + "\n"
		plane.mu.Unlock()

		if got := r.read(t.Context(), running); got.Session != "up" || plane.opened() != 2 {
			t.Fatalf("the read after it answered %+v after %d asks, want the guest asked afresh", got, plane.opened())
		}

		synctest.Wait()
	})
}
