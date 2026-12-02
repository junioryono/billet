package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// checkoutPlane is a node's relay as a checkout's read reaches it: it records each open,
// and answers the guest's line, or nothing, or the refusal a test sets.
type checkoutPlane struct {
	opens  []nodeapi.StreamOpen
	nodes  []string
	answer string
	err    error
	silent bool
}

func (p *checkoutPlane) OpenNodeStream(_ context.Context, node string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	p.opens, p.nodes = append(p.opens, open), append(p.nodes, node)

	if p.err != nil {
		return nil, p.err
	}

	near, far := net.Pipe()

	go func() {
		defer far.Close()

		if p.silent {
			if _, err := io.Copy(io.Discard, far); err != nil {
				return
			}

			return
		}

		if _, err := io.WriteString(far, p.answer); err != nil {
			return
		}
	}()

	return near, nil
}

type checkoutComputesOf map[string]workspace.Compute

func (c checkoutComputesOf) WorkspaceCompute(_ context.Context, id string) (workspace.Compute, error) {
	cmp, ok := c[id]
	if !ok {
		return workspace.Compute{}, errors.New("no such compute")
	}

	return cmp, nil
}

func encoded(t *testing.T, rep guestcheckout.Report) string {
	t.Helper()

	line, err := guestcheckout.Encode(rep)
	if err != nil {
		t.Fatal(err)
	}

	return string(line)
}

// A CHECKOUT IS READ FROM ITS WORKSPACE'S RUNNING GUEST, THROUGH THE NODE THAT RUNS IT: what
// the guest reports is the answer, anything else is unread and says why in billet's words.
func TestACheckoutIsReadFromItsGuestThroughItsNode(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}

	for name, tc := range map[string]struct {
		ws     workspace.Workspace
		plane  *checkoutPlane
		want   api.Checkout
		unread string
	}{
		"saved": {ws: running,
			plane: &checkoutPlane{answer: encoded(t, guestcheckout.Report{State: guestcheckout.Saved})}},
		"unsaved": {ws: running, plane: &checkoutPlane{answer: encoded(t, guestcheckout.Report{
			State: guestcheckout.Unsaved, Uncommitted: []string{"a.go"}, UnpushedMore: 2})},
			want: api.Checkout{Uncommitted: []string{"a.go"}, UnpushedMore: 2}},
		"submodules": {ws: running, plane: &checkoutPlane{answer: encoded(t, guestcheckout.Report{
			State: guestcheckout.Unread, Why: guestcheckout.WhySubmodules})}, unread: "submodules"},
		"malformed": {ws: running, plane: &checkoutPlane{answer: `{"state":"saved","extra":1}` + "\n"},
			unread: "could not be read"},
		"silent": {ws: running, plane: &checkoutPlane{silent: true}, unread: "could not be read"},
		"an older node": {ws: running, plane: &checkoutPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			unread: "upgrades the node"},
		"no reader": {ws: running, plane: &checkoutPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNoListener)},
			unread: "golden predates"},
		"suspended": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateSuspended, CurrentCompute: "c1"},
			plane: &checkoutPlane{}, unread: "suspended"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := &checkoutReader{computes: computes, plane: tc.plane, wait: 200 * time.Millisecond}

			got, err := r.read(t.Context(), tc.ws)

			if tc.unread != "" {
				u, ok := errors.AsType[*api.CheckoutUnread](err)
				if !ok || !strings.Contains(u.Why, tc.unread) {
					t.Fatalf("read answered %+v, %v; want unread saying %q", got, err, tc.unread)
				}

				// A WORKSPACE NOT RUNNING HAS NO GUEST TO ASK, and none is asked.
				if tc.ws.State != workspace.StateRunning && len(tc.plane.opens) != 0 {
					t.Fatalf("a %s workspace's checkout was asked: %v", tc.ws.State, tc.plane.opens)
				}

				return
			}

			if err != nil || fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("read answered %+v, %v; want %+v", got, err, tc.want)
			}

			if len(tc.plane.opens) != 1 || tc.plane.nodes[0] != "node-7" ||
				tc.plane.opens[0] != (nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceCheckout, Compute: "c1"}) {
				t.Fatalf("the read opened %v on %v", tc.plane.opens, tc.plane.nodes)
			}
		})
	}
}
