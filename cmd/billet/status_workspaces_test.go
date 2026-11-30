package main

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// NOTHING IS SAID WHEN WORKSPACES HOLD NOTHING, and otherwise every state and every
// host's charge is, golden builds named.
func TestStatusSaysWhatWorkspacesHold(t *testing.T) {
	t.Parallel()

	if got := workspaceStatusLines(nil, nil); len(got) != 0 {
		t.Fatalf("with no workspace the status printed %q", got)
	}

	open := []workspace.Workspace{{State: workspace.StateRunning}, {State: workspace.StateRunning},
		{State: workspace.StateSuspended}}
	computes := []workspace.Compute{
		{Node: "b-host", Kind: workspace.KindWorkspace, VCPU: 2, Memory: 4 * config.GiB},
		{Node: "a-host", Kind: workspace.KindWorkspace, VCPU: 4, Memory: 8 * config.GiB},
		{Node: "a-host", Kind: workspace.KindGoldenBuild, VCPU: 2, Memory: 4 * config.GiB},
	}

	got := workspaceStatusLines(open, computes)
	if len(got) != 3 {
		t.Fatalf("the status printed %d lines, want a summary and one per host: %q", len(got), got)
	}

	if !strings.Contains(got[0], "2 running") || !strings.Contains(got[0], "1 suspended") {
		t.Errorf("the summary %q does not count each state", got[0])
	}

	if !strings.Contains(got[1], "a-host") || !strings.Contains(got[1], "2 compute(s) charged, 6 vCPU, 12GiB") ||
		!strings.Contains(got[1], "1 golden build") {
		t.Errorf("a-host's line %q does not say what it is charged", got[1])
	}

	if !strings.Contains(got[2], "b-host") || !strings.Contains(got[2], "1 compute(s) charged, 2 vCPU, 4GiB") {
		t.Errorf("b-host's line %q does not say what it is charged", got[2])
	}
}
