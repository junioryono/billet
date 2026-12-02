package e2e

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// renamedHost is the name the stack's host registers under after it ran as s.node.
const renamedHost = "e2e-renamed"

// renamedNode is a node process started under renamedHost, and what it logged.
type renamedNode struct {
	*nodeLoop

	mu  sync.Mutex
	log bytes.Buffer
}

func (n *renamedNode) Write(p []byte) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.log.Write(p)
}

// logged is what the process has logged so far.
func (n *renamedNode) logged() string {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.log.String()
}

// recoveryRefused fails unless the process's recovery asked the plane about the list it
// read and was refused for what old holds, which an unrelated recovery failure is not.
func (n *renamedNode) recoveryRefused(t *testing.T, old string) {
	t.Helper()

	// ON ONE LINE, the recovery's own error, so no other entry supplies a part of it.
	logged := n.logged()
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "because the control plane did not accept the") &&
			strings.Contains(line, "charged to another node") && strings.Contains(line, `\"`+old+`\"`) {
			return
		}
	}

	t.Fatalf("the renamed node's recovery was not refused for what %s holds; it logged:\n%s", old, logged)
}

// startRenamedNode starts a node process under renamedHost over the very provider the
// stack's node ran, of the stack's kind: the same machine, registering under a new name.
func startRenamedNode(t *testing.T, s *stack, p provider.Provider) *renamedNode {
	t.Helper()

	n := &renamedNode{}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the renamed node logged:\n%s", n.logged())
		}
	})

	hurry := make(chan struct{})

	n.nodeLoop = startNodeLoop(t, slog.New(slog.NewTextHandler(n, nil)), s.wireAddr, nodeProcess{
		host: renamedHost, deployment: s.assembled.ctl.Deployment(), provider: p,
		kind: s.kind, hurry: hurry, refusable: true,
	})

	// AFTER startNodeLoop's own cleanup, so it runs first: a process holding custody
	// drains until its second signal, and its stop waits for that drain.
	t.Cleanup(func() { close(hurry) })

	return n
}

// renamedRegistered reports whether the ledger holds a registration of renamedHost.
func renamedRegistered(t *testing.T, s *stack) bool {
	t.Helper()

	nodes, err := s.alloc.RegisteredNodes(t.Context())
	if err != nil {
		t.Fatalf("RegisteredNodes: %v", err)
	}

	return slices.ContainsFunc(nodes, func(n alloc.RegisteredNode) bool { return n.Name == renamedHost })
}

// requireRefusedBackToTheOldName fails unless loop ended refused for what old holds,
// and fails at once if gone says the old name's compute was destroyed meanwhile.
func requireRefusedBackToTheOldName(t *testing.T, loop *renamedNode, old string, gone func() bool) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for {
		select {
		case <-loop.done:
		default:
			if gone() {
				t.Fatalf("the host registered as %s destroyed what %s holds", renamedHost, old)
			}

			if time.Now().After(deadline) {
				t.Fatalf("the node registered as %s was neither refused nor ended in 30s", renamedHost)
			}

			time.Sleep(20 * time.Millisecond)

			continue
		}

		break
	}

	err := loop.ended(t)
	if !errors.Is(err, nodeclient.ErrRefused) || !strings.Contains(err.Error(), `belongs to node "`+old+`"`) &&
		!strings.Contains(err.Error(), `set node.name back to "`+old+`"`) {
		t.Fatalf("the renamed host's node ended with %v, want refused for what %s holds", err, old)
	}
}

// A HOST REGISTERED UNDER A NEW NAME DOES NOT SWEEP ITS OLD NAME'S WORKSPACE (#1081).
//
// A workspace runs on the stack's host; its node stops, and a node under another name
// starts over the same backend, as a loopback node whose default name follows a
// hostname that changed does. Its provider lists the workspace's VMM, which the ledger
// charges to the old name.
//
// With its list known, its registration is refused, naming the old name. With its
// list unreadable when it registers, it is admitted, and its recovery asks the plane
// about the list it then reads: refused, it destroys nothing, takes no work, and its
// next registration, now carrying the list, is refused. Throughout, the VMM runs and
// its compute stays charged to the old name.
func TestARenamedHostDoesNotSweepItsOldNamesWorkspace(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "renamed-host",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
	name := provider.InstanceName(ws.CurrentCompute)

	// THE HOST'S NODE STOPS, leaving the workspace's VMM running, as only its owner's
	// request ends one.
	s.stopNode()

	if !listed(t, s.provider, name) {
		t.Fatal("the workspace's VMM did not outlive its node's stop, so this proves nothing")
	}

	vmmGone := func() bool { return !listed(t, gate.Provider, name) }

	stillCharged := func(leg string) {
		t.Helper()

		if !listed(t, gate.Provider, name) {
			t.Fatalf("%s: the host registered as %s destroyed %s's workspace VMM", leg, renamedHost, s.node)
		}

		c, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
		if err != nil {
			t.Fatalf("%s: read the compute: %v", leg, err)
		}

		if !c.Phase.Charged() || c.Node != s.node {
			t.Fatalf("%s: the workspace's compute is %s on %q, want charged to %q", leg, c.Phase, c.Node, s.node)
		}
	}

	// ITS LIST KNOWN: refused at registration, before the ledger records the name.
	known := startRenamedNode(t, s, gate)
	requireRefusedBackToTheOldName(t, known, s.node, vmmGone)
	stillCharged("list known")

	if renamedRegistered(t, s) {
		t.Fatalf("a registration whose list names another node's workspace was recorded")
	}

	// ITS LIST UNREADABLE AT REGISTRATION: admitted, and its recovery holds.
	gate.failLists.Store(1)

	unknown := startRenamedNode(t, s, gate)
	requireRefusedBackToTheOldName(t, unknown, s.node, vmmGone)
	unknown.recoveryRefused(t, s.node)

	if gate.failedLists.Load() != 1 || !renamedRegistered(t, s) {
		t.Fatalf("the registration without a list was not admitted (lists failed %d, recorded %v), so the "+
			"recovery was never reached", gate.failedLists.Load(), renamedRegistered(t, s))
	}

	stillCharged("list unreadable")
}

// A HOST REGISTERED UNDER A NEW NAME DOES NOT SWEEP ITS OLD NAME'S JOB EITHER (#1081).
// The same machine, its node handed off a running job when it stopped, registers under
// another name with its list unreadable: admitted, its recovery asks the plane about
// the list it reads, which names a lease placed on the old name, and destroys nothing.
func TestARenamedHostDoesNotSweepItsOldNamesJob(t *testing.T) {
	s, _, gate := simulatedStack(t, overTheWire)

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", 5101, "push", simulatedTier))

	stop := s.run(t)
	defer stop()

	deadline := time.Now().Add(30 * time.Second)
	for len(s.plane.acquiredIDs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("billet never bid for the available job")
		}

		time.Sleep(50 * time.Millisecond)
	}

	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", 5101, "push", simulatedTier))

	names := s.awaitOneRunning(t)

	leaseID, ours := provider.LeaseOf(names[0])
	if !ours {
		t.Fatalf("instance %q does not carry a lease", names[0])
	}

	// THE SECOND SIGNAL HANDS THE RUNNING JOB OFF as the node stops, leaving it running.
	s.hurryOnce.Do(func() { close(s.hurry) })
	s.stopNode()

	jobGone := func() bool {
		_, found, err := s.provider.Find(t.Context(), names[0])

		return err == nil && !found
	}

	gate.failLists.Store(1)

	renamed := startRenamedNode(t, s, gate)
	requireRefusedBackToTheOldName(t, renamed, s.node, jobGone)
	renamed.recoveryRefused(t, s.node)

	if gate.failedLists.Load() != 1 || !renamedRegistered(t, s) {
		t.Fatalf("the registration without a list was not admitted (lists failed %d, recorded %v), so the "+
			"recovery was never reached", gate.failedLists.Load(), renamedRegistered(t, s))
	}

	inst, found, err := s.provider.Find(t.Context(), names[0])
	if err != nil || !found || !inst.Running {
		t.Fatalf("the host registered as %s ended %s's running job: found=%v err=%v", renamedHost, s.node,
			found, err)
	}

	lease, err := s.alloc.Lease(t.Context(), leaseID)
	if err != nil || lease.Node != s.node {
		t.Fatalf("the job's lease is %+v (%v), want it open on %q", lease, err, s.node)
	}
}
