package app

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A STOP WHOSE ANSWER SAYS NOTHING OF ITS HOME IS COULD-NOT-TELL (#1316): the home is
// recorded unanswered before the stop is asked, and only what the node answers changes it,
// so a reply lost after the VMM stopped (asked again, it finds no VMM to settle) never
// leaves a reason the stop did not prove; a reason outside the set is unanswered too.
func TestAStopAnsweredWithNothingOfItsHomeIsUnanswered(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ unsettled, want string }{
		"nothing said":             {"", nodeapi.HomeUnanswered},
		"a reason outside the set": {"lost", nodeapi.HomeUnanswered},
	} {
		unsettled := tc.unsettled
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := conversationController(t, &renamedAccess{})

			first := createdWorkspace(t, ctl, a, "first")
			passes(t, ctl, 2)

			wire.mu.Lock()
			wire.homeSilent, wire.homeUnsettled = unsettled == "", unsettled
			wire.mu.Unlock()

			removeWorkspace(t, ctl, a, first.ID)

			if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != tc.want {
				t.Fatalf("a stop answered with %q of its home recorded %q, want %q", unsettled, got, tc.want)
			}
		})
	}
}

// A REFUSED REMOVAL SAYS WHAT BECAME OF ITS AGENT AS ITS NODE ANSWERED IT, never guessed
// from the wire (#1316): started again, stopped, or never ended; and nothing having stopped,
// what its home held recorded before is what it holds.
func TestARefusedRemovalSaysWhatItsNodeDidWithItsAgent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answer        nodeapi.WorkspaceResult
		want          workspace.RemovalRefusal
		before, after string
	}{
		"started again": {nodeapi.WorkspaceResult{CheckoutUnsaved: true, AgentRestarted: true},
			workspace.RemovalUnsavedAgentRestarted, "sync", "sync"},
		"stopped": {nodeapi.WorkspaceResult{CheckoutUnread: true, AgentNotRestarted: true},
			workspace.RemovalUnreadAgentStopped, "sync", "sync"},
		"never ended": {nodeapi.WorkspaceResult{CheckoutUnsaved: true}, workspace.RemovalUnsaved, "sync", "sync"},
		// AN EARLIER ASK'S PLACEHOLDER IS NEVER KEPT: nothing stopped then either.
		"after a lost answer": {nodeapi.WorkspaceResult{CheckoutUnsaved: true}, workspace.RemovalUnsaved,
			nodeapi.HomePending, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := conversationController(t, &renamedAccess{})
			ctx := t.Context()

			first := createdWorkspace(t, ctl, a, "first")
			passes(t, ctl, 2)

			if err := a.SetHomeUnsettled(ctx, first.ID, tc.before); err != nil {
				t.Fatal(err)
			}

			answer := tc.answer

			wire.mu.Lock()
			wire.removal = &answer
			wire.mu.Unlock()

			if err := a.RequestRemoval(ctx, first.ID, "octocat", true); err != nil {
				t.Fatalf("RequestRemoval: %v", err)
			}

			passes(t, ctl, 2)

			row := workspaceRow(t, a, first.ID)
			if row.RemovalRefusal != tc.want || row.State != workspace.StateRunning {
				t.Fatalf("the refused removal recorded %q on a %s workspace, want %q on a running one",
					row.RemovalRefusal, row.State, tc.want)
			}

			if row.HomeUnsettled != tc.after {
				t.Fatalf("a removal that stopped nothing left the home recorded %q, want %q", row.HomeUnsettled,
					tc.after)
			}
		})
	}
}

// EITHER HOLDER UNSETTLED REFUSES A RESUME (#1316): the newest, and the one that kept the
// conversation in the home when the newest never ran its agent (a resume ended before its
// start asks nothing of a guest when it stops).
func TestEitherHolderUnsettledRefusesAResume(t *testing.T) {
	t.Parallel()

	for _, unsettled := range []string{"kept", "latest"} {
		t.Run(unsettled, func(t *testing.T) {
			t.Parallel()

			ctl, a, _ := conversationController(t, &renamedAccess{})
			ctx := t.Context()

			first := createdWorkspace(t, ctl, a, "first")
			passes(t, ctl, 2)

			removeWorkspace(t, ctl, a, first.ID)

			resume := func(name string, accept bool) (workspace.Workspace, error) {
				return ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat",
					GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main",
					AcceptUnsettled: accept})
			}

			// A NEWER HOLDER THAT NEVER RAN: created, and removed before any start.
			never, err := resume("never", false)
			if err != nil {
				t.Fatalf("a resume of a settled conversation: %v", err)
			}

			if err := a.RequestRemoval(ctx, never.ID, "octocat", false); err != nil {
				t.Fatal(err)
			}

			for range 6 {
				if workspaceRow(t, a, never.ID).State.Terminal() {
					break
				}

				passes(t, ctl, 1)
			}

			holder := first.ID
			if unsettled == "latest" {
				holder = never.ID
			}

			if err := a.SetHomeUnsettled(ctx, holder, "sync"); err != nil {
				t.Fatal(err)
			}

			if _, err := resume("third", false); !errors.Is(err, workspacectl.ErrConversationUnsettled) {
				t.Fatalf("a resume whose %s holder is unsettled answered %v, want refused", unsettled, err)
			}

			if _, err := resume("third", true); err != nil {
				t.Fatalf("a resume accepting what the home holds: %v", err)
			}
		})
	}
}
