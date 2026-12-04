package workspacectl

import (
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// A SCHEDULED RUN'S TASK GOES ONLY BESIDE A TOKEN, AND A LAUNCH ALREADY SENT IS NEVER STOPPED
// FOR ONE (#1321): without a token a launch never sent is ended, and one sent before, whose
// answer may have been lost while its guest ran, goes again asking nothing.
func TestATaskGoesOnlyBesideATokenAndASentLaunchIsNeverStopped(t *testing.T) {
	t.Parallel()

	task := agentTask{Prompt: "Fix the flaky test.", Mode: "acceptEdits"}

	for name, c := range map[string]struct {
		task   agentTask
		proved bool
		phase  workspace.Phase
		want   agentTask
		end    bool
	}{
		"a token, never sent":           {task, true, workspace.PhasePlaced, task, false},
		"a token, sent before":          {task, true, workspace.PhaseLaunching, task, false},
		"no token, never sent":          {task, false, workspace.PhasePlaced, agentTask{}, true},
		"no token, sent before":         {task, false, workspace.PhaseLaunching, agentTask{}, false},
		"no task and no token":          {agentTask{}, false, workspace.PhasePlaced, agentTask{}, false},
		"no task, a token, sent before": {agentTask{}, true, workspace.PhaseLaunching, agentTask{}, false},
	} {
		got, end := taskBesideToken(c.task, c.proved, c.phase)
		if got != c.want || end != c.end {
			t.Errorf("%s: the start sends %+v and ends %t, want %+v and %t", name, got, end, c.want, c.end)
		}
	}
}
