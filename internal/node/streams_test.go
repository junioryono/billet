package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/workspace"
)

// reachingProvider reaches a guest's terminal and a workspace's ports, answering err when
// one is set, and records what it was asked.
type reachingProvider struct {
	*fakeProvider

	err   error
	dials []string
}

func (p *reachingProvider) DialGuest(_ context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	p.dials = append(p.dials, fmt.Sprintf("guest %s:%d", instance, port))

	return p.answer()
}

func (p *reachingProvider) DialWorkspace(_ context.Context, instance string, port uint16) (net.Conn, error) {
	p.dials = append(p.dials, fmt.Sprintf("workspace %s:%d", instance, port))

	return p.answer()
}

func (p *reachingProvider) answer() (net.Conn, error) {
	if p.err != nil {
		return nil, p.err
	}

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

func refusalCode(t *testing.T, err error) string {
	t.Helper()

	r, ok := errors.AsType[*mux.Refusal](err)
	if !ok {
		t.Fatalf("the answer %v is not a refusal", err)
	}

	return r.Code
}

// aJobLease is a job's lease id, shaped as alloc makes one.
var aJobLease = strings.Repeat("e", workspace.IDLength)

// storeWithNoComputes is a lease store that cannot say which workspace computes the ledger
// charges this node: the allocator's methods, but not OpenWorkspaceComputeIDs.
type storeWithNoComputes struct{ LeaseStore }

// A JOB'S TERMINAL IS ONLY A JOB'S: an id that is no lease's is no path into the jails, a
// compute the ledger charges as a workspace's or a golden build's is not reached under a
// job's kind, whose tier says nothing about it, and a ledger that cannot say is
// could-not-tell.
func TestAJobTerminalIsOnlyAJobs(t *testing.T) {
	t.Parallel()

	workspaceCompute := strings.Repeat("a", workspace.IDLength)
	golden := strings.Repeat("b", workspace.IDLength)

	for name, tc := range map[string]struct {
		lease string
		store func(*alloc.Allocator) LeaseStore
		want  string
	}{
		"an id that is no lease's": {lease: "../srv", want: nodeapi.StreamNotFound},
		"a workspace's compute":    {lease: workspaceCompute, want: nodeapi.StreamNotFound},
		"a golden build's compute": {lease: golden, want: nodeapi.StreamNotFound},
		"a ledger that can't say": {lease: aJobLease, want: nodeapi.StreamUnavailable,
			store: func(a *alloc.Allocator) LeaseStore {
				return workspaceLedger{Allocator: a, err: errors.New("no answer")}
			}},
		"a store that cannot answer at all": {lease: aJobLease, want: nodeapi.StreamUnavailable,
			store: func(a *alloc.Allocator) LeaseStore { return storeWithNoComputes{a} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)

			var store LeaseStore = workspaceLedger{Allocator: a, open: map[string]workspace.Kind{
				workspaceCompute: workspace.KindWorkspace, golden: workspace.KindGoldenBuild,
			}}
			if tc.store != nil {
				store = tc.store(a)
			}

			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
			r := New(store, host, &fakeJIT{setID: 7}, p, nil)

			_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal, Lease: tc.lease})
			if got := refusalCode(t, err); got != tc.want {
				t.Errorf("refused %s, want %s", got, tc.want)
			}

			if len(p.dials) != 0 {
				t.Errorf("the guest was dialled anyway: %v", p.dials)
			}
		})
	}
}

// A STREAM REACHES WHAT ITS OPEN NAMES, ON THE INSTANCE THE OPEN NAMES: a job's terminal by
// its lease, a workspace's terminal and its preview port by its compute.
func TestAStreamReachesWhatItsOpenNames(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)
	a, host := newAllocatorWithHost(t)
	p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	for _, open := range []nodeapi.StreamOpen{
		{Kind: nodeapi.StreamJobTerminal, Lease: aJobLease},
		{Kind: nodeapi.StreamWorkspaceTerminal, Compute: compute},
		{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
	} {
		stream, err := r.OpenStream(t.Context(), open)
		if err != nil {
			t.Fatalf("%s: %v", open.Kind, err)
		}

		_ = stream.Close()
	}

	want := []string{
		fmt.Sprintf("guest %s:%d", provider.InstanceName(aJobLease), guestattach.Port),
		fmt.Sprintf("guest %s:%d", provider.InstanceName(compute), guestattach.Port),
		fmt.Sprintf("workspace %s:3000", provider.InstanceName(compute)),
	}

	if fmt.Sprint(p.dials) != fmt.Sprint(want) {
		t.Errorf("the provider was asked %v, want %v", p.dials, want)
	}
}

// A WORKSPACE'S TERMINAL IS OPENED ONLY FOR A WORKSPACE THE LEDGER CHARGES HERE: the kind is a
// promise about what it reaches, a job's terminal is offered only where its tier says so, and a
// ledger that cannot answer is could-not-tell, never yes.
func TestAWorkspaceTerminalIsOnlyAWorkspaces(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)

	for name, tc := range map[string]struct {
		open map[string]workspace.Kind
		err  error
		want string
	}{
		"a job's lease":           {open: map[string]workspace.Kind{}, want: nodeapi.StreamNotFound},
		"a golden build":          {open: map[string]workspace.Kind{compute: workspace.KindGoldenBuild}, want: nodeapi.StreamNotFound},
		"a ledger that can't say": {err: errors.New("no answer"), want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
			r := New(workspaceLedger{Allocator: a, open: tc.open, err: tc.err}, host, &fakeJIT{setID: 7}, p, nil)

			// A WORKSPACE'S PREVIEW PORT TOO, which the provider alone would reach in any
			// jail with a workspace network.
			for _, open := range []nodeapi.StreamOpen{
				{Kind: nodeapi.StreamWorkspaceTerminal, Compute: compute},
				{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
			} {
				_, err := r.OpenStream(t.Context(), open)
				if got := refusalCode(t, err); got != tc.want {
					t.Errorf("%s: refused %s, want %s", open.Kind, got, tc.want)
				}
			}

			if len(p.dials) != 0 {
				t.Errorf("the guest was dialled anyway: %v", p.dials)
			}
		})
	}
}

// A REFUSAL IS BILLET'S CODE AND BILLET'S WORDS: the provider's error decides the code, and
// nothing it said (a path, an address) crosses to the plane.
func TestAStreamsRefusalSaysNothingTheProviderSaid(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)

	for name, tc := range map[string]struct {
		open nodeapi.StreamOpen
		err  error
		want string
	}{
		"a port not permitted": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 22},
			err:  fmt.Errorf("firecracker: %w: /srv/jail/secret, port 22", provider.ErrPortNotPermitted),
			want: nodeapi.StreamNotPermitted,
		},
		"not a workspace": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
			err:  fmt.Errorf("firecracker: %w: /srv/jail/secret", provider.ErrNotWorkspace),
			want: nodeapi.StreamNotFound,
		},
		"not running yet": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
			err:  fmt.Errorf("firecracker: %w: /srv/jail/secret", provider.ErrWorkspaceNotRunning),
			want: nodeapi.StreamNotRunning,
		},
		"nothing on the port": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
			err:  fmt.Errorf("workspacenet: connect to 10.0.0.2:3000 /srv/jail/secret: %w", syscall.ECONNREFUSED),
			want: nodeapi.StreamNoListener,
		},
		"a workspace's terminal not served": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceTerminal, Compute: compute},
			err:  fmt.Errorf("firecracker: /srv/jail/secret: %w", provider.ErrNoGuestListener),
			want: nodeapi.StreamNoListener,
		},
		"a job's terminal not served": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamJobTerminal, Lease: aJobLease},
			err:  fmt.Errorf("firecracker: /srv/jail/secret: %w", provider.ErrNoGuestListener),
			want: nodeapi.StreamNoListener,
		},
		"anything else": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute, Port: 3000},
			err:  errors.New("/srv/jail/secret is gone"),
			want: nodeapi.StreamUnavailable,
		},
		"a kind this node does not know": {
			open: nodeapi.StreamOpen{Kind: "screen", Compute: compute},
			want: nodeapi.StreamUnknownKind,
		},
		"a compute that is not one": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: "../etc", Port: 3000},
			want: nodeapi.StreamNotFound,
		},
		"no port": {
			open: nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort, Compute: compute},
			want: nodeapi.StreamNotPermitted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &reachingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, err: tc.err}
			ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
			r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

			_, err := r.OpenStream(t.Context(), tc.open)
			if got := refusalCode(t, err); got != tc.want {
				t.Errorf("refused %s, want %s", got, tc.want)
			}

			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "10.0.0.2") {
				t.Errorf("the refusal quoted the provider: %v", err)
			}
		})
	}
}

// A BACKEND THAT CANNOT REACH A WORKSPACE SAYS SO, rather than reaching something else.
func TestABackendWithNoWorkspacesRefusesAPreview(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderDocker}, nil)

	_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort,
		Compute: strings.Repeat("a", workspace.IDLength), Port: 3000})
	if got := refusalCode(t, err); got != nodeapi.StreamUnavailable {
		t.Errorf("refused %s, want %s", got, nodeapi.StreamUnavailable)
	}
}
