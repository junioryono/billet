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
	wire.homeUnsettled, wire.homeSettled = "", true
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
	wire.homeUnsettled, wire.homeSettled = "", true
	wire.mu.Unlock()

	removeWorkspace(t, ctl, a, first.ID)

	if got := workspaceRow(t, a, first.ID).HomeUnsettled; got != "" {
		t.Fatalf("a stop settled on its guest's word left the record %q, want it cleared", got)
	}
}
