package node

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// keepingProvider is a backend that serves what its workspaces' namespaces need, and
// keeps every list of instances it was given to serve again.
type keepingProvider struct {
	*fakeProvider
	mu   sync.Mutex
	kept [][]string
}

func (p *keepingProvider) KeepWorkspaces(_ context.Context, running []*provider.Instance) {
	names := make([]string, 0, len(running))
	for _, inst := range running {
		names = append(names, inst.Name)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.kept = append(p.kept, names)
}

func (p *keepingProvider) keptLists() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.kept)
}

// A RECOVERY AND A SWEEP EACH HAVE THE PROVIDER SERVE ITS WORKSPACES AGAIN, from a List
// that succeeded: a node that restarted has lost the sockets its guests' DHCP was served
// on, and a guest whose DHCP stopped loses its address when its lease runs out. A List
// that failed serves nothing on an inventory nobody read.
func TestARecoveryAndASweepServeTheWorkspacesAgain(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := &keepingProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if kept := p.keptLists(); len(kept) != 1 || !slices.Contains(kept[0], name) {
		t.Fatalf("after a recovery the provider was asked to keep %v, want once, showing %s", kept, name)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if kept := p.keptLists(); len(kept) != 2 || !slices.Contains(kept[1], name) {
		t.Fatalf("after a sweep the provider was asked to keep %v, want a second time, showing %s", kept, name)
	}

	p.listErr = errors.New("the list failed")

	if err := r.Sweep(t.Context()); err == nil {
		t.Fatal("Sweep succeeded on a failed list")
	}

	if kept := p.keptLists(); len(kept) != 2 {
		t.Fatalf("a sweep with no List asked the provider to keep %v", kept)
	}
}
