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
	"sync/atomic"
	"testing"
	"testing/synctest"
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
			// ITS ERROR IS THE PLANE'S CLOSE: what the test asserts is what the plane read.
			if _, err := io.WriteString(far, p.line); err != nil {
				return
			}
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

	// THE PLANE ONLY READS: a write on the stream it was handed never reaches the guest.
	if n, err := stream.Write([]byte("freeze\n")); n != 0 || !errors.Is(err, errReadOnly) {
		t.Errorf("a write on the plane's stream: %d, %v, want refused", n, err)
	}
}

// stalledStream is a guest's connection whose reads and writes never finish until it is
// closed.
type stalledStream struct {
	closed chan struct{}
	once   sync.Once
}

func (s *stalledStream) Read([]byte) (int, error) {
	<-s.closed

	return 0, io.EOF
}

func (s *stalledStream) Write([]byte) (int, error) {
	<-s.closed

	return 0, io.ErrClosedPipe
}

func (s *stalledStream) Close() error {
	s.once.Do(func() { close(s.closed) })

	return nil
}

// stallingProvider dials a guest whose connection takes no write.
type stallingProvider struct {
	*fakeProvider

	stream *stalledStream
}

func (p *stallingProvider) DialGuest(context.Context, string, int) (io.ReadWriteCloser, error) {
	return p.stream, nil
}

// slowStream is a guest's connection whose write succeeds only after took, as one that
// finishes exactly as its deadline passes would.
type slowStream struct {
	took time.Duration
	// closed is set by whichever close comes first, the deadline's own goroutine's or the
	// write's refusal: atomic, since nothing orders the two.
	closed atomic.Bool
}

func (s *slowStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *slowStream) Write(p []byte) (int, error) {
	time.Sleep(s.took)

	return len(p), nil
}

func (s *slowStream) Close() error {
	s.closed.Store(true)

	return nil
}

// A WRITE THAT SUCCEEDS ONLY AS ITS DEADLINE PASSES IS NOT IN TIME: the stream is closed and
// the write refused, whichever of the deadline's close and the write's return came first.
func TestAnAgentStateRequestWrittenAtItsDeadlineIsRefused(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := &slowStream{took: agentAskBound}

		if err := askAgentState(t.Context(), s); err == nil {
			t.Error("a write that finished at its deadline was accepted")
		}

		if !s.closed.Load() {
			t.Error("the stream of a write past its deadline was left open")
		}

		on := &slowStream{took: agentAskBound - time.Millisecond}
		if err := askAgentState(t.Context(), on); err != nil || on.closed.Load() {
			t.Errorf("a write in time was refused (%v) or closed (%t)", err, on.closed.Load())
		}
	})
}

// cancellingStream is a guest's connection whose write succeeds after it has ended the open
// with a cause of its own, as an open cancelled while the write ran would.
type cancellingStream struct {
	cancel context.CancelCauseFunc
	cause  error
	closed atomic.Bool
}

func (s *cancellingStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *cancellingStream) Write(p []byte) (int, error) {
	s.cancel(s.cause)

	return len(p), nil
}

func (s *cancellingStream) Close() error {
	s.closed.Store(true)

	return nil
}

// AN OPEN ENDED WHILE ITS REQUEST WAS WRITTEN GIVES ITS OWN REASON, never the deadline's.
func TestAnOpenEndedDuringItsRequestGivesItsOwnReason(t *testing.T) {
	t.Parallel()

	why := errors.New("the plane went away")

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	s := &cancellingStream{cancel: cancel, cause: why}

	err := askAgentState(ctx, s)
	if !errors.Is(err, why) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the write answered %v, want the open's own reason and not the deadline's", err)
	}

	if !s.closed.Load() {
		t.Error("the stream of an ended open was left open")
	}
}

// THE REQUEST'S WRITE HAS TWO BOUNDS, EACH ENOUGH ALONE: the open's context, and its own
// agentAskBound when the open has none. Whichever comes first closes the guest's connection
// at that moment and the write fails.
func TestAnAgentStateRequestsWriteEndsAtEitherBound(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		parent time.Duration
		want   time.Duration
	}{
		"the open's context first": {parent: 100 * time.Millisecond, want: 100 * time.Millisecond},
		"its own bound":            {want: agentAskBound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if c.parent > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.parent)
					defer cancel()
				}

				s := &stalledStream{closed: make(chan struct{})}
				start := time.Now()

				if err := askAgentState(ctx, s); err == nil {
					t.Error("a write the guest never took was answered nil")
				}

				if took := time.Since(start); took != c.want {
					t.Errorf("the write ended after %v, want %v", took, c.want)
				}

				select {
				case <-s.closed:
				default:
					t.Error("the guest's connection was left open")
				}
			})
		})
	}
}

// A REQUEST THE GUEST NEVER TAKES ENDS WITH THE OPEN: the node's write is bounded by the
// open's context, the connection is closed under it, and the open is refused, never held.
func TestAnAgentStateRequestTheGuestNeverTakesEndsWithTheOpen(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)

	a, host := newAllocatorWithHost(t)
	p := &stallingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker},
		stream: &stalledStream{closed: make(chan struct{})}}
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}, host,
		&fakeJIT{setID: 7}, p, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		_, err := r.OpenStream(ctx, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgent, Compute: compute})
		done <- err
	}()

	select {
	case err := <-done:
		if got := refusalCode(t, err); got != nodeapi.StreamUnavailable {
			t.Errorf("refused %s, want %s", got, nodeapi.StreamUnavailable)
		}
	// BELOW agentAskBound, so only the open's own context can have ended the write: the
	// write's fallback bound would end it only after this has failed the test.
	case <-time.After(agentAskBound / 2):
		t.Fatal("the open was held by a write the guest never took past its own context")
	}

	select {
	case <-p.stream.closed:
	default:
		t.Error("the guest's connection was left open")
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
		"not a workspace's jail": {open: here, dial: fmt.Errorf("/srv/jail/x: %w", provider.ErrNotWorkspace),
			want: nodeapi.StreamNotFound, dials: 1},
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
