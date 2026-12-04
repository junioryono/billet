package app

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// steeredGenerationKeys answers the fixed key, or a test's refusal for a suspend's ask
// (create) or a resume's, and counts what was asked.
type steeredGenerationKeys struct {
	mu                    sync.Mutex
	suspendErr, resumeErr error
	creates, opens        int
}

func (k *steeredGenerationKeys) GenerationKey(ctx context.Context, id string, create bool) (string,
	*nodeapi.Credential, error,
) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if create {
		k.creates++

		if k.suspendErr != nil {
			return "", nil, k.suspendErr
		}
	} else {
		k.opens++

		if k.resumeErr != nil {
			return "", nil, k.resumeErr
		}
	}

	return fixedGenerationKeys{}.GenerationKey(ctx, id, create)
}

func (k *steeredGenerationKeys) set(suspendErr, resumeErr error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.suspendErr, k.resumeErr = suspendErr, resumeErr
}

// settleTo runs passes until ws is in want, or six have run.
func settleTo(t *testing.T, ctl *workspacectl.Controller, id string, a interface {
	Workspace(ctx context.Context, id string) (workspace.Workspace, error)
}, want workspace.State,
) workspace.Workspace {
	t.Helper()

	var ws workspace.Workspace

	for range 6 {
		got, err := a.Workspace(t.Context(), id)
		if err != nil {
			t.Fatalf("read the workspace: %v", err)
		}

		if ws = got; ws.State == want {
			return ws
		}

		passes(t, ctl, 1)
	}

	return ws
}

// A SUSPEND THAT CANNOT BE SEALED IS NEVER SENT (#514): on a deployment with no sealing key
// it is undone and the workspace runs on, its VMM never asked; and a node registered below
// the wire that seals one is sent none: a suspend begun in that pass, never asked, is undone,
// and one begun in an earlier pass waits rather than undone, since an earlier ask may have
// reached it.
func TestASuspendThatCannotBeSealedIsNeverSent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		keyErr error
		wire   int
		// later, when set, is the wire the node speaks once the suspend was begun, its key
		// service answering by then.
		later int
		want  workspace.State
	}{
		"no sealing key":        {keyErr: workspacectl.ErrNoSealingKey, wire: nodeapi.Version, want: workspace.StateRunning},
		"a node below the wire": {wire: nodeapi.VersionSealedSuspends - 1, want: workspace.StateRunning},
		"a node below the wire once begun": {keyErr: context.DeadlineExceeded, wire: nodeapi.Version,
			later: nodeapi.VersionSealedSuspends - 1, want: workspace.StateSuspending},
		"a key service silent": {keyErr: context.DeadlineExceeded, wire: nodeapi.Version, want: workspace.StateSuspending},
		"sealed, at the wire":  {wire: nodeapi.VersionSealedSuspends, want: workspace.StateSuspended},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			keys := &steeredGenerationKeys{suspendErr: tc.keyErr}
			ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"}, Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
				workspacectl.WithGenerationKeys(keys))
			ws := runningWorkspace(t, ctl, a)

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.mu.Unlock()

			sealable(t, a)

			if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			// EVERY PASS RUN FIRST: a workspace reads running before its suspend is begun.
			passes(t, ctl, 4)

			if tc.later != 0 {
				keys.set(nil, nil)

				wire.mu.Lock()
				wire.wires = map[string]int{ctlNode: tc.later}
				wire.mu.Unlock()

				passes(t, ctl, 2)
			}

			got := settleTo(t, ctl, ws.ID, a, tc.want)
			if got.State != tc.want {
				t.Fatalf("the workspace is %s, want %s", got.State, tc.want)
			}

			// A SUSPEND BEGUN AND UNDONE, NOT ONE NEVER BEGUN: its generation is made unusable.
			gens, err := a.Generations(t.Context(), ws.ID)
			if err != nil || len(gens) != 1 {
				t.Fatalf("the workspace has %d generations (%v), want the suspend's one", len(gens), err)
			}

			if invalid := gens[0].State == workspace.GenerationInvalid; invalid != (tc.want == workspace.StateRunning) {
				t.Fatalf("the suspend's generation is %s, want invalid only for an undone suspend", gens[0].State)
			}

			sent := slices.Contains(wire.kinds(), nodeapi.CommandWorkspaceSuspend)
			if sent != (tc.want == workspace.StateSuspended) {
				t.Fatalf("a suspend was sent %v, want only when it is sealed (asked %v)", sent, wire.kinds())
			}

			if sent {
				if got := lastStart(t, wire, nodeapi.CommandWorkspaceSuspend); got.GenerationKey == nil ||
					got.GenerationKeyID == "" {
					t.Fatal("the suspend was sent without its generation key")
				}
			}
		})
	}
}

// A RESUME NEVER MAKES A KEY, AND ONE WITH NONE IS ENDED (#514): its generation never opens,
// so its start is refused rather than sent or waited on; a key service that does not answer
// holds the resume; and a resume that is sent carries the suspend's key.
func TestAResumeIsSentOnlyItsSuspendsKey(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		keyErr error
		// wire is what the node speaks when the resume is asked, the newest where zero.
		wire  int
		sent  bool
		ended bool
	}{
		"its key":               {sent: true},
		"no key":                {keyErr: workspacectl.ErrNoGenerationKey, ended: true},
		"a key service silent":  {keyErr: context.DeadlineExceeded},
		"a node below the wire": {wire: nodeapi.VersionSealedSuspends - 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			keys := &steeredGenerationKeys{}
			ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
				workspacectl.WithGenerationKeys(keys))
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)

			if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			if got := settleTo(t, ctl, ws.ID, a, workspace.StateSuspended); got.State != workspace.StateSuspended {
				t.Fatalf("the workspace is %s, want suspended", got.State)
			}

			keys.set(nil, tc.keyErr)

			if tc.wire != 0 {
				wire.mu.Lock()
				wire.wires = map[string]int{ctlNode: tc.wire}
				wire.mu.Unlock()
			}

			if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "octocat"); err != nil {
				t.Fatalf("request a resume: %v", err)
			}

			passes(t, ctl, 4)

			sent := slices.Contains(wire.kinds(), nodeapi.CommandWorkspaceResume)
			if sent != tc.sent {
				t.Fatalf("a resume was sent %v, want %v (asked %v)", sent, tc.sent, wire.kinds())
			}

			// SENT WITH THE SUSPEND'S OWN KEY, asked for without making one.
			if sent {
				if got := lastStart(t, wire, nodeapi.CommandWorkspaceResume); got.GenerationKey == nil ||
					got.GenerationKeyID != "dk-fixed" {
					t.Fatal("the resume was sent without the workspace's generation key")
				}
			}

			keys.mu.Lock()
			creates, opens := keys.creates, keys.opens
			keys.mu.Unlock()

			if creates != 1 {
				t.Fatalf("the key was asked to be made %d times, want once, by the suspend alone", creates)
			}

			// A RESUME HELD FOR ITS NODE'S WIRE UNWRAPS NOTHING.
			if (opens > 0) != (tc.wire == 0) {
				t.Fatalf("the resume's key was asked for %d times, want only for a node at the wire", opens)
			}

			if got := resumeEnded(t, a, ws.ID); got != tc.ended {
				t.Fatalf("the resume's start was ended %v, want %v", got, tc.ended)
			}

			if tc.ended {
				return
			}

			// ONE HELD IS NEVER ENDED: it waits, its generation unspent, and goes once it can.
			if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateResuming &&
				!tc.sent {
				t.Fatalf("a held resume's workspace is %s (%v), want resuming", got.State, err)
			}

			keys.set(nil, nil)

			wire.mu.Lock()
			wire.wires = nil
			wire.mu.Unlock()

			passes(t, ctl, 2)

			if !slices.Contains(wire.kinds(), nodeapi.CommandWorkspaceResume) {
				t.Fatalf("a held resume was never sent once it could be (asked %v)", wire.kinds())
			}
		})
	}
}

// resumeEnded is whether a start of ws's generation was ended for having no key.
func resumeEnded(t *testing.T, a interface {
	WorkspaceComputesOf(ctx context.Context, id string) ([]workspace.Compute, error)
}, id string,
) bool {
	t.Helper()

	computes, err := a.WorkspaceComputesOf(t.Context(), id)
	if err != nil {
		t.Fatalf("read the computes: %v", err)
	}

	for i := range computes {
		if c := &computes[i]; c.GenerationID != "" && c.Phase == workspace.PhaseRefused &&
			strings.Contains(c.Detail, "no generation key") {
			return true
		}
	}

	return false
}

// EVIDENCE CARRYING THE KEY A SUSPEND WAS SENT IS NEVER RECORDED (#514): refused as any
// evidence the ledger refuses, its VMM released on the node's proof it stopped and the
// workspace sent to recovery, and no generation the ledger holds names the key.
func TestASuspendsEvidenceEchoingItsKeyIsNeverRecorded(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	wire.mu.Lock()
	wire.echoKey = true
	wire.mu.Unlock()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateNeedsRecovery {
		t.Fatalf("a suspend whose evidence echoed its key left the workspace %s (%v), want needs_recovery",
			got.State, err)
	}

	gens, err := a.Generations(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("Generations: %v", err)
	}

	for i := range gens {
		if g := &gens[i]; strings.Contains(g.Evidence.Record, fixedGenerationKey) || g.State == workspace.GenerationComplete {
			t.Fatalf("generation %s was recorded %s with the evidence the node echoed", g.ID, g.State)
		}
	}
}
