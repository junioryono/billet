package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// EVERY WORKSPACE'S AGENT STARTS ON A CONVERSATION OF BILLET'S (#1037): a new one, its
// own, unless a create resumes one; and a resumed one is held by one open workspace of
// its owner's at a time, freed only by a workspace whose computes are all proved gone.
func TestAConversationIsHeldByOneOpenWorkspaceOfItsOwner(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	holder, _ := runningWorkspace(t, a, g, "holder")
	other, _ := createWorkspace(t, a, g, "other")

	if workspace.CheckConversation(holder.Conversation) != nil || holder.ConversationResumed ||
		holder.Conversation == other.Conversation {
		t.Fatalf("two creates recorded conversations %q and %q (resumed %t); want two of billet's, begun",
			holder.Conversation, other.Conversation, holder.ConversationResumed)
	}

	// ITS ROOM BACK, by its compute's refusal: the host holds four.
	if err := a.MarkComputeRefused(ctx, other.CurrentCompute, 0, "refused", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	resume := func(name string, owner int64) (workspace.Workspace, error) {
		ws, _, err := a.CreateWorkspace(ctx, CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: owner, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: name, GoldenID: g.ID, CreatedBy: "test",
			Conversation: holder.Conversation, ConversationResumed: true,
		})

		return ws, err
	}

	// HELD WHILE IT RUNS, AND WHILE IT IS BEING DESTROYED: its agent may still be on it.
	if _, err := resume("early", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a running workspace holds answered %v, want ErrConversationHeld", err)
	}

	if err := a.RequestWorkspace(ctx, holder.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.BeginDestroy(ctx, holder.ID, wsOf(t, a, holder.ID).Epoch); err != nil {
		t.Fatalf("BeginDestroy: %v", err)
	}

	if _, err := resume("destroying", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a destroying workspace holds answered %v", err)
	}

	// AND IN EVERY OTHER OPEN STATE, its VMM or its checkout still there: the index and
	// the check alike.
	for _, s := range []workspace.State{workspace.StateNeedsRecovery, workspace.StateSuspended,
		workspace.StateCreating, workspace.StateSuspending, workspace.StateResuming} {
		setState(t, a, holder.ID, s)

		if _, err := resume("held-"+strings.ReplaceAll(string(s), "_", "-"), 583231); !errors.Is(err, ErrConversationHeld) {
			t.Fatalf("a resume of a conversation a %s workspace holds answered %v", s, err)
		}
	}

	// ANOTHER PERSON'S HOLD IS NOTHING TO THEM, and nothing of theirs is told.
	if held, err := a.WorkspacesOfConversation(ctx, 1002, holder.Conversation); err != nil || len(held) != 0 {
		t.Fatalf("another person's lookup of the conversation found %d workspaces, %v", len(held), err)
	}

	if _, err := resume("theirs", 1002); err != nil {
		t.Fatalf("another person's resume of an id one of octocat's holds: %v", err)
	}

	// FREED ONCE ITS WORKSPACE IS DESTROYED: every compute of it proved gone.
	setState(t, a, holder.ID, workspace.StateDestroyed)

	resumed, err := resume("resumed", 583231)
	if err != nil {
		t.Fatalf("a resume of a conversation whose workspace is destroyed: %v", err)
	}

	if resumed.Conversation != holder.Conversation || !resumed.ConversationResumed {
		t.Fatalf("the resume recorded %q (resumed %t)", resumed.Conversation, resumed.ConversationResumed)
	}

	if _, err := resume("twice", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a second resume while the first holds answered %v", err)
	}

	// FREED BY A FAILED WORKSPACE TOO: one that never ran, every compute proved gone.
	setState(t, a, resumed.ID, workspace.StateFailed)

	if _, err := resume("after-failed", 583231); err != nil {
		t.Fatalf("a resume of a conversation whose workspace failed: %v", err)
	}

	// THE NEWEST FIRST, the owner's alone.
	held, err := a.WorkspacesOfConversation(ctx, 583231, holder.Conversation)
	if err != nil || len(held) != 3 || held[0].Name != "after-failed" {
		t.Fatalf("octocat's workspaces of the conversation: %d, %v (newest %v)", len(held), err, names(held))
	}
}

// THE INDEX REFUSES WHAT THE CHECK COULD MISS: a second open row of one owner's on one
// conversation, however it is written (migration 107).
func TestTheLedgerRefusesTwoOpenWorkspacesOnOneConversation(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first, _ := createWorkspace(t, a, g, "first")
	second, _ := createWorkspace(t, a, g, "second")

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET conversation = $1 WHERE id = $2`, first.Conversation,
			second.ID)

		return err
	}); err == nil {
		t.Fatal("the ledger took a second open workspace of one owner on one conversation")
	}

	setState(t, a, first.ID, workspace.StateDestroyed)

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET conversation = $1 WHERE id = $2`, first.Conversation,
			second.ID)

		return err
	}); err != nil {
		t.Fatalf("the ledger refused a conversation whose other workspace is destroyed: %v", err)
	}
}

// A CHECKOUT'S BRANCH IS RECORDED AS ITS GUEST SAID, and moves no epoch.
func TestACheckoutsBranchIsRecorded(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "branched")

	if err := a.SetCheckoutBranch(t.Context(), ws.ID, "feature/x"); err != nil {
		t.Fatalf("SetCheckoutBranch: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.CheckoutBranch != "feature/x" || got.Epoch != ws.Epoch {
		t.Fatalf("the branch recorded %q at epoch %d, want feature/x at %d", got.CheckoutBranch, got.Epoch, ws.Epoch)
	}

	if err := a.SetCheckoutBranch(t.Context(), ws.ID, ""); err != nil {
		t.Fatalf("SetCheckoutBranch none: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.CheckoutBranch != "" {
		t.Fatalf("no branch claimed recorded %q", got.CheckoutBranch)
	}
}

// setState puts a workspace in a state by hand, as the transitions to it would leave it.
func setState(t *testing.T, a *Allocator, id string, s workspace.State) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = $1 WHERE id = $2`, string(s), id)

		return err
	}); err != nil {
		t.Fatalf("set %s %s: %v", id, s, err)
	}
}

func names(wss []workspace.Workspace) []string {
	out := make([]string, 0, len(wss))
	for i := range wss {
		out = append(out, wss[i].Name)
	}

	return out
}
