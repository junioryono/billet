package workspacectl

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// THE GUEST'S REASONS ARE THE LEDGER'S, word for word (#1150): workspace spells them again
// because a leaf imports nothing of the guest's, and a reason the guest gives that the
// ledger did not know would leave its clone pending for good.
func TestEveryReasonTheGuestGivesIsOneTheLedgerRecords(t *testing.T) {
	t.Parallel()

	for _, r := range guestclone.Reasons() {
		if !r.Valid() {
			t.Errorf("guestclone.Reasons lists %q, which it does not take", r)
		}

		state, why, settled := cloneOutcome(nodeapi.CloneOutcome{State: string(guestclone.Refused), Reason: string(r)})
		if !settled || state != workspace.CloneRefused || string(why) != string(r) || !why.Valid() {
			t.Errorf("the guest's %q is recorded %q/%q (settled %t)", r, state, why, settled)
		}

		if why.Describe("acme/web", "main", "g1") == "" {
			t.Errorf("the guest's %q is shown as nothing", r)
		}
	}

	for _, why := range []workspace.CloneRefusal{workspace.CloneHostPredates, workspace.CloneGoldenPredates} {
		if !why.Valid() || why.Describe("acme/web", "", "g1") == "" {
			t.Errorf("the host's %q is not a reason the ledger shows", why)
		}
	}
}

// ONLY A GUEST'S WELL-FORMED WORD THAT ITS CLONE GOES ON IS AN ANSWER THAT SETTLES
// NOTHING: anything else in no form a host gives counts as no answer at all.
func TestOnlyAWellFormedPendingIsAPendingAnswer(t *testing.T) {
	t.Parallel()

	if !clonePending(nodeapi.CloneOutcome{State: string(guestclone.Pending)}) {
		t.Error("the guest's pending was not read as pending")
	}

	for _, o := range []nodeapi.CloneOutcome{
		{},
		{State: "cloning"},
		{State: string(guestclone.Pending), Reason: string(guestclone.Failed)},
		{State: string(guestclone.Pending), Commit: "abc"},
		{State: string(guestclone.Pending), NotAsked: true},
		{State: string(guestclone.Pending), GoldenPredates: true},
		{State: string(guestclone.Cloned)},
	} {
		if clonePending(o) {
			t.Errorf("%+v was read as the guest's pending", o)
		}
	}
}

// AN ASK IS CUT SHORT BY THE BUDGET ONLY WHEN NO ANSWER ENDED IT (#1150): a failure, or a
// command its node was never handed, once the budget has ended; a delivered answer, could-
// not-tell included, is the host's, and is spaced out as one.
func TestOnlyAnAskNoAnswerEndedIsCutShort(t *testing.T) {
	t.Parallel()

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	undelivered := nodeapi.CommandResult{Error: "was not delivered", Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}
	couldNotTell := nodeapi.CommandResult{Error: "the guest did not answer", Workspace: &nodeapi.WorkspaceResult{}}
	failed := errors.New("the plane's wait ended")

	for name, c := range map[string]struct {
		ctx  context.Context
		res  nodeapi.CommandResult
		err  error
		want bool
	}{
		"a failure after the budget":           {ended, nodeapi.CommandResult{}, failed, true},
		"an undelivered ask after the budget":  {ended, undelivered, nil, true},
		"a delivered could-not-tell after it":  {ended, couldNotTell, nil, false},
		"an answer after the budget":           {ended, nodeapi.CommandResult{OK: true}, nil, false},
		"a failure within the budget":          {t.Context(), nodeapi.CommandResult{}, failed, false},
		"an undelivered ask within the budget": {t.Context(), undelivered, nil, false},
	} {
		if got := cutShort(c.ctx, c.res, c.err); got != c.want {
			t.Errorf("%s: cutShort = %t, want %t", name, got, c.want)
		}
	}
}
