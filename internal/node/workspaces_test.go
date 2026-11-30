package node

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// workspaceLedger is the allocator with the workspace computes it charges this node
// stated by the test: what the plane answers a node asking which instances are
// workspaces', or a failure to answer.
type workspaceLedger struct {
	*alloc.Allocator

	open map[string]workspace.Kind
	err  error
}

func (w workspaceLedger) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return w.open, w.err
}

// aWorkspaceVMM is a running instance named for a workspace compute, on a backend
// that holds nothing else.
func aWorkspaceVMM() (*fakeProvider, string) {
	compute := strings.Repeat("a", workspace.IDLength)
	name := provider.InstanceName(compute)

	p := &fakeProvider{kind: config.ProviderDocker, live: map[string]*provider.Instance{
		name: {ID: "vmm-1", Name: name, Running: true},
	}}

	return p, compute
}

// A WORKSPACE'S VMM IS NEVER AN ORPHAN: it has no job lease at all, and only an
// explicit request the control plane carries ends it. The sweep that destroys every
// instance whose lease is not open leaves it running.
func TestSweepLeavesAWorkspacesVMMRunning(t *testing.T) {
	t.Parallel()

	p, compute := aWorkspaceVMM()
	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(p.destroyed) != 0 || len(p.live) != 1 {
		t.Fatalf("the sweep destroyed a workspace's VMM: destroyed %v, live %v", p.destroyed, p.live)
	}
}

// AND A RESTARTED NODE'S RECOVERY LEAVES IT RUNNING too, adopting it neither as an
// orphan to destroy nor as a job to hold in custody.
func TestRecoveryLeavesAWorkspacesVMMRunning(t *testing.T) {
	t.Parallel()

	p, compute := aWorkspaceVMM()
	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if len(p.destroyed) != 0 || len(p.live) != 1 {
		t.Fatalf("recovery destroyed a workspace's VMM: destroyed %v, live %v", p.destroyed, p.live)
	}

	if r.Holding() {
		t.Fatalf("recovery took a workspace's VMM into a job's custody")
	}
}

// COULD-NOT-TELL STOPS BOTH, WITH NOTHING DESTROYED: a node that cannot read which
// instances are workspaces' would otherwise read "none" as permission to destroy.
func TestAnUnreadableWorkspaceSetStopsTheSweepAndTheRecovery(t *testing.T) {
	t.Parallel()

	for name, run := range map[string]func(*Runner, context.Context) error{
		"sweep":    (*Runner).Sweep,
		"recovery": (*Runner).Recover,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _ := aWorkspaceVMM()
			a, host := newAllocatorWithHost(t)
			ledger := workspaceLedger{Allocator: a, err: errors.New("the control plane is unreachable")}
			r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

			err := run(r, t.Context())
			if err == nil || !strings.Contains(err.Error(), "workspace computes") {
				t.Fatalf("an unreadable workspace set answered %v, want an error naming it", err)
			}

			if len(p.destroyed) != 0 || len(p.live) != 1 {
				t.Fatalf("an unreadable workspace set destroyed: destroyed %v, live %v", p.destroyed, p.live)
			}
		})
	}
}
