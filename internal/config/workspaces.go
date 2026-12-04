package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// WorkspacesConfig is `server.workspaces` (ADR-017): whether this control plane
// runs workspaces and goldens, and the bounds it holds them to. Absent, it runs
// neither, and every request for one is refused.
type WorkspacesConfig struct {
	// IdleWarning is how long a running workspace may go unused before its owner is
	// warned and a suspension recommended, a Go duration of at least a minute;
	// absent, 4h. A warning never stops a workspace: only an explicit request does.
	IdleWarning string `yaml:"idle_warning,omitempty"`
	// MaxPerOwner bounds one owner's open workspaces in one organisation; zero is no
	// bound.
	MaxPerOwner int `yaml:"max_per_owner,omitempty"`
	// GoldenImages are the images a golden may boot. A build of any other is
	// refused, and an empty list refuses every build.
	GoldenImages []string `yaml:"golden_images,omitempty"`
	// MaxVCPU and MaxMemory bound one golden's shape, and so every workspace
	// restored from it, which runs at exactly that shape.
	MaxVCPU   int      `yaml:"max_vcpu,omitempty"`
	MaxMemory ByteSize `yaml:"max_memory,omitempty"`
	// Network is every workspace's egress list and preview ports when its request
	// names none, and the most a request may name (WorkspaceNetwork). Required.
	Network *WorkspaceNetwork `yaml:"network"`
	// Homes is where each workspace's owner's credential home lives (#513): set, every
	// workspace start carries its owner's home, and a workspace is placed only on a node
	// that serves that backend. Absent, no workspace is given a home. See homes.go.
	Homes *HomesConfig `yaml:"homes,omitempty"`
	// Schedules is the calendar scheduled workspaces fire on and what one owner's
	// schedules may hold (#1321); absent, its defaults. See workspaceschedules.go.
	Schedules *WorkspaceSchedulesConfig `yaml:"schedules,omitempty"`
}

// DefaultWorkspaceIdleWarning is how long a workspace goes unused before its owner
// is warned, when server.workspaces says nothing.
const DefaultWorkspaceIdleWarning = 4 * time.Hour

// IdleWarningDuration is the idle warning in force: the configured one, or the
// default. Validation has refused a value that does not parse.
func (w *WorkspacesConfig) IdleWarningDuration() time.Duration {
	if w == nil || w.IdleWarning == "" {
		return DefaultWorkspaceIdleWarning
	}

	d, err := time.ParseDuration(w.IdleWarning)
	if err != nil {
		return DefaultWorkspaceIdleWarning
	}

	return d
}

// AllowsGoldenImage reports whether a golden may boot image.
func (w *WorkspacesConfig) AllowsGoldenImage(image string) bool {
	if w == nil {
		return false
	}

	for _, allowed := range w.GoldenImages {
		if allowed == image {
			return true
		}
	}

	return false
}

// FitsGoldenShape reports why a golden of this shape is refused, or nil.
func (w *WorkspacesConfig) FitsGoldenShape(vcpu int, memory ByteSize) error {
	if w == nil {
		return fmt.Errorf("server.workspaces is not configured, so this control plane builds no golden")
	}

	switch {
	case vcpu <= 0 || memory <= 0:
		return fmt.Errorf("a golden's vcpu and memory must both be positive, got %d and %s", vcpu, memory)
	case w.MaxVCPU > 0 && vcpu > w.MaxVCPU:
		return fmt.Errorf("a golden of %d vCPU is more than server.workspaces.max_vcpu (%d)", vcpu, w.MaxVCPU)
	case w.MaxMemory > 0 && memory > w.MaxMemory:
		return fmt.Errorf("a golden of %s is more than server.workspaces.max_memory (%s)", memory, w.MaxMemory)
	}

	return nil
}

// validateWorkspaces checks `server.workspaces`.
func (c *Config) validateWorkspaces() []error {
	if c.Server == nil || c.Server.Workspaces == nil {
		return nil
	}

	w := c.Server.Workspaces

	var errs []error

	// A WORKSPACE'S EGRESS IS ALWAYS A LIST (ADR-017), so a control plane that runs
	// workspaces names the one they get, and the most any may ask for.
	switch {
	case w.Network == nil || w.Network.Egress == nil:
		errs = append(errs, errors.New("server.workspaces.network.egress is required: a workspace's egress is "+
			"always an allowlist, and this one is every workspace's unless its request names a narrower one; "+
			"write `allow: []` for only GitHub's runner endpoints"))
	default:
		level, packages := w.Network.EgressShape()
		errs = append(errs, CheckWorkspaceEgress("server.workspaces.network", level, packages,
			w.Network.Egress.Allow, w.Network.PreviewPorts)...)
		errs = append(errs, CheckEgressDeny("server.workspaces.network", w.Network.Deny)...)
		errs = append(errs, CheckOmitAgentHosts("server.workspaces.network", w.Network.OmitAgentHosts)...)
	}

	if w.IdleWarning != "" {
		d, err := time.ParseDuration(w.IdleWarning)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.workspaces.idle_warning %q is not a Go duration such as 4h", w.IdleWarning))
		case d < time.Minute:
			errs = append(errs, fmt.Errorf("server.workspaces.idle_warning %s is under a minute; a warning that "+
				"often says nothing about a workspace anyone left", d))
		}
	}

	if w.MaxPerOwner < 0 {
		errs = append(errs, fmt.Errorf("server.workspaces.max_per_owner must not be negative, got %d; zero is no bound",
			w.MaxPerOwner))
	}

	if w.MaxVCPU < 0 {
		errs = append(errs, fmt.Errorf("server.workspaces.max_vcpu must not be negative, got %d", w.MaxVCPU))
	}

	if w.MaxMemory < 0 {
		errs = append(errs, fmt.Errorf("server.workspaces.max_memory must not be negative, got %s", w.MaxMemory))
	}

	seen := make(map[string]bool, len(w.GoldenImages))

	for i, image := range w.GoldenImages {
		where := fmt.Sprintf("server.workspaces.golden_images[%d]", i)

		switch {
		case strings.TrimSpace(image) == "":
			errs = append(errs, fmt.Errorf("%s is empty", where))
		case strings.TrimSpace(image) != image:
			// AN IDENTITY IS REFUSED, NEVER NORMALISED: a padded image names nothing a
			// build could boot, and trimming it would allow what nobody wrote.
			errs = append(errs, fmt.Errorf("%s %q has surrounding whitespace", where, image))
		case seen[image]:
			errs = append(errs, fmt.Errorf("%s %q is listed twice", where, image))
		}

		seen[image] = true
	}

	return append(errs, validateWorkspaceSchedules(w.Schedules)...)
}
