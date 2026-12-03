package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// attachWorkspaces is the API's workspaces over one running workspace of user 1001's.
type attachWorkspaces struct {
	api.Workspaces

	ws workspace.Workspace
	// shares is the workspace's shares (#1322); grantees, those GitHub says may write
	// its repository; proofs, every grantee proof asked, when not nil.
	shares  []workspace.Share
	writers map[int64]bool
	proofs  *[]string
}

func (w attachWorkspaces) Get(context.Context, string) (workspace.Workspace, error) { return w.ws, nil }

func (w attachWorkspaces) Shares(context.Context, string) ([]workspace.Share, error) {
	return slices.Clone(w.shares), nil
}

func (w attachWorkspaces) ProveGrantee(_ context.Context, _ workspace.Workspace, person int64, write bool,
	ask api.Ask,
) error {
	fresh := ask.Fresh

	if w.proofs != nil {
		*w.proofs = append(*w.proofs, fmt.Sprintf("%d write=%t fresh=%t payer=%d", person, write, fresh, ask.Payer))
	}

	if w.writers[person] {
		return nil
	}

	return api.ErrNotProved
}

// attachProver answers a proof with err.
type attachProver struct{ err error }

func (p attachProver) ProveOwner(context.Context, workspace.Workspace, string) error { return p.err }

// attachStreams answers an open with err, or a stream.
type attachStreams struct {
	err   error
	opens []nodeapi.StreamOpen
	// resets is each reset the streams it opened were ended with.
	resets []byte
}

func (s *attachStreams) OpenNodeStream(_ context.Context, _ string, open nodeapi.StreamOpen,
) (io.ReadWriteCloser, error) {
	s.opens = append(s.opens, open)

	if s.err != nil {
		return nil, s.err
	}

	near, _ := net.Pipe()

	return &resetRecorder{Conn: near, s: s}, nil
}

// resetRecorder is a relay stream that records the reset it is ended with.
type resetRecorder struct {
	net.Conn

	s *attachStreams
}

func (r *resetRecorder) Reset(code byte) {
	r.s.resets = append(r.s.resets, code)
	_ = r.Close()
}

// anAttach is the attach source over user 1001's running workspace on its compute.
func anAttach(prover attachProver, streams *attachStreams) (*edgeAttach, *edgePreviews) {
	ws := aRunningPreviewWorkspace()
	ledger := &previewLedgerFake{ws: ws, found: true,
		computes: map[string]workspace.Compute{previewCompute: {ID: previewCompute, Node: "n7"}}}
	bindings := newEdgePreviews(ledger, streams, previewsConfigured(3000), slog.New(slog.DiscardHandler))

	return &edgeAttach{ops: api.NewWorkspaceOps(attachWorkspaces{ws: ws}), prover: prover, computes: ledger,
		plane: streams, bindings: bindings, base: context.Background()}, bindings
}

// theOwner is user 1001's session grant.
func theOwner(t *testing.T) *webauth.Grant {
	t.Helper()

	return webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat",
		SubjectID: "1001"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
}

// AN ATTACH OPENS THE WORKSPACE'S TERMINAL ON ITS COMPUTE'S NODE, BOUND TO THAT COMPUTE, only
// once the owner is proved again; each refusal is billet's own word for why.
func TestAnAttachIsOpenedOnlyForAProvedOwner(t *testing.T) {
	t.Parallel()

	streams := &attachStreams{}
	a, bindings := anAttach(attachProver{}, streams)

	att, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("the owner's attach was refused: %+v", refused)
	}
	defer att.End()

	if len(streams.opens) != 1 || streams.opens[0] != (nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceTerminal,
		Compute: previewCompute}) {
		t.Errorf("the attach opened %+v, want the workspace's terminal on its compute", streams.opens)
	}

	bindings.mu.Lock()
	held := len(bindings.bound)
	bindings.mu.Unlock()

	if held != 1 || att.Life.Err() != nil {
		t.Errorf("the attach holds %d bindings, its life %v", held, att.Life.Err())
	}

	// IN USE: the workspace is marked active, as a preview's request marks it.
	bindings.writes.Wait()

	ledger, ok := bindings.a.(*previewLedgerFake)
	if !ok {
		t.Fatalf("the bindings read %T", bindings.a)
	}

	ledger.mu.Lock()
	touched := ledger.touched
	ledger.mu.Unlock()

	if touched != 1 {
		t.Errorf("an open terminal marked its workspace in use %d times, want once", touched)
	}

	att.End()

	bindings.mu.Lock()
	held = len(bindings.bound)
	bindings.mu.Unlock()

	if held != 0 {
		t.Error("an ended attach kept its binding")
	}

	// EACH OF GITHUB'S ANSWERS AS Requests.ProveOwner WRAPS IT, so the words follow the
	// answer and not the wrapping: a denial, no App reaching the repository, and GitHub
	// not answering, which is could-not-tell.
	proved := func(err error) error {
		return fmt.Errorf("%w: %w: octocat may not attach to %s: %w", alloc.ErrWorkspaceRefused,
			workspacectl.ErrNotProved, previewWS, err)
	}

	for name, tc := range map[string]struct {
		prover attachProver
		status int
		code   string
	}{
		"no workspaces App":     {attachProver{fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNoWriteProof)}, http.StatusNotImplemented, api.CodeNotOffered},
		"GitHub refused":        {attachProver{proved(github.ErrNoWriteAccess)}, http.StatusForbidden, api.CodeForbidden},
		"no App reaches it":     {attachProver{proved(github.ErrNotCovered)}, http.StatusForbidden, api.CodeForbidden},
		"ids never recorded":    {attachProver{fmt.Errorf("%w: never recorded", alloc.ErrWorkspaceRefused)}, http.StatusForbidden, api.CodeForbidden},
		"GitHub could not tell": {attachProver{proved(errors.New("GitHub did not answer"))}, http.StatusServiceUnavailable, api.CodeUnavailable},
	} {
		streams := &attachStreams{}
		a, _ := anAttach(tc.prover, streams)

		_, refused := a.Open(t.Context(), theOwner(t), previewWS)
		if refused == nil || refused.Status != tc.status || refused.Code != tc.code || len(streams.opens) != 0 {
			t.Errorf("%s: answered %+v having opened %d streams, want %d %s and none", name, refused,
				len(streams.opens), tc.status, tc.code)
		}

		if refused := a.Recheck(t.Context(), theOwner(t), previewWS); refused == nil || refused.Status != tc.status {
			t.Errorf("%s: a recheck answered %+v, want %d", name, refused, tc.status)
		}
	}

	// ANOTHER PERSON is answered as a workspace that does not exist, and asks GitHub nothing.
	other := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "mallory",
		SubjectID: "2002"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))

	b, _ := anAttach(attachProver{errors.New("asked")}, &attachStreams{})
	if _, refused := b.Open(t.Context(), other, previewWS); refused == nil || refused.Status != http.StatusNotFound {
		t.Errorf("another person's attach answered %+v, want 404", refused)
	}

	// A WORKSPACE NOT RUNNING says so, and asks GitHub nothing either.
	suspended := aRunningPreviewWorkspace()
	suspended.State = workspace.StateSuspended
	b.ops = api.NewWorkspaceOps(attachWorkspaces{ws: suspended})

	if _, refused := b.Open(t.Context(), theOwner(t), previewWS); refused == nil || refused.Status != http.StatusConflict {
		t.Errorf("an attach to a suspended workspace answered %+v, want 409", refused)
	}
}

// THE NODE'S ANSWER TO A TERMINAL'S OPEN IS WORDED BY WHAT IT MEANS, and a refused open lets
// its binding go.
func TestAnAttachsRefusedOpenSaysWhy(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"a guest serving no terminal": {nodeplane.ErrStreamNoListener, http.StatusNotImplemented, api.CodeNotOffered},
		"a node older than the kind":  {nodeplane.ErrStreamUnknownKind, http.StatusNotImplemented, api.CodeNotOffered},
		"a node older than the relay": {nodeplane.ErrChannelTooOld, http.StatusNotImplemented, api.CodeNotOffered},
		"no such instance":            {nodeplane.ErrStreamNotFound, http.StatusConflict, api.CodeConflict},
		"not proved running yet":      {nodeplane.ErrStreamNotRunning, http.StatusServiceUnavailable, api.CodeUnavailable},
		"a node not connected":        {nodeplane.ErrNoChannel, http.StatusServiceUnavailable, api.CodeUnavailable},
		"a guest unreachable":         {nodeplane.ErrStreamUnavailable, http.StatusServiceUnavailable, api.CodeUnavailable},
	} {
		a, bindings := anAttach(attachProver{}, &attachStreams{err: tc.err})

		_, refused := a.Open(t.Context(), theOwner(t), previewWS)
		if refused == nil || refused.Status != tc.status || refused.Code != tc.code {
			t.Errorf("%s: answered %+v, want %d %s", name, refused, tc.status, tc.code)
		}

		bindings.mu.Lock()
		held := len(bindings.bound)
		bindings.mu.Unlock()

		if held != 0 {
			t.Errorf("%s: a refused open kept its binding", name)
		}
	}
}

// NO NODE WIRE, NO TERMINAL: said as not offered once the person is known to own the
// workspace, and GitHub is asked nothing.
func TestAnAttachWithNoNodeWireIsNotOffered(t *testing.T) {
	t.Parallel()

	a, _ := anAttach(attachProver{errors.New("asked")}, &attachStreams{})
	a.plane, a.bindings = nil, nil

	if _, refused := a.Open(t.Context(), theOwner(t), previewWS); refused == nil ||
		refused.Status != http.StatusNotImplemented || refused.Code != api.CodeNotOffered {
		t.Errorf("an attach with no node wire answered %+v, want 501 not_offered", refused)
	}
}

// A MOVE WHILE A TERMINAL OPENS REFUSES IT, and closes the stream that opened late: no
// terminal is handed over on the compute the workspace left.
func TestAMoveWhileATerminalOpensRefusesIt(t *testing.T) {
	t.Parallel()

	streams := &movingStreams{}
	a, bindings := anAttach(attachProver{}, nil)
	a.plane = streams
	streams.move = func() {
		bindings.mu.Lock()
		defer bindings.mu.Unlock()

		for b := range bindings.bound {
			b.cancel(nil)
		}
	}

	_, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused == nil || refused.Status != http.StatusConflict {
		t.Fatalf("a terminal opened across a move answered %+v, want 409", refused)
	}

	if !streams.closed {
		t.Error("the stream that opened late was left open")
	}
}

// movingStreams opens a stream, moving the workspace while it does.
type movingStreams struct {
	move   func()
	closed bool
}

func (s *movingStreams) OpenNodeStream(context.Context, string, nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	s.move()

	return &closeRecorder{s: s}, nil
}

type closeRecorder struct {
	io.ReadWriter

	s *movingStreams
}

func (c *closeRecorder) Close() error {
	c.s.closed = true

	return nil
}

// A STOP THE BINDING HAS NOT SEEN YET STILL REFUSES THE TERMINAL: the workspace is read again
// once the terminal has opened, and one that no longer runs where it opened is refused, its
// stream ended at once.
func TestAStopWhileATerminalOpensRefusesIt(t *testing.T) {
	t.Parallel()

	streams := &attachStreams{}
	a, bindings := anAttach(attachProver{}, streams)

	running := aRunningPreviewWorkspace()
	stopped := running
	stopped.State = workspace.StateSuspending

	a.ops = api.NewWorkspaceOps(&changingWorkspaces{reads: []workspace.Workspace{running, stopped}})

	if _, refused := a.Open(t.Context(), theOwner(t), previewWS); refused == nil ||
		refused.Status != http.StatusConflict {
		t.Fatalf("a terminal opened across a stop answered %+v, want 409", refused)
	}

	if len(streams.opens) != 1 {
		t.Fatalf("the terminal was opened %d times", len(streams.opens))
	}

	// ABORTED, NOT CLOSED, and its binding let go.
	if !bytes.Equal(streams.resets, []byte{mux.ResetLost}) {
		t.Errorf("the refused terminal's stream was reset %v, want once as lost", streams.resets)
	}

	bindings.mu.Lock()
	held := len(bindings.bound)
	bindings.mu.Unlock()

	if held != 0 {
		t.Errorf("a refused terminal left %d bindings held", held)
	}
}

// changingWorkspaces answers each read with the next of reads, and the last after them.
type changingWorkspaces struct {
	api.Workspaces

	mu    sync.Mutex
	reads []workspace.Workspace
}

func (c *changingWorkspaces) Get(context.Context, string) (workspace.Workspace, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	ws := c.reads[0]
	if len(c.reads) > 1 {
		c.reads = c.reads[1:]
	}

	return ws, nil
}
