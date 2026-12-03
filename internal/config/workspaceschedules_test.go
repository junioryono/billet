package config

import (
	"strings"
	"testing"
	"time"
)

// A SCHEDULES BLOCK IS READ FROM billet.yaml, AND ITS REFUSAL STOPS THE LOAD (#1321): the
// block reaches the configuration under its key, and a bad value refuses the whole file.
func TestASchedulesBlockLoadsFromTheFile(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"schedules:\n  timezone: Europe/London\n"+
		"  runs_per_day: 5\n  grace: 30m\n")))
	if err != nil {
		t.Fatalf("a good schedules block was refused: %v", err)
	}

	if got := cfg.Server.Workspaces.ScheduleSettings(); got.Timezone != "Europe/London" || got.RunsPerDay != 5 ||
		got.Grace != 30*time.Minute {
		t.Errorf("the block loaded as %+v", got)
	}

	if _, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"schedules:\n  grace: 30s\n"))); err == nil ||
		!strings.Contains(err.Error(), "schedules.grace") {
		t.Errorf("a file whose schedules' grace is 30s loaded (%v), want it refused naming the key", err)
	}
}

// SCHEDULES' SETTINGS ARE THEIR DEFAULTS UNLESS CONFIGURED, AND A VALUE THAT IS NOT ONE IS
// REFUSED, naming its key (#1321).
func TestScheduleSettingsAreTheirDefaultsUnlessConfigured(t *testing.T) {
	t.Parallel()

	want := ScheduleSettings{Timezone: "UTC", MaxPerOwner: 10, ConcurrentRuns: 2, RunsPerDay: 24,
		Grace: 15 * time.Minute}

	for name, w := range map[string]*WorkspacesConfig{"no workspaces": nil, "no schedules": {},
		"an empty block": {Schedules: &WorkspaceSchedulesConfig{}}} {
		if got := w.ScheduleSettings(); got != want {
			t.Errorf("%s: %+v, want the defaults %+v", name, got, want)
		}
	}

	set := (&WorkspacesConfig{Schedules: &WorkspaceSchedulesConfig{Timezone: "Europe/London", MaxPerOwner: 3,
		ConcurrentRuns: 1, RunsPerDay: 5, Grace: "30m"}}).ScheduleSettings()
	if set != (ScheduleSettings{Timezone: "Europe/London", MaxPerOwner: 3, ConcurrentRuns: 1, RunsPerDay: 5,
		Grace: 30 * time.Minute}) {
		t.Errorf("configured settings read as %+v", set)
	}

	for name, c := range map[string]struct {
		s    WorkspaceSchedulesConfig
		want string
	}{
		"a timezone that is none": {WorkspaceSchedulesConfig{Timezone: "Mars/Olympus"}, "schedules.timezone"},
		"negative runs":           {WorkspaceSchedulesConfig{RunsPerDay: -1}, "schedules.runs_per_day"},
		"a grace that is no time": {WorkspaceSchedulesConfig{Grace: "soon"}, "schedules.grace"},
		"a grace of seconds":      {WorkspaceSchedulesConfig{Grace: "30s"}, "schedules.grace"},
		"a grace of a day":        {WorkspaceSchedulesConfig{Grace: "24h"}, "schedules.grace"},
	} {
		errs := validateWorkspaceSchedules(&c.s)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), c.want) {
			t.Errorf("%s: %v, want one refusal naming %s", name, errs, c.want)
		}
	}

	if errs := validateWorkspaceSchedules(&WorkspaceSchedulesConfig{Timezone: "America/New_York", Grace: "1h"}); len(errs) != 0 {
		t.Errorf("a good block was refused: %v", errs)
	}
}
