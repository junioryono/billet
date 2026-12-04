package config

import (
	"fmt"
	"time"
)

// WorkspaceSchedulesConfig is `server.workspaces.schedules` (#1321): the calendar scheduled
// workspaces fire on and what one owner's schedules may hold. Absent, every default holds.
type WorkspaceSchedulesConfig struct {
	// Timezone is the IANA zone every schedule's days and times are read in; absent, UTC.
	Timezone string `yaml:"timezone,omitempty"`
	// MaxPerOwner bounds an owner's schedules; absent, 10.
	MaxPerOwner int `yaml:"max_per_owner,omitempty"`
	// ConcurrentRuns bounds an owner's scheduled runs open at once; absent, 2.
	ConcurrentRuns int `yaml:"concurrent_runs,omitempty"`
	// RunsPerDay bounds the runs an owner's schedules start in any day; absent, 24.
	RunsPerDay int `yaml:"runs_per_day,omitempty"`
	// Grace is how long after its slot a run may still be fired, a Go duration of a minute
	// to an hour; absent, 15m. A slot the control plane reaches later is recorded missed.
	Grace string `yaml:"grace,omitempty"`
}

// The defaults of server.workspaces.schedules.
const (
	DefaultScheduleTimezone       = "UTC"
	DefaultSchedulesPerOwner      = 10
	DefaultScheduleConcurrentRuns = 2
	DefaultScheduleRunsPerDay     = 24
	DefaultScheduleGrace          = 15 * time.Minute
)

// ScheduleSettings are server.workspaces.schedules with its defaults applied.
type ScheduleSettings struct {
	Timezone                                string
	MaxPerOwner, ConcurrentRuns, RunsPerDay int
	Grace                                   time.Duration
}

// ScheduleSettings is the schedules' settings in force: the configured ones, or the defaults.
// Validation has refused a value that does not parse.
func (w *WorkspacesConfig) ScheduleSettings() ScheduleSettings {
	out := ScheduleSettings{Timezone: DefaultScheduleTimezone, MaxPerOwner: DefaultSchedulesPerOwner,
		ConcurrentRuns: DefaultScheduleConcurrentRuns, RunsPerDay: DefaultScheduleRunsPerDay, Grace: DefaultScheduleGrace}

	if w == nil || w.Schedules == nil {
		return out
	}

	s := w.Schedules

	if s.Timezone != "" {
		out.Timezone = s.Timezone
	}

	for _, v := range []struct {
		got  int
		into *int
	}{{s.MaxPerOwner, &out.MaxPerOwner}, {s.ConcurrentRuns, &out.ConcurrentRuns}, {s.RunsPerDay, &out.RunsPerDay}} {
		if v.got > 0 {
			*v.into = v.got
		}
	}

	if d, err := time.ParseDuration(s.Grace); err == nil && s.Grace != "" {
		out.Grace = d
	}

	return out
}

// validateWorkspaceSchedules checks server.workspaces.schedules.
func validateWorkspaceSchedules(s *WorkspaceSchedulesConfig) []error {
	if s == nil {
		return nil
	}

	var errs []error

	if s.Timezone != "" {
		if _, err := time.LoadLocation(s.Timezone); err != nil {
			errs = append(errs, fmt.Errorf("server.workspaces.schedules.timezone %q is not an IANA timezone such as "+
				"Europe/London", s.Timezone))
		}
	}

	for _, v := range []struct {
		name string
		got  int
	}{{"max_per_owner", s.MaxPerOwner}, {"concurrent_runs", s.ConcurrentRuns}, {"runs_per_day", s.RunsPerDay}} {
		if v.got < 0 {
			errs = append(errs, fmt.Errorf("server.workspaces.schedules.%s must not be negative, got %d; absent is "+
				"its default", v.name, v.got))
		}
	}

	if s.Grace != "" {
		d, err := time.ParseDuration(s.Grace)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.workspaces.schedules.grace %q is not a Go duration such as 15m",
				s.Grace))
		case d < time.Minute || d > time.Hour:
			errs = append(errs, fmt.Errorf("server.workspaces.schedules.grace %s is outside a minute to an hour", d))
		}
	}

	return errs
}
