package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	previewWS      = "0123456789abcdef0123456789abcdef"
	previewCompute = "fedcba9876543210fedcba9876543210"
)

// previewLedgerFake is the ledger a preview reads: one workspace a test changes, and
// reads a test can make fail.
type previewLedgerFake struct {
	mu       sync.Mutex
	ws       workspace.Workspace
	found    bool
	readErr  error
	openErr  error
	touched  int
	computes map[string]workspace.Compute
	reads    int
	// hang holds every read of the open workspaces until it is given up on, and during
	// runs inside one, as what happens while it is read.
	hang   bool
	during func()
	// stuck holds a read of the open workspaces, whatever its context, until closed.
	stuck chan struct{}
	// late answers a read of the open workspaces, in full, only once its context ended.
	late bool
	// after answers a read of the open workspaces, in full, after this long, whatever its
	// context.
	after time.Duration
	// shares is every open workspace's shares, and sharesErr what a read of them answers
	// instead (#1322).
	shares    map[string][]workspace.Share
	sharesErr error
}

func (l *previewLedgerFake) OpenWorkspaceShares(context.Context) (map[string][]workspace.Share, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.sharesErr != nil {
		return nil, l.sharesErr
	}

	out := make(map[string][]workspace.Share, len(l.shares))
	for id, s := range l.shares {
		out[id] = slices.Clone(s)
	}

	return out, nil
}

func (l *previewLedgerFake) Workspace(context.Context, string) (workspace.Workspace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.reads++

	switch {
	case l.readErr != nil:
		return workspace.Workspace{}, l.readErr
	case !l.found:
		return workspace.Workspace{}, alloc.ErrWorkspaceNotFound
	}

	return l.ws, nil
}

func (l *previewLedgerFake) OpenWorkspaces(ctx context.Context) ([]workspace.Workspace, error) {
	l.mu.Lock()
	hang, during, stuck, late, after := l.hang, l.during, l.stuck, l.late, l.after
	l.mu.Unlock()

	if after > 0 {
		time.Sleep(after)

		l.mu.Lock()
		defer l.mu.Unlock()

		return []workspace.Workspace{l.ws}, nil
	}

	if late {
		<-ctx.Done()

		l.mu.Lock()
		defer l.mu.Unlock()

		return []workspace.Workspace{l.ws}, nil
	}

	if stuck != nil {
		<-stuck

		l.mu.Lock()
		defer l.mu.Unlock()

		return []workspace.Workspace{l.ws}, nil
	}

	if hang {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	if during != nil {
		during()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.openErr != nil {
		return nil, l.openErr
	}

	if !l.found {
		return nil, nil
	}

	return []workspace.Workspace{l.ws}, nil
}

func (l *previewLedgerFake) WorkspaceCompute(_ context.Context, id string) (workspace.Compute, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.computes[id], nil
}

func (l *previewLedgerFake) RecordWorkspaceActivity(context.Context, string, time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.touched++

	return nil
}

func (l *previewLedgerFake) set(edit func(*previewLedgerFake)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	edit(l)
}

// previewStreamsFake records the opens a preview asks of a node.
type previewStreamsFake struct {
	mu    sync.Mutex
	opens []string
	open  []nodeapi.StreamOpen
}

func (s *previewStreamsFake) OpenNodeStream(_ context.Context, node string, open nodeapi.StreamOpen,
) (io.ReadWriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.opens = append(s.opens, node)
	s.open = append(s.open, open)

	near, _ := net.Pipe()

	return near, nil
}

func aRunningPreviewWorkspace() workspace.Workspace {
	return workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, State: workspace.StateRunning,
		CurrentCompute: previewCompute, Network: `{"allow":[],"preview_ports":[3000,8080]}`}
}

// previewsConfigured is server.workspaces with the preview ports a deployment allows.
func previewsConfigured(ports ...uint16) *config.WorkspacesConfig {
	return &config.WorkspacesConfig{Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}},
		PreviewPorts: ports}}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A PREVIEW'S WORKSPACE IS READ AS THE EDGE AUTHORISES IT: a workspace not running says
// so, one there is none of says that, an id no workspace could have is never read, and a
// read that fails is could-not-tell.
func TestAPreviewsWorkspaceIsReadAsTheEdgeAuthorisesIt(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
	p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

	got, err := p.Target(t.Context(), previewWS, theOwner(t))
	if err != nil || got.OwnerID != 1001 || got.Repository != "acme/api" || got.Compute != previewCompute {
		t.Fatalf("the workspace read as %+v, %v", got, err)
	}

	ledger.set(func(l *previewLedgerFake) { l.ws.State = workspace.StateSuspended })

	if _, err := p.Target(t.Context(), previewWS, theOwner(t)); !errors.Is(err, edge.ErrWorkspaceNotRunning) {
		t.Errorf("a suspended workspace answered %v, want ErrWorkspaceNotRunning", err)
	}

	ledger.set(func(l *previewLedgerFake) { l.found = false })

	if _, err := p.Target(t.Context(), previewWS, theOwner(t)); !errors.Is(err, edge.ErrNoWorkspace) {
		t.Errorf("no workspace answered %v, want ErrNoWorkspace", err)
	}

	// AN ID NO WORKSPACE COULD HAVE IS NONE, and the ledger, which holds one, is not asked.
	ledger.set(func(l *previewLedgerFake) { l.found, l.ws.ID, l.reads = true, "not-an-id", 0 })

	if _, err := p.Target(t.Context(), "not-an-id", theOwner(t)); !errors.Is(err, edge.ErrNoWorkspace) || ledger.reads != 0 {
		t.Errorf("an id no workspace could have answered %v after %d reads, want ErrNoWorkspace and none", err,
			ledger.reads)
	}

	ledger.set(func(l *previewLedgerFake) { l.ws.ID, l.readErr = previewWS, errors.New("the ledger did not answer") })

	if _, err := p.Target(t.Context(), previewWS, theOwner(t)); err == nil || errors.Is(err, edge.ErrNoWorkspace) ||
		errors.Is(err, edge.ErrWorkspaceNotRunning) {
		t.Errorf("a read that failed answered %v, want could-not-tell", err)
	}
}

// A WORKSPACE OFFERS THE PREVIEW PORTS ITS RECORDED NETWORK NAMES AND THE CONFIGURATION STILL
// DOES, and none when either cannot say: no network recorded, one that does not read, or no
// workspaces configured. What cannot be read is never everything.
func TestAWorkspaceOffersOnlyThePortsItAndTheConfigurationName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		network    string
		configured *config.WorkspacesConfig
		want       []uint16
	}{
		"both name it":                 {`{"allow":[],"preview_ports":[3000,8080]}`, previewsConfigured(3000, 8080), []uint16{3000, 8080}},
		"the configuration narrowed":   {`{"allow":[],"preview_ports":[3000,8080]}`, previewsConfigured(3000), []uint16{3000}},
		"no network recorded":          {"", previewsConfigured(3000), nil},
		"a record that does not read":  {`{"allow":[]}`, previewsConfigured(3000), nil},
		"a record a node would refuse": {`{"allow":[],"preview_ports":[0]}`, previewsConfigured(3000), nil},
		"no workspaces configured":     {`{"allow":[],"preview_ports":[3000]}`, nil, nil},
		"none configured":              {`{"allow":[],"preview_ports":[3000]}`, previewsConfigured(), nil},
	} {
		ws := aRunningPreviewWorkspace()
		ws.Network = tc.network

		ledger := &previewLedgerFake{ws: ws, found: true}

		got, err := newEdgePreviews(ledger, &previewStreamsFake{}, tc.configured, discard()).Target(t.Context(), previewWS,
			theOwner(t))
		if err != nil || !slices.Equal(got.Ports, tc.want) {
			t.Errorf("%s: the workspace offers %v (%v), want %v", name, got.Ports, err, tc.want)
		}
	}
}

// A PREVIEW'S BINDING ENDS WHEN ITS WORKSPACE MOVES, STOPS, NO LONGER LISTS ITS PORT, OR
// CANNOT BE READ IN TIME, and holds otherwise: the loop reads the open workspaces while a
// binding is held.
func TestAPreviewsBindingEndsWhenItsWorkspaceMovesOrStops(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*previewLedgerFake){
		"moved":             func(l *previewLedgerFake) { l.ws.CurrentCompute = "another" },
		"suspended":         func(l *previewLedgerFake) { l.ws.State = workspace.StateSuspending },
		"destroyed":         func(l *previewLedgerFake) { l.found = false },
		"its port unlisted": func(l *previewLedgerFake) { l.ws.Network = `{"allow":[],"preview_ports":[8080]}` },
		"could not be read": func(l *previewLedgerFake) { l.openErr = errors.New("the ledger did not answer") },
		"never answered":    func(l *previewLedgerFake) { l.hang = true },
		"stuck past its context": func(l *previewLedgerFake) {
			l.stuck = make(chan struct{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
				p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000, 8080), discard())

				// A STUCK READ IS LET GO at the end, so the bubble ends.
				defer ledger.set(func(l *previewLedgerFake) {
					if l.stuck != nil {
						close(l.stuck)
					}
				})

				ctx, stop := context.WithCancel(t.Context())
				defer stop()

				go p.Run(ctx)

				life, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute, Basis: edge.BasisOwner,
					Ports: []uint16{3000}})
				defer cancel()

				time.Sleep(3 * previewBindEvery)
				synctest.Wait()

				if err := life.Err(); err != nil {
					t.Fatalf("a binding to a running workspace on its compute ended: %v", err)
				}

				ledger.set(change)

				time.Sleep(previewBindEvery + previewBindRead + time.Second)
				synctest.Wait()

				if life.Err() == nil {
					t.Errorf("%s: the binding held", name)
				}
			})
		})
	}
}

// A BINDING MADE WHILE A FAILED READ RAN ENDS WITH THE REST: it was never watched.
func TestABindingMadeDuringAFailedReadEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		go p.Run(ctx)

		_, first := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute, Basis: edge.BasisOwner,
			Ports: []uint16{3000}})
		defer first()

		during := make(chan context.Context, 1)

		ledger.set(func(l *previewLedgerFake) {
			l.openErr = errors.New("the ledger did not answer")
			l.during = func() {
				ledger.set(func(l *previewLedgerFake) { l.during = nil })

				life, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute, Basis: edge.BasisOwner,
					Ports: []uint16{3000}})
				t.Cleanup(cancel)

				during <- life
			}
		})

		time.Sleep(previewBindEvery + time.Second)
		synctest.Wait()

		select {
		case life := <-during:
			if life.Err() == nil {
				t.Fatal("a binding made while a failed read ran was left standing")
			}
		default:
			t.Fatal("no binding was made while the read ran")
		}
	})
}

// A PREVIEW DIALS ITS WORKSPACE'S PORT ON THE NODE THAT RUNS ITS COMPUTE, through the relay
// channel.
func TestAPreviewDialsItsComputesNode(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
		computes: map[string]workspace.Compute{previewCompute: {ID: previewCompute, Node: "n7"}}}
	streams := &previewStreamsFake{}
	p := newEdgePreviews(ledger, streams, previewsConfigured(3000), discard())

	conn, err := p.Dial(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute}, 3000)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	_ = conn.Close()

	streams.mu.Lock()
	opens, kinds := streams.opens, streams.open
	streams.mu.Unlock()

	if len(opens) != 1 || opens[0] != "n7" || kinds[0] != (nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort,
		Compute: previewCompute, Port: 3000}) {
		t.Fatalf("the preview opened %v %+v", opens, kinds)
	}
}

// A PREVIEW IN USE MARKS ITS WORKSPACE ACTIVE AT MOST ONCE A MINUTE, beside its requests,
// and forgets a workspace no preview used lately.
func TestAPreviewInUseMarksItsWorkspaceActive(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
	p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return at }

	target := edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute}

	for range 3 {
		p.Used(t.Context(), target)
	}

	p.writes.Wait()

	if ledger.touched != 1 {
		t.Errorf("three uses in one minute marked the workspace active %d times, want once", ledger.touched)
	}

	at = at.Add(previewTouchEvery)
	p.Used(t.Context(), target)
	p.writes.Wait()

	if ledger.touched != 2 {
		t.Errorf("a use a minute later marked the workspace active %d times in all, want twice", ledger.touched)
	}

	at = at.Add(2 * previewTouchEvery)
	p.Used(t.Context(), edge.PreviewTarget{Workspace: "another"})
	p.writes.Wait()

	p.mu.Lock()
	_, kept := p.touched[previewWS]
	p.mu.Unlock()

	if kept {
		t.Error("a workspace no preview used for two minutes is still remembered")
	}
}

// ONCE THE BINDING LOOP HAS STOPPED, A USE STARTS NO WRITE: the loop waited for the last
// one, and nothing is left running past it.
func TestAPreviewStartsNoWriteOnceStopped(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
	p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

	ctx, stop := context.WithCancel(t.Context())
	stop()
	p.Run(ctx)

	p.Used(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute})
	p.writes.Wait()

	ledger.mu.Lock()
	touched := ledger.touched
	ledger.mu.Unlock()

	if touched != 0 {
		t.Errorf("a use after the loop stopped wrote %d times", touched)
	}
}

// A LEDGER THAT ANSWERS ONLY AFTER ITS READ'S BOUND IS NOT BELIEVED, however good the
// answer, and once that read has returned the next is made.
func TestAnAnswerPastTheBoundIsDiscarded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true, late: true}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		if _, _, err := p.readOpen(t.Context(), false); err == nil {
			t.Fatal("an answer that came after the read's bound was taken")
		}

		synctest.Wait()

		ledger.set(func(l *previewLedgerFake) { l.late = false })

		if open, _, err := p.readOpen(t.Context(), false); err != nil || len(open) != 1 {
			t.Fatalf("the read after it answered %v, %v", open, err)
		}
	})
}

// THE BINDING LOOP RETURNS ONLY AFTER ITS READ HAS: nothing it started outlives it.
func TestTheBindingLoopReturnsAfterItsRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		stuck := make(chan struct{})
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true, stuck: stuck}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		_, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute, Basis: edge.BasisOwner,
			Ports: []uint16{3000}})
		defer cancel()

		ctx, stop := context.WithCancel(t.Context())
		returned := make(chan struct{})

		go func() {
			defer close(returned)

			p.Run(ctx)
		}()

		time.Sleep(previewBindEvery + time.Second)
		stop()
		synctest.Wait()

		select {
		case <-returned:
			t.Fatal("the binding loop returned while its read had not")
		default:
		}

		close(stuck)
		synctest.Wait()

		select {
		case <-returned:
		default:
			t.Fatal("the binding loop never returned after its read did")
		}
	})
}

// AN ANSWER AT THE VERY BOUND IS NOT ONE WITHIN IT, whichever of it and the deadline's timer
// runs first: the clock is asked.
func TestAnAnswerAtTheBoundIsNotOneWithinIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true, after: previewBindRead}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		if _, _, err := p.readOpen(t.Context(), false); err == nil {
			t.Fatal("an answer at the read's bound was taken")
		}

		synctest.Wait()
	})
}
