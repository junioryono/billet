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
			Conversation: holder.Conversation, ConversationResumed: true, ResumeHome: "cephfs",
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
	if latest, kept, err := a.ConversationHolders(ctx, 1002, holder.Conversation); err != nil || latest != nil ||
		kept != nil {
		t.Fatalf("another person's lookup of the conversation found %v and %v, %v", latest, kept, err)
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

	// THE NEWEST, the owner's alone, and the newest that kept it in a home: none did here.
	latest, kept, err := a.ConversationHolders(ctx, 583231, holder.Conversation)
	if err != nil || latest == nil || latest.Name != "after-failed" || kept != nil {
		t.Fatalf("octocat's holders of the conversation: %v, kept %v, %v", latest, kept, err)
	}

	if err := a.SetConversationHome(ctx, holder.ID, "efs"); err != nil {
		t.Fatal(err)
	}

	if _, kept, err := a.ConversationHolders(ctx, 583231, holder.Conversation); err != nil || kept == nil ||
		kept.ID != holder.ID || kept.ConversationHome != "efs" {
		t.Fatalf("the holder that kept it in a home is %v, %v; want %s on efs", kept, err, holder.ID)
	}
}

// THE INDEX REFUSES WHAT THE CHECK COULD MISS: a second open row of one owner's on one
// conversation, however it is written (migration 108).
func TestTheLedgerRefusesTwoOpenWorkspacesOnOneConversation(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first, _ := createWorkspace(t, a, g, "first")
	second, _ := createWorkspace(t, a, g, "second")

	// EVERY OPEN STATE IS IN THE INDEX, written behind the allocator's own check.
	for _, s := range []workspace.State{workspace.StateCreating, workspace.StateRunning, workspace.StateSuspending,
		workspace.StateSuspended, workspace.StateResuming, workspace.StateDestroying, workspace.StateNeedsRecovery} {
		setState(t, a, first.ID, s)

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE workspaces SET conversation = $1 WHERE id = $2`, first.Conversation,
				second.ID)

			return err
		}); err == nil {
			t.Fatalf("the ledger took a second open workspace of one owner on one conversation, the first %s", s)
		}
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

// A REMOVAL FORGETS THE BRANCH CLAIMED BEFORE, in the transaction accepting it, guarded or
// not, but a discard lifting a guarded removal keeps the claim that removal's read recorded
// (#1037).
func TestADiscardForgetsTheBranchClaimedBefore(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	plain, _ := runningWorkspace(t, a, g, "plain")
	lifted, _ := runningWorkspace(t, a, g, "lifted")

	for _, id := range []string{plain.ID, lifted.ID} {
		if err := a.SetCheckoutBranch(ctx, id, "feature/a"); err != nil {
			t.Fatal(err)
		}
	}

	if err := a.RequestRemoval(ctx, plain.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	if got := wsOf(t, a, plain.ID).CheckoutBranch; got != "" {
		t.Fatalf("a discard kept the branch claimed before, %q", got)
	}

	if err := a.RequestRemoval(ctx, lifted.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval guarded: %v", err)
	}

	if got := wsOf(t, a, lifted.ID).CheckoutBranch; got != "" {
		t.Fatalf("a guarded removal kept the branch claimed before it, %q", got)
	}

	// WHAT THE GUARDED REMOVAL'S READ CLAIMED, recorded once the removal is.
	if err := a.SetCheckoutBranch(ctx, lifted.ID, "feature/a"); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRemoval(ctx, lifted.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval lifting the guard: %v", err)
	}

	if got := wsOf(t, a, lifted.ID).CheckoutBranch; got != "feature/a" {
		t.Fatalf("a discard lifting a guarded removal forgot that removal's claim, %q", got)
	}

	// A RESUME NAMES THE HOME IT IS KEPT IN.
	if _, _, err := a.CreateWorkspace(ctx, CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "homeless", GoldenID: g.ID, CreatedBy: "test",
		Conversation: "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10", ConversationResumed: true,
	}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "names the home") {
		t.Fatalf("a resume naming no home answered %v", err)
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
