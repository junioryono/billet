package node

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// agentGuestProvider reaches a workspace's guest's agent's state service: each dial is
// answered by a guest that reads one line and, when it is the request, answers line.
type agentGuestProvider struct {
	*fakeProvider

	err  error
	line string

	mu    sync.Mutex
	dials []string
	asked chan string
}

func (p *agentGuestProvider) DialGuest(_ context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	p.dials = append(p.dials, fmt.Sprintf("%s:%d", instance, port))
	p.mu.Unlock()

	if p.err != nil {
		return nil, p.err
	}

	near, far := net.Pipe()

	go func() {
		defer far.Close()

		req, err := bufio.NewReader(far).ReadString('\n')
		p.asked <- req

		if err == nil && req == guestagentstate.RequestState+"\n" {
			_, _ = io.WriteString(far, p.line)
		}
	}()

	return near, nil
}

// AN AGENT'S STATE STREAM REACHES ONLY A WORKSPACE THE LEDGER CHARGES HERE, on the agent's
// state port, and the node writes the one request before the plane reads anything: the
// plane only ever reads the guest's answer.
func TestAnAgentStateStreamAsksAWorkspaceHereItsOneRequest(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)
	line := `{"session":"up","state":"working"}` + "\n"

	a, host := newAllocatorWithHost(t)
	p := &agentGuestProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, line: line,
		asked: make(chan string, 1)}
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}, host,
		&fakeJIT{setID: 7}, p, nil)

	stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgent, Compute: compute})
	if err != nil {
		t.Fatalf("OpenStream = %v", err)
	}
	defer stream.Close()

	select {
	case req := <-p.asked:
		if req != "state\n" {
			t.Errorf("the guest was asked %q, want the state request", req)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the node never asked the guest")
	}

	got, err := guestagentstate.ReadAnswer(stream)
	if err != nil || got != (guestagentstate.Answer{Session: guestagentstate.SessionUp,
		State: guestagentstate.StateWorking}) {
		t.Errorf("the plane read %+v, %v", got, err)
	}

	if want := fmt.Sprintf("billet-%s:%d", compute, guestagentstate.Port); len(p.dials) != 1 || p.dials[0] != want {
		t.Errorf("dialled %v, want %s", p.dials, want)
	}
}

// ONLY A WORKSPACE'S, AND THE PROVIDER'S WORDS NEVER CROSS: a job's lease, a golden build
// and a ledger that cannot say are refused before any dial, and the provider's error
// decides only the code.
func TestAnAgentStateStreamIsOnlyAWorkspacesAndSaysNothingTheProviderSaid(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)
	here := map[string]workspace.Kind{compute: workspace.KindWorkspace}

	for name, tc := range map[string]struct {
		open  map[string]workspace.Kind
		read  error
		dial  error
		want  string
		dials int
	}{
		"a job's lease":           {open: map[string]workspace.Kind{}, want: nodeapi.StreamNotFound},
		"a golden build":          {open: map[string]workspace.Kind{compute: workspace.KindGoldenBuild}, want: nodeapi.StreamNotFound},
		"a ledger that can't say": {read: errors.New("no answer"), want: nodeapi.StreamUnavailable},
		"no listener": {open: here, dial: fmt.Errorf("/srv/jail/x: %w", provider.ErrNoGuestListener),
			want: nodeapi.StreamNoListener, dials: 1},
		"not yet released": {open: here, dial: fmt.Errorf("/srv/jail/x: %w", provider.ErrWorkspaceNotRunning),
			want: nodeapi.StreamNotRunning, dials: 1},
		"anything else": {open: here, dial: errors.New("/srv/jail/x: vsock refused 10.0.0.7"),
			want: nodeapi.StreamUnavailable, dials: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			p := &agentGuestProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, err: tc.dial,
				asked: make(chan string, 1)}
			r := New(workspaceLedger{Allocator: a, open: tc.open, err: tc.read}, host, &fakeJIT{setID: 7}, p, nil)

			_, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgent,
				Compute: compute})
			if got := refusalCode(t, err); got != tc.want {
				t.Errorf("refused %s, want %s", got, tc.want)
			}

			if strings.Contains(err.Error(), "/srv/jail") || strings.Contains(err.Error(), "10.0.0.7") {
				t.Errorf("the refusal carries the provider's words: %v", err)
			}

			if len(p.dials) != tc.dials {
				t.Errorf("dialled %v, want %d dials", p.dials, tc.dials)
			}
		})
	}
}
