package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// destroysNamingAHome is how many destroys the wire was asked that named a home.
func destroysNamingAHome(w *scriptedWire) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := 0

	for i := range w.asked {
		if c := &w.asked[i]; c.Kind == nodeapi.CommandWorkspaceDestroy && c.Workspace != nil && c.Workspace.Home != nil {
			n++
		}
	}

	return n
}

// A STOP RECORDS WHAT BECAME OF ITS OWNER'S HOME, AND A RESUME SAYS SO (#1316): a destroy
// names the workspace's home, so its node settles it; a guest that did not is recorded,
// by its reason, and a resume of the conversation is refused, saying why in words, until
// its owner accepts what the home holds; a stop settled on its guest's word records nothing.
func TestAStopRecordsWhatBecameOfItsHomeAndAResumeSaysSo(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.homeUnsettled = "agent"
	wire.mu.Unlock()

	removeWorkspace(t, ctl, a, first.ID)

	if destroysNamingAHome(wire) == 0 {
		t.Fatal("the workspace's destroy named no home, so its node could settle nothing")
	}

	if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != "agent" {
		t.Fatalf("the stop recorded the home unsettled for %q, want agent", got)
	}

	resume := func(name string, accept bool) error {
		_, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat",
			GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main",
			AcceptUnsettled: accept})

		return err
	}

	if err := resume("refused", false); !errors.Is(err, workspacectl.ErrConversationUnsettled) ||
		!strings.Contains(err.Error(), "its coding agent did not end in time") ||
		!strings.Contains(err.Error(), "--accept-unsettled") {
		t.Fatalf("a resume of a conversation stopped unsettled answered %v, want refused saying why", err)
	}

	// ACCEPTED, IT GOES AHEAD, and its own stop, settled this time, clears the record.
	wire.mu.Lock()
	wire.homeUnsettled = ""
	wire.mu.Unlock()

	if err := resume("accepted", true); err != nil {
		t.Fatalf("a resume accepting what the home holds: %v", err)
	}

	open, err := a.OpenWorkspaces(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("the accepted resume recorded %d workspaces (%v)", len(open), err)
	}

	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, open[0].ID)

	if got := workspaceRow(t, a, open[0].ID).HomeUnsettled; got != "" {
		t.Fatalf("a stop settled on its guest's word recorded %q, want nothing", got)
	}
}

// A NODE TOO OLD TO SETTLE A HOME IS RECORDED SO (#1316): its stop names the home, and the
// node, below VersionHomeSettle, answers nothing of it, so the home's last writes are
// could-not-tell, and said to be for that reason.
func TestAStopByANodeTooOldToSettleIsRecordedSo(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeSettle - 1}
	wire.mu.Unlock()

	removeWorkspace(t, ctl, a, first.ID)

	row := workspaceRow(t, a, first.ID)
	if row.HomeUnsettled != nodeapi.HomeTooOld {
		t.Fatalf("a stop by a node below VersionHomeSettle recorded %q, want too_old", row.HomeUnsettled)
	}

	if got := workspace.DescribeHomeUnsettled(row.HomeUnsettled); !strings.Contains(got, "too old to settle") {
		t.Fatalf("too_old reads %q to its owner", got)
	}
}

// A SUSPEND NAMES ITS HOME TOO, so its node writes it back before the capture, keeping the
// agent (#1316), and what became of it is recorded as a destroy's is.
func TestASuspendNamesItsHomeAndRecordsItsSync(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.homeUnsettled = "sync"
	wire.mu.Unlock()

	sealable(t, a)

	if err := ctl.Request(ctx, first.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	for range 6 {
		if workspaceRow(t, a, first.ID).State == workspace.StateSuspended {
			break
		}

		passes(t, ctl, 1)
	}

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceSuspend); got.Home == nil {
		t.Fatal("the suspend named no home, so its node could write nothing back before the capture")
	}

	if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != "sync" {
		t.Fatalf("the suspend recorded the home unsettled for %q, want sync", got)
	}

	// RESUMED, THEN STOPPED SETTLED: the same workspace's record is cleared on its guest's word.
	if err := ctl.Request(ctx, first.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	for range 6 {
		if workspaceRow(t, a, first.ID).State == workspace.StateRunning {
			break
		}

		passes(t, ctl, 1)
	}

	wire.mu.Lock()
	wire.homeUnsettled = ""
	wire.mu.Unlock()

	removeWorkspace(t, ctl, a, first.ID)

	if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != "" {
		t.Fatalf("a stop settled on its guest's word left the record %q, want it cleared", got)
	}
}

// WHETHER A STOP OWED ITS HOME AN ANSWER IS THE WORKSPACE'S OWN RECORD (#1316), never the wire
// or the configuration at its stop: a workspace whose conversation is kept in a home, stopped
// by a node that could not name it (below VersionHomes) or say what became of it, is recorded
// so. (One whose conversation is kept nowhere is not: TestAConversationNeverKeptInAHomeIsNotResumed.)
func TestAStopOwesItsHomeAnAnswerByTheWorkspacesRecord(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire   int
		silent bool
		want   string
	}{
		"a node that cannot name a home":       {wire: nodeapi.VersionHomes - 1, want: nodeapi.HomeTooOld},
		"a node too old to settle":             {wire: nodeapi.VersionHomeSettle - 1, want: nodeapi.HomeTooOld},
		"a current node that said nothing":     {wire: nodeapi.Version, silent: true, want: nodeapi.HomeUnanswered},
		"a current node that settled the home": {wire: nodeapi.Version},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := conversationController(t, &renamedAccess{})

			first := createdWorkspace(t, ctl, a, "first")
			passes(t, ctl, 2)

			if row := workspaceRow(t, a, first.ID); row.ConversationHome == "" {
				t.Fatal("the workspace recorded its conversation kept in no home")
			}

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.homeSilent = tc.silent
			wire.mu.Unlock()

			removeWorkspace(t, ctl, a, first.ID)

			if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != tc.want {
				t.Fatalf("the stop recorded %q of its home, want %q", got, tc.want)
			}
		})
	}
}

// AN ABORTED SUSPEND STOPPED NOTHING (#1316): what its workspace's home held recorded before
// it was asked is what it holds, never the placeholder it was asked under.
func TestAnAbortedSuspendKeepsWhatItsHomeHeld(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)

	if err := a.SetHomeUnsettled(ctx, first.ID, nodeapi.HomeTooOld); err != nil {
		t.Fatal(err)
	}

	wire.mu.Lock()
	wire.suspendAborts = true
	wire.mu.Unlock()

	sealable(t, a)

	if err := ctl.Request(ctx, first.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if wire.count(nodeapi.CommandWorkspaceSuspend) == 0 {
		t.Fatal("the suspend was never asked")
	}

	row := workspaceRow(t, a, first.ID)
	if row.State != workspace.StateRunning || row.HomeUnsettled != nodeapi.HomeTooOld {
		t.Fatalf("an aborted suspend left a %s workspace whose home is recorded %q, want a running one recorded "+
			"too_old as before", row.State, row.HomeUnsettled)
	}
}

// A RESUMED WORKSPACE WHOSE LAUNCH ANSWER WAS LOST OWES ITS HOME AN ANSWER STILL (#1316): its
// start may have written the conversation's home though its record never proved it kept
// there, so its stop by a node that cannot say what became of the home is recorded so.
func TestAResumeWhoseLaunchAnswerWasLostOwesItsHome(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	second, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "second", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}

	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.found, wire.running = true, true
	wire.mu.Unlock()

	passes(t, ctl, 3)

	row := workspaceRow(t, a, second.ID)
	if row.ConversationHome != "" || row.ResumeHome == "" {
		t.Fatalf("the resumed workspace recorded its conversation kept in %q, resumed from %q; the test needs "+
			"none proved and a resume's home", row.ConversationHome, row.ResumeHome)
	}

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes - 1}
	wire.mu.Unlock()

	removeWorkspace(t, ctl, a, second.ID)

	if got := workspaceRow(t, a, second.ID).HomeUnsettled; got != nodeapi.HomeTooOld {
		t.Fatalf("the stop of a resume whose launch answer was lost recorded %q of its home, want too_old", got)
	}
}
