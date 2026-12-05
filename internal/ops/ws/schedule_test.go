package ws

import (
	"bytes"
	"flag"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A TIME OF DAY IS READ AS A PERSON WRITES IT, as the wire's HH:MM; anything else is refused.
func TestATimeOfDayIsReadAsAPersonWritesIt(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"09:00": "09:00", "9:00": "09:00", "9:00AM": "09:00",
		"9:30 pm": "21:30", "12:00AM": "00:00", "12:30PM": "12:30", "23:30": "23:30"} {
		if got, err := parseClock(in); err != nil || got != want {
			t.Errorf("parseClock(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	for _, bad := range []string{"nine", "13:00PM", "0:00AM", "9", "9:xx"} {
		if got, err := parseClock(bad); err == nil {
			t.Errorf("parseClock(%q) = %q, want refused", bad, got)
		}
	}
}

// DAYS AND AN END ARE READ AS THE FLAGS NAME THEM.
func TestDaysAndAnEndAreReadAsTheFlagsNameThem(t *testing.T) {
	t.Parallel()

	for in, want := range map[string][]string{
		"weekdays":     {"monday", "tuesday", "wednesday", "thursday", "friday"},
		"weekends":     {"saturday", "sunday"},
		"mon, Wed,fri": {"monday", "wednesday", "friday"},
		"sunday":       {"sunday"},
	} {
		if got := parseDays(in); !slices.Equal(got, want) {
			t.Errorf("parseDays(%q) = %q; want %q", in, got, want)
		}
	}

	for in, want := range map[string]struct {
		end   string
		hours int
		ok    bool
	}{
		"destroy": {"destroy", 0, true}, "keep": {"keep", 0, true}, "keep:4h": {"keep_hours", 4, true},
		"keep:4": {ok: false}, "archive": {ok: false}, "keep:xh": {ok: false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		f := addScheduleFlags(fs)

		if err := fs.Parse([]string{"--after", in}); err != nil {
			t.Fatal(err)
		}

		end, hours, err := f.end()
		if (err == nil) != want.ok || (want.ok && (end != want.end || hours != want.hours)) {
			t.Errorf("--after %s = %q, %d, %v; want %q, %d, ok %t", in, end, hours, err, want.end, want.hours,
				want.ok)
		}
	}
}

// A SCHEDULE IS SHOWN AS THE EDITOR READS IT: its rule, its next run approximately, the
// timezone it is read in, the default mode's note, and each run's pull request and session.
func TestAScheduleIsShownAsTheEditorReadsIt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	s := apiwire.ScheduleResponse{ID: strings.Repeat("a", 32), Name: "nightly", Repository: "acme/test",
		Description: "Every 1 day on weekdays at 9:00 AM", NextRunAt: "2026-12-04T09:00:00Z",
		NextRunIn: "in 14 hours", Timezone: "UTC", Agent: "claude-code", PermissionMode: "default",
		TimeLimit: "1h0m0s", End: "keep_hours", KeepHours: 4, PermissionNote: "waits for approval",
		Prompt: "Fix it.\nThen open a PR."}

	runs := []apiwire.RunResponse{{Slot: "2026-12-03T09:00:00Z", State: "ended", Outcome: "finished",
		WorkspaceName: "nightly-20261203-0900", PRURL: "https://github.com/acme/test/pull/42",
		SessionTitle: "nightly-20261203-0900", SessionURL: "https://claude.ai/code"},
		{Slot: "2026-12-02T09:00:00Z", State: "ended", Outcome: "timed_out", WorkspaceName: "nightly-20261202-0900",
			Suspension: "done"},
		{Slot: "2026-12-01T09:00:00Z", State: "ended", Outcome: "timed_out", WorkspaceName: "nightly-20261201-0900",
			Suspension: "refused"},
		{Slot: "2026-11-30T09:00:00Z", State: "ended", Outcome: "failed", WorkspaceName: "nightly-20261130-0900",
			Suspension: "requested"}}

	if err := printSchedule(&out, &s, runs); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"Every 1 day on weekdays at 9:00 AM", "Approximately in 14 hours",
		"deployment's timezone (UTC)", "keep 4h, then remove", "note:        waits for approval",
		"Then open a PR.", "https://github.com/acme/test/pull/42",
		`"nightly-20261203-0900" at https://claude.ai/code`,
		// THE WORKSPACES ITS RUNS SUSPENDED ARE LISTED, each counted against the cap.
		"stopped:     nightly-20261202-0900 (no longer running their runs' agents",
		"nightly-20261202-0900 (no longer running the run's agent; if suspended, counts against your cap)",
		"nightly-20261130-0900 (suspend asked)",
		"nightly-20261201-0900 (not suspended yet: it cannot be suspended now)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the schedule is shown without %q:\n%s", want, out.String())
		}
	}

	if strings.Contains(out.String(), "stopped:     nightly-20261203") ||
		strings.Contains(out.String(), "stopped:     nightly-20261202-0900, nightly-") {
		t.Errorf("a workspace its run did not suspend is listed as suspended:\n%s", out.String())
	}
}

// A RUN WHOSE AGENT WAS STARTED AGAIN SAYS SO IN ITS ROW (#1464, #1462): its supervisor's restarts
// and its owner's starts, each counted, and nothing for a run whose agent ran straight through.
func TestARunsRowSaysItsAgentWasStartedAgain(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		restarts, ownerStarts int
		says                  string
	}{
		{says: "finished\t"},
		{restarts: 1, says: "finished [its agent restarted once after a crash]"},
		{restarts: 3, ownerStarts: 1,
			says: "finished [its agent restarted 3 times after crashes; started again once by its owner]"},
		{ownerStarts: 2, says: "finished [started again 2 times by its owner]"},
	} {
		var out strings.Builder

		if err := printRuns(&out, []apiwire.RunResponse{{Slot: "2026-12-03T09:00:00Z", State: "ended",
			Outcome: "finished", AgentRestarts: c.restarts, AgentOwnerStarts: c.ownerStarts}}); err != nil {
			t.Fatal(err)
		}

		row := strings.Join(strings.Fields(strings.SplitN(out.String(), "\n", 3)[1]), " ")
		want := strings.Join(strings.Fields(strings.ReplaceAll(c.says, "\t", " ")), " ")

		if !strings.Contains(row, want) || c.restarts == 0 && c.ownerStarts == 0 && strings.Contains(row, "[") {
			t.Errorf("%d restarts and %d owner's starts print %q, want it to say %q", c.restarts, c.ownerStarts,
				row, want)
		}
	}
}
