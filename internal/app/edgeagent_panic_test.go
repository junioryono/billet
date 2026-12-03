package app

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// panickingPlane panics on every open, as a latent bug or a malformed answer could.
type panickingPlane struct{}

func (panickingPlane) OpenNodeStream(context.Context, string, nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	panic("an open that panics")
}

// A PANIC IN THE SHARED READ IS ITS OWN, answered unreachable, never the control plane's: the
// read runs on a goroutine of its own that nothing else recovers. Its readers are let go and
// its slot freed.
func TestAPanicInTheSharedReadIsAnsweredUnreachable(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning,
			CurrentCompute: "c1"}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, panickingPlane{})

		start := time.Now()

		// AT ONCE, never at the deadline: the read's readers are let go by its own end.
		if state := r.read(t.Context(), running); state != unknownAgent(apiwire.AgentWhyUnreachable) ||
			time.Since(start) != 0 {
			t.Errorf("a read that panicked answered %+v after %v, want unreachable at once", state,
				time.Since(start))
		}

		synctest.Wait()

		r.mu.Lock()
		asking, kept := len(r.asking), r.answered["c1"]
		r.mu.Unlock()

		if asking != 0 {
			t.Errorf("a read that panicked still holds %d slots", asking)
		}

		if kept.state != unknownAgent(apiwire.AgentWhyUnreachable) {
			t.Errorf("a read that panicked kept %+v, want unreachable to back off from", kept.state)
		}
	})
}
