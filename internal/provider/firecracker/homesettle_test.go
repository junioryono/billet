package firecracker

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// settleAgent is a guest's agent a test scripts, recording what it was asked.
type settleAgent struct {
	endErr, syncErr, startErr error

	mu    sync.Mutex
	asked []string
}

func (a *settleAgent) note(act string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.asked = append(a.asked, act)
}

func (a *settleAgent) acts() string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return strings.Join(a.asked, ",")
}

func (a *settleAgent) End(context.Context) error   { a.note("end"); return a.endErr }
func (a *settleAgent) Sync(context.Context) error  { a.note("sync"); return a.syncErr }
func (a *settleAgent) Start(context.Context) error { a.note("start"); return a.startErr }

// settleGuest serves the real checkout service, with agent, on every connection the
// provider dials; old answers as a guest whose image predates the words.
func settleGuest(agent guestcheckout.Agent, old bool) func(context.Context, string) (io.ReadWriteCloser, error) {
	return func(context.Context, string) (io.ReadWriteCloser, error) {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if old {
				line := make([]byte, 64)
				if _, err := guest.Read(line); err != nil {
					return
				}

				if _, err := guest.Write([]byte(`{"state":"unread","why":"request"}` + "\n")); err != nil {
					return
				}

				return
			}

			// ITS ERROR IS THE ASKER'S CLOSE: what is asserted is what the asker read.
			if err := (&guestcheckout.Server{Checkout: &fakeCheckoutGuest{}, Agent: agent}).Answer(
				context.Background(), guest); err != nil {
				return
			}
		}()

		return node, nil
	}
}

// A WORKSPACE'S HOME IS SETTLED ON ITS GUEST'S WORD, AND ONLY ON IT (#1316): settled is
// nil; an agent or a sync that failed names its reason; a guest whose image predates the
// words is too old; one that cannot be reached is unanswered. Each word asks its own act.
func TestAWorkspacesHomeIsSettledOnItsGuestsWordAlone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		agent *settleAgent
		old   bool
		ask   func(*Provider, context.Context) error
		why   string
		acts  string
	}{
		{"settled", &settleAgent{}, false, func(p *Provider, ctx context.Context) error {
			return p.SettleHome(ctx, theInstance)
		}, "", "end,sync"},
		{"the agent did not end", &settleAgent{endErr: errors.New("running")}, false,
			func(p *Provider, ctx context.Context) error { return p.SettleHome(ctx, theInstance) },
			provider.UnsettledAgent, "end,sync"},
		{"the sync failed", &settleAgent{syncErr: errors.New("EIO")}, false,
			func(p *Provider, ctx context.Context) error { return p.SettleHome(ctx, theInstance) },
			provider.UnsettledSync, "end,sync"},
		{"synced", &settleAgent{}, false, func(p *Provider, ctx context.Context) error {
			return p.SyncHome(ctx, theInstance)
		}, "", "sync"},
		{"restarted", &settleAgent{}, false, func(p *Provider, ctx context.Context) error {
			return p.ResumeAgent(ctx, theInstance)
		}, "", "start"},
		{"not restarted", &settleAgent{startErr: errors.New("failed")}, false,
			func(p *Provider, ctx context.Context) error { return p.ResumeAgent(ctx, theInstance) },
			provider.UnsettledAgent, "start"},
		{"an image that predates the words", &settleAgent{}, true,
			func(p *Provider, ctx context.Context) error { return p.SettleHome(ctx, theInstance) },
			provider.UnsettledTooOld, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
			h.p.checkoutDialer = settleGuest(tc.agent, tc.old)

			err := tc.ask(h.p, t.Context())
			if got := provider.UnsettledWhy(err); got != tc.why {
				t.Fatalf("the home's settlement answered %q (%v), want %q", got, err, tc.why)
			}

			if got := tc.agent.acts(); got != tc.acts {
				t.Fatalf("the guest's agent was asked %q, want %q", got, tc.acts)
			}
		})
	}
}

// A GUEST THAT CANNOT BE REACHED, OR AN INSTANCE THAT IS NO WORKSPACE, is unanswered: never
// settled.
func TestAHomeNobodyCouldAskIsUnanswered(t *testing.T) {
	t.Parallel()

	h, _, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	h.p.checkoutDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		return nil, errors.New("nothing in the guest is listening on that port")
	}

	if got := provider.UnsettledWhy(h.p.SettleHome(t.Context(), theInstance)); got != provider.UnsettledUnanswered {
		t.Fatalf("a guest that could not be reached was answered %q, want unanswered", got)
	}

	if got := provider.UnsettledWhy(h.p.SettleHome(t.Context(), "billet-0000000000000000000000000000dead")); got !=
		provider.UnsettledUnanswered {
		t.Fatalf("an instance with no jail was answered %q, want unanswered", got)
	}
}

// THE NODE'S HOLD ENDS BEFORE THE GUEST'S (#1316), a second of the guest deadline's
// truncation to spare: a stop the node proves within its hold was killed while the guest
// still held its agent's start back.
func TestTheNodesSettleHoldEndsBeforeTheGuests(t *testing.T) {
	t.Parallel()

	if provider.SettleHolds+time.Second >= guestcheckout.SettledFor {
		t.Fatalf("the node holds a settle %s and the guest %s: a stop proved inside the node's may come after "+
			"the guest's", provider.SettleHolds, guestcheckout.SettledFor)
	}
}
