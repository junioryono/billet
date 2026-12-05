//go:build linux

package e2e

import (
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/workspacectl"
)

// The stack's options only the real tests use, which run on Linux alone: here, so no other
// platform's build holds an option nothing calls.

// withWorkspaceOptions gives the workspace controller opts after every other, so each
// replaces what the configuration built.
func withWorkspaceOptions(opts ...workspacectl.Option) stackOpt {
	return func(c *stackConfig) { c.workspaceOpts = append(c.workspaceOpts, opts...) }
}

// withScheduleSteering steers the stack's schedule controller with opts.
func withScheduleSteering(opts ...schedulectl.Option) stackOpt {
	return func(c *stackConfig) { c.schedules = append(c.schedules, opts...) }
}
