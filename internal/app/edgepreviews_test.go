package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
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
}

func (l *previewLedgerFake) Workspace(context.Context, string) (workspace.Workspace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	switch {
	case l.readErr != nil:
		return workspace.Workspace{}, l.readErr
	case !l.found:
		return workspace.Workspace{}, alloc.ErrWorkspaceNotFound
	}

	return l.ws, nil
}

func (l *previewLedgerFake) OpenWorkspaces(context.Context) ([]workspace.Workspace, error) {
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
		CurrentCompute: previewCompute}
}

// A PREVIEW'S WORKSPACE IS READ AS THE EDGE AUTHORISES IT, AND OFFERS NO PORT UNTIL ONE IS
// RECORDED: the zero value is nothing, never everything. A workspace not running says so,
// one there is none of says that, and a read that fails is could-not-tell.
func TestAPreviewsWorkspaceIsReadAsTheEdgeAuthorisesIt(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
	p := newEdgePreviews(ledger, &previewStreamsFake{}, slog.New(slog.DiscardHandler))

	got, err := p.Target(t.Context(), previewWS)
	if err != nil || got.OwnerID != 1001 || got.Repository != "acme/api" || got.Compute != previewCompute {
		t.Fatalf("the workspace read as %+v, %v", got, err)
	}

	if len(got.Ports) != 0 {
		t.Errorf("a workspace with no recorded network offers the ports %v, want none", got.Ports)
	}

	ledger.set(func(l *previewLedgerFake) { l.ws.State = workspace.StateSuspended })

	if _, err := p.Target(t.Context(), previewWS); !errors.Is(err, edge.ErrWorkspaceNotRunning) {
		t.Errorf("a suspended workspace answered %v, want ErrWorkspaceNotRunning", err)
	}

	ledger.set(func(l *previewLedgerFake) { l.found = false })

	if _, err := p.Target(t.Context(), previewWS); !errors.Is(err, edge.ErrNoWorkspace) {
		t.Errorf("no workspace answered %v, want ErrNoWorkspace", err)
	}

	if _, err := p.Target(t.Context(), "not-an-id"); !errors.Is(err, edge.ErrNoWorkspace) {
		t.Errorf("an id no workspace could have answered %v, want ErrNoWorkspace", err)
	}

	ledger.set(func(l *previewLedgerFake) { l.found, l.readErr = true, errors.New("the ledger did not answer") })

	if _, err := p.Target(t.Context(), previewWS); err == nil || errors.Is(err, edge.ErrNoWorkspace) ||
		errors.Is(err, edge.ErrWorkspaceNotRunning) {
		t.Errorf("a read that failed answered %v, want could-not-tell", err)
	}
}

// A PREVIEW'S BINDING ENDS WHEN ITS WORKSPACE MOVES, STOPS, OR CANNOT BE READ, and holds
// otherwise: the loop reads the open workspaces while a binding is held.
func TestAPreviewsBindingEndsWhenItsWorkspaceMovesOrStops(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*previewLedgerFake){
		"moved":             func(l *previewLedgerFake) { l.ws.CurrentCompute = "another" },
		"suspended":         func(l *previewLedgerFake) { l.ws.State = workspace.StateSuspending },
		"destroyed":         func(l *previewLedgerFake) { l.found = false },
		"could not be read": func(l *previewLedgerFake) { l.openErr = errors.New("the ledger did not answer") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true}
				p := newEdgePreviews(ledger, &previewStreamsFake{}, slog.New(slog.DiscardHandler))

				ctx, stop := context.WithCancel(t.Context())
				defer stop()

				go p.Run(ctx)

				life, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute})
				defer cancel()

				time.Sleep(3 * previewBindEvery)
				synctest.Wait()

				if err := life.Err(); err != nil {
					t.Fatalf("a binding to a running workspace on its compute ended: %v", err)
				}

				ledger.set(change)

				time.Sleep(previewBindEvery + time.Second)
				synctest.Wait()

				if life.Err() == nil {
					t.Errorf("%s: the binding held", name)
				}
			})
		})
	}
}

// A PREVIEW DIALS ITS WORKSPACE'S PORT ON THE NODE THAT RUNS ITS COMPUTE, through the relay
// channel, and marks the workspace active at most once a minute.
func TestAPreviewDialsItsComputesNode(t *testing.T) {
	t.Parallel()

	ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
		computes: map[string]workspace.Compute{previewCompute: {ID: previewCompute, Node: "n7"}}}
	streams := &previewStreamsFake{}
	p := newEdgePreviews(ledger, streams, slog.New(slog.DiscardHandler))

	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return at }

	target := edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute}

	for range 3 {
		conn, err := p.Dial(t.Context(), target, 3000)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		_ = conn.Close()
	}

	streams.mu.Lock()
	opens, kinds := streams.opens, streams.open
	streams.mu.Unlock()

	if len(opens) != 3 || opens[0] != "n7" || kinds[0] != (nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePort,
		Compute: previewCompute, Port: 3000}) {
		t.Fatalf("the preview opened %v %+v", opens, kinds)
	}

	if ledger.touched != 1 {
		t.Errorf("three dials in one minute marked the workspace active %d times, want once", ledger.touched)
	}

	at = at.Add(previewTouchEvery)

	if conn, err := p.Dial(t.Context(), target, 3000); err == nil {
		_ = conn.Close()
	}

	if ledger.touched != 2 {
		t.Errorf("a dial a minute later marked the workspace active %d times in all, want twice", ledger.touched)
	}
}
