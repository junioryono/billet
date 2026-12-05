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
	open, err := a.OpenWorkspaces(ctx)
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

// printOwnAddresses says whether each host that runs workspaces or browser sessions or builds
// goldens refuses its own public address (#1437, #1511), as its newest registration said: never
// the address, which no node sends. Under require_own_address it names every host that is placed
// none of them, and why; with nothing required it names each host still learning one, which is
// placed no workspace and no session.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printOwnAddresses(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	hosts, err := a.WorkspaceHostOwnAddresses(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "own addr  unavailable: %v\n", err)

		return
	}

	required := cfg != nil && cfg.Server != nil && cfg.Server.Workspaces != nil &&
		cfg.Server.Workspaces.Network != nil && cfg.Server.Workspaces.Network.RequireOwnAddress

	for _, line := range ownAddressLines(hosts, required) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// ownAddressLines renders what each host of workspaces, browser sessions or golden builds said
// of its own address: nothing when no host refuses one, none is required and none is still
// learning one; and with nothing required, of the hosts that do not refuse it, only those still
// learning, which alone are placed less for it.
func ownAddressLines(hosts map[string]string, required bool) []string {
	refusing, learning := 0, false

	names := make([]string, 0, len(hosts))
	for n, said := range hosts {
		names = append(names, n)

		switch said {
		case alloc.OwnAddressYes:
			refusing++
		case alloc.OwnAddressCouldNotTell:
			learning = true
		}
	}

	// A HOST STILL LEARNING ONE IS ALWAYS NAMED: it is placed no workspace and no session, whatever
	// is required (#1511).
	if refusing == 0 && !required && !learning {
		return nil
	}

	sort.Strings(names)

	head := fmt.Sprintf("own addr  %d of %d host(s) of workspaces, browser sessions or golden builds refuse their "+
		"own public address", refusing, len(hosts))
	if required {
		head += "; require_own_address places none of them on any other"
	}

	lines := []string{head}

	for _, n := range names {
		var why string

		switch hosts[n] {
		case alloc.OwnAddressYes:
			continue
		case alloc.OwnAddressCouldNotTell:
		default:
			if !required {
				continue
			}
		}

		switch hosts[n] {
		case alloc.OwnAddressNo:
			why = "learns none (no node.egress.own_address)"
		case alloc.OwnAddressCouldNotTell:
			why = "learns one and has learned none yet; placed no workspace or browser session until it does"
		default:
			why = "too old to say"
		}

		lines = append(lines, fmt.Sprintf("          %-24s %s", n, why))
	}

	return lines
}
