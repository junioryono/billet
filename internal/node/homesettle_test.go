package node

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// settlingProvider is a backend that reads a checkout and settles a home: SettleHome,
// SyncHome and ResumeAgent answer what a test sets, and each records itself, before the
// stop it comes before.
type settlingProvider struct {
	*checkoutProvider

	settleErr, startErr error
	// afterSaved runs once DestroySaved has answered, and settleTakes is how long a settle
	// takes.
	afterSaved  func()
	settleTakes time.Duration

	mu   sync.Mutex
	acts []string
}

func (p *settlingProvider) note(act string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.acts = append(p.acts, act)
}

func (p *settlingProvider) SettleHome(context.Context, string) error {
	p.note("settle")
	time.Sleep(p.settleTakes)

	return p.settleErr
}

func (p *settlingProvider) SyncHome(context.Context, string) error {
	p.note("sync")

	return p.settleErr
}

func (p *settlingProvider) ResumeAgent(ctx context.Context, _ string) error {
	p.note("resume-agent")

	// A START AGAIN ASKED UNDER THE COMMAND'S CANCELLATION never reaches its guest.
	if err := ctx.Err(); err != nil {
		return err
	}

	return p.startErr
}

func (p *settlingProvider) DestroySaved(ctx context.Context, instance string) (provider.Teardown, error) {
	p.note("destroy-saved")

	teardown, err := p.checkoutProvider.DestroySaved(ctx, instance)
	if p.afterSaved != nil {
		p.afterSaved()
	}

	return teardown, err
}

func (p *settlingProvider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	p.note("destroy")

	return p.checkoutProvider.Destroy(ctx, id)
}

func (p *settlingProvider) done() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return strings.Join(p.acts, ",")
}

// settlingRunner is a runner over a settling backend, whose homes are let go of by a
// recorder, for one workspace's VMM.
func settlingRunner(t *testing.T, p *settlingProvider, compute string) *Runner {
	t.Helper()

	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
	records := filepath.Join(t.TempDir(), "homes")

	return New(ledger, host, &fakeJIT{setID: 7}, p, nil,
		WithHomes(map[string]HomeAttacher{config.HomesCephFS: &recordingHomes{records: records}}, records))
}

// A WORKSPACE'S HOME IS SETTLED BEFORE ITS VMM IS STOPPED, AND SAID SO (#1316): a destroy
// naming its home asks the guest to settle it, then destroys, and answers settled on the
// guest's word or unsettled by its reason; one naming no home asks nothing; a removal
// settles before its freeze, and one then refused starts the agent again, or says it could
// not.
func TestAWorkspacesHomeIsSettledBeforeItsVMMIsStopped(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		kind              nodeapi.CommandKind
		home              bool
		settleErr         error
		startErr          error
		saved             error
		acts              string
		settled           bool
		unsettled         string
		agentRestarted    bool
		agentNotRestarted bool
		// outlived proves every stop after its settle's hold: a settle that takes longer than
		// the hold, the stop then immediate.
		outlived bool
	}{
		"a destroy, settled": {kind: nodeapi.CommandWorkspaceDestroy, home: true, acts: "settle,destroy",
			settled: true},
		"a destroy, unsettled": {kind: nodeapi.CommandWorkspaceDestroy, home: true,
			settleErr: &provider.HomeUnsettled{Why: provider.UnsettledSync}, acts: "settle,destroy",
			unsettled: provider.UnsettledSync},
		"a destroy naming no home": {kind: nodeapi.CommandWorkspaceDestroy, acts: "destroy"},
		"a removal carried out": {kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			acts: "settle,destroy-saved", settled: true},
		"a removal refused, its agent started again": {kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			saved: provider.ErrCheckoutUnsaved, acts: "settle,destroy-saved,resume-agent", agentRestarted: true},
		"a removal failing could-not-tell, its agent started again": {kind: nodeapi.CommandWorkspaceDestroySaved,
			home: true, saved: errors.New("the VMM's pid could not be proved"), acts: "settle,destroy-saved,resume-agent",
			agentRestarted: true},
		"a removal refused by a guest too old to settle, whose agent was never ended": {
			kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			settleErr: &provider.HomeUnsettled{Why: provider.UnsettledTooOld}, saved: provider.ErrCheckoutUnread,
			acts: "settle,destroy-saved"},
		"a removal refused, its agent not started again": {kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			saved: provider.ErrCheckoutUnread, startErr: errors.New("failed"),
			acts: "settle,destroy-saved,resume-agent", agentNotRestarted: true},
		"a removal refused, its settle having ended nothing": {kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			saved: provider.ErrCheckoutUnsaved, startErr: &provider.HomeUnsettled{Why: provider.UnsettledNoAgent},
			acts: "settle,destroy-saved,resume-agent"},
		"a removal refused, its guest too old to start the agent again": {kind: nodeapi.CommandWorkspaceDestroySaved,
			home: true, settleErr: &provider.HomeUnsettled{Why: provider.UnsettledUnanswered},
			saved: provider.ErrCheckoutUnsaved, startErr: &provider.HomeUnsettled{Why: provider.UnsettledTooOld},
			acts: "settle,destroy-saved,resume-agent"},
		"a destroy proved after its settle's hold": {kind: nodeapi.CommandWorkspaceDestroy, home: true,
			outlived: true, acts: "settle,destroy", unsettled: provider.UnsettledUnanswered},
		"a removal proved after its settle's hold": {kind: nodeapi.CommandWorkspaceDestroySaved, home: true,
			outlived: true, acts: "settle,destroy-saved", unsettled: provider.UnsettledUnanswered},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			p := &settlingProvider{checkoutProvider: &checkoutProvider{fakeProvider: fake, saved: tc.saved},
				settleErr: tc.settleErr, startErr: tc.startErr}
			r := settlingRunner(t, p, compute)
			if tc.outlived {
				r.settleHolds, p.settleTakes = 20*time.Millisecond, 50*time.Millisecond
			}

			cmd := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker}
			if tc.home {
				cmd.Home = aNamedHome()
			}

			// THE COMMAND CANCELLED ONCE ITS REMOVAL IS ANSWERED: the start again still goes.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			p.afterSaved = cancel

			res := r.WorkspaceCommand(ctx, tc.kind, cmd, false)
			if !res.OK && tc.saved == nil {
				t.Fatalf("answered %s", res.Error)
			}

			if got := p.done(); got != tc.acts {
				t.Fatalf("asked the backend %q, want %q", got, tc.acts)
			}

			if res.Workspace.HomeSettled != tc.settled || res.Workspace.HomeUnsettled != tc.unsettled ||
				res.Workspace.AgentRestarted != tc.agentRestarted || res.Workspace.AgentNotRestarted != tc.agentNotRestarted {
				t.Fatalf("answered settled %v unsettled %q agent restarted %v not restarted %v, want %v %q %v %v",
					res.Workspace.HomeSettled, res.Workspace.HomeUnsettled, res.Workspace.AgentRestarted,
					res.Workspace.AgentNotRestarted, tc.settled, tc.unsettled, tc.agentRestarted, tc.agentNotRestarted)
			}
		})
	}
}

// A BACKEND THAT CANNOT SETTLE A HOME IS TOO OLD TO: its stop goes ahead, and says so.
func TestABackendThatCannotSettleAHomeIsTooOld(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake}

	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
	records := filepath.Join(t.TempDir(), "homes")
	r := New(ledger, host, &fakeJIT{setID: 7}, cp, nil,
		WithHomes(map[string]HomeAttacher{config.HomesCephFS: &recordingHomes{records: records}}, records))

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker, Home: aNamedHome()}, false)
	if !res.OK || !res.Workspace.Stopped || res.Workspace.HomeUnsettled != provider.UnsettledTooOld {
		t.Fatalf("a destroy on a backend that settles nothing answered %+v (%s), want stopped and too old",
			res.Workspace, res.Error)
	}
}

// settlingSuspender is a backend that suspends and settles a home, recording each act.
type settlingSuspender struct {
	*suspendingHost

	syncErr, suspendErr error
	acts                []string
}

func (h *settlingSuspender) note(act string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.acts = append(h.acts, act)
}

func (h *settlingSuspender) SettleHome(context.Context, string) error {
	h.note("settle")

	return nil
}

func (h *settlingSuspender) SyncHome(context.Context, string) error {
	h.note("sync")

	return h.syncErr
}

func (h *settlingSuspender) ResumeAgent(context.Context, string) error {
	h.note("resume-agent")

	return nil
}

func (h *settlingSuspender) SuspendWorkspace(_ context.Context, req provider.SuspendRequest) (
	provider.GenerationEvidence, provider.Teardown, error,
) {
	h.note("suspend")

	if req.Sealer == nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested, errors.New("no sealer")
	}

	if h.suspendErr != nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested, h.suspendErr
	}

	return provider.GenerationEvidence{}, provider.TeardownStopped, nil
}

// A SUSPEND'S HOME IS SETTLED BY ITS GUEST'S OWN BARRIER (#514, #1316): the node asks the
// backend's suspend alone, never a sync or a settle before it, and the home is answered
// settled only by a suspend that answered, of a compute that had one; an aborted one
// stopped nothing, says so, and what its home holds is what it held. The sealer the backend
// is handed is made from the command's own workspace, key id and key.
func TestASuspendSettlesItsHomeOnlyThroughItsBarrier(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		suspendErr error
		home       bool
		ok         bool
		aborted    bool
		settled    bool
	}{
		"suspended":          {home: true, ok: true, settled: true},
		"suspended, no home": {ok: true},
		"aborted":            {suspendErr: provider.ErrSuspendAborted, home: true, aborted: true},
		"could not be told":  {suspendErr: errors.New("could not tell"), home: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			fake.kind = config.ProviderFirecracker
			host := &settlingSuspender{suspendingHost: &suspendingHost{launchingHost: &launchingHost{fakeProvider: fake}},
				suspendErr: tc.suspendErr}

			var made []string

			sealers := func(workspaceID, keyID string, key *nodeapi.Credential) (provider.GenerationSealer, error) {
				made = append(made, workspaceID, keyID, key.Reveal())

				return passSealer{}, nil
			}

			a, node := newAllocatorWithHost(t)
			ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}
			records := filepath.Join(t.TempDir(), "homes")
			r := New(ledger, node, &fakeJIT{setID: 7}, host, nil,
				WithHomes(map[string]HomeAttacher{config.HomesCephFS: &recordingHomes{records: records}}, records),
				WithGenerationSealers(sealers))

			cmd := withGenerationKey(nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker,
				Workspace: strings.Repeat("b", workspace.IDLength), Generation: strings.Repeat("d", workspace.IDLength)})
			if tc.home {
				cmd.Home = aNamedHome()
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceSuspend, cmd, false)
			if res.OK != tc.ok || res.Workspace.Aborted != tc.aborted {
				t.Fatalf("the suspend answered OK %v aborted %v (%s), want %v and %v", res.OK, res.Workspace.Aborted,
					res.Error, tc.ok, tc.aborted)
			}

			host.mu.Lock()
			acts := strings.Join(host.acts, ",")
			host.mu.Unlock()

			if acts != "suspend" {
				t.Fatalf("a suspend asked the backend %q, want the suspend alone", acts)
			}

			if want := []string{cmd.Workspace, cmd.GenerationKeyID, cmd.GenerationKey.Reveal()}; !slices.Equal(made,
				want) {
				t.Fatalf("the sealer was made for %d values other than the command's workspace, key id and key", len(made))
			}

			if res.Workspace.HomeSettled != tc.settled || res.Workspace.HomeUnsettled != "" {
				t.Fatalf("a suspend answered settled %v unsettled %q, want %v and none", res.Workspace.HomeSettled,
					res.Workspace.HomeUnsettled, tc.settled)
			}
		})
	}
}

// A SUSPEND OR A RESUME WITHOUT ITS KEY, OR ON A NODE THAT SEALS NOTHING, ASKS NOTHING OF
// THE BACKEND (#514): its generation would be written, or read, in the clear. Neither is
// answered aborted or nothing-started: a plane that sent one without a key is a version
// behind, and asks again until it is upgraded. AND A KEY ON ANY OTHER COMMAND IS REFUSED.
func TestNoGenerationIsSuspendedOrResumedWithoutItsKey(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume} {
		for name, tc := range map[string]struct {
			sealers GenerationSealers
			keyed   bool
			want    string
		}{
			"no key on the command":  {fakeGenerationSealers, false, "carries no key"},
			"a node sealing nothing": {nil, true, "seals no workspace's generation"},
			"a key the sealers refuse": {func(string, string, *nodeapi.Credential) (provider.GenerationSealer, error) {
				return nil, errors.New("refused " + strings.Repeat("k", 8))
			}, true, "does not make a sealer"},
		} {
			t.Run(string(kind)+"/"+name, func(t *testing.T) {
				t.Parallel()

				fake, compute := aWorkspaceVMM()
				fake.kind = config.ProviderFirecracker
				host := &settlingSuspender{suspendingHost: &suspendingHost{launchingHost: &launchingHost{
					fakeProvider: fake}}}

				a, node := newAllocatorWithHost(t)
				ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}

				var opts []Option
				if tc.sealers != nil {
					opts = append(opts, WithGenerationSealers(tc.sealers))
				}

				r := New(ledger, node, &fakeJIT{setID: 7}, host, nil, opts...)

				cmd := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker,
					Workspace: strings.Repeat("b", workspace.IDLength), Generation: strings.Repeat("d", workspace.IDLength)}
				if kind == nodeapi.CommandWorkspaceResume {
					cmd = aLaunch()
					cmd.Compute = compute
					cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
				}

				if tc.keyed {
					cmd = withGenerationKey(cmd)
				}

				res := r.WorkspaceCommand(t.Context(), kind, cmd, false)
				if res.OK || !strings.Contains(res.Error, tc.want) {
					t.Fatalf("the %s answered OK %v (%s), want refused saying %q", kind, res.OK, res.Error, tc.want)
				}

				// NEVER ABORTED OR NOTHING-STARTED, each final to the plane; A RESUME NOT ATTEMPTED,
				// which an older plane places again and asks again, and a suspend a plain error it
				// asks again.
				if res.Workspace.Aborted || res.Workspace.NothingStarted ||
					res.Workspace.NotAttempted != (kind == nodeapi.CommandWorkspaceResume) {
					t.Fatalf("the %s without its key answered %+v, want it asked again", kind, res.Workspace)
				}

				// THE KEY IS NEVER QUOTED, by the refusal or by what the sealers said.
				if strings.Contains(res.Error, withGenerationKey(cmd).GenerationKey.Reveal()) ||
					strings.Contains(res.Error, strings.Repeat("k", 8)) {
					t.Fatalf("the refusal quoted the key or the sealers' word: %s", res.Error)
				}

				host.mu.Lock()
				acts, resumed := strings.Join(host.acts, ","), host.resumed
				host.mu.Unlock()

				if acts != "" || resumed != 0 {
					t.Fatalf("a %s without its key asked the backend %q and resumed %d", kind, acts, resumed)
				}
			})
		}
	}

	// A KEY ON ANY OTHER COMMAND is not what it says, and is refused before it is read.
	fake, compute := aWorkspaceVMM()
	fake.kind = config.ProviderFirecracker
	host := &settlingSuspender{suspendingHost: &suspendingHost{launchingHost: &launchingHost{fakeProvider: fake}}}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}, node,
		&fakeJIT{setID: 7}, host, nil, WithGenerationSealers(fakeGenerationSealers))

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceDestroy, nodeapi.CommandWorkspaceFind,
		nodeapi.CommandWorkspaceLaunch} {
		cmd := withGenerationKey(nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker})

		if res := r.WorkspaceCommand(t.Context(), kind, cmd, false); res.OK ||
			!strings.Contains(res.Error, "only a suspend or a resume does") {
			t.Errorf("a %s carrying a generation key answered OK %v (%s), want refused", kind, res.OK, res.Error)
		}
	}
}
