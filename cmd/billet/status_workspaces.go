package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// printWorkspaces says what workspaces hold (ADR-017): how many are open in each
// state, and the compute each host is charged for them, which only an explicit
// request ends and which a drain therefore waits on.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printWorkspaces(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	open, err := a.Workspaces(ctx, false, 4096)
	if err != nil {
		fmt.Fprintf(env.Stdout, "workspace unavailable: %v\n", err)

		return
	}

	computes, err := a.OpenWorkspaceComputes(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "workspace unavailable: %v\n", err)

		return
	}

	for _, line := range workspaceStatusLines(open, computes) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// workspaceStatusLines renders what workspaces hold, nothing when they hold
// nothing.
func workspaceStatusLines(open []workspace.Workspace, computes []workspace.Compute) []string {
	if len(open) == 0 && len(computes) == 0 {
		return nil
	}

	byState := map[workspace.State]int{}
	for i := range open {
		byState[open[i].State]++
	}

	states := make([]string, 0, len(byState))
	for s, n := range byState {
		states = append(states, fmt.Sprintf("%d %s", n, s))
	}

	sort.Strings(states)

	summary := "none open"
	if len(states) > 0 {
		summary = strings.Join(states, ", ")
	}

	lines := []string{fmt.Sprintf("workspace %s; only an explicit request suspends or destroys one, and a drain "+
		"waits on what they hold", summary)}

	type held struct {
		count  int
		vcpu   int
		memory config.ByteSize
		build  int
	}

	byNode := map[string]*held{}

	for i := range computes {
		c := &computes[i]

		h := byNode[c.Node]
		if h == nil {
			h = &held{}
			byNode[c.Node] = h
		}

		h.count++
		h.vcpu += c.VCPU
		h.memory += c.Memory

		if c.Kind == workspace.KindGoldenBuild {
			h.build++
		}
	}

	nodes := make([]string, 0, len(byNode))
	for n := range byNode {
		nodes = append(nodes, n)
	}

	sort.Strings(nodes)

	for _, n := range nodes {
		h := byNode[n]

		line := fmt.Sprintf("          %-24s %d compute(s) charged, %d vCPU, %s", n, h.count, h.vcpu, h.memory)
		if h.build > 0 {
			line += fmt.Sprintf(" (%d golden build(s))", h.build)
		}

		lines = append(lines, line)
	}

	return lines
}
