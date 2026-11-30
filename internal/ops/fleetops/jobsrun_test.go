package fleetops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/jobrecord"
)

// bufferedEnv is an env whose output a test reads.
func bufferedEnv() (cli.Env, *bytes.Buffer) {
	var out, errs bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: &errs, Stdin: strings.NewReader(""), Getenv: os.Getenv}, &out
}

// A RUN RESOLVES TO EVERY JOB OF IT THE LEDGER RECORDED, and each prints in
// full under a line naming it, oldest first; a lease whose runner GitHub gave
// another run's job is that run's, and is left out.
func TestJobsShowRunPrintsEveryJobOfTheRun(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)

	first := seedJob(t, stateDir, jobSeed{requestID: 77})
	second := seedJob(t, stateDir, jobSeed{requestID: 78})
	elsewhere := seedJob(t, stateDir, jobSeed{requestID: 79,
		job: &alloc.HistoryJob{JobID: "other-run-job", RunID: 9999}})

	env, out := bufferedEnv()
	if err := Jobs(t.Context(), env, []string{"show", "--config", cfg, "--run", "4242"}); err != nil {
		t.Fatalf("billet jobs show --run: %v", err)
	}

	text := out.String()
	for _, want := range []string{
		"== run 4242, job 1 of 2: lease " + first + " ==",
		"== run 4242, job 2 of 2: lease " + second + " ==",
		"lease      " + first, "lease      " + second,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the run's report does not say %q:\n%s", want, text)
		}
	}
	if strings.Index(text, first) > strings.Index(text, second) {
		t.Errorf("the run's jobs are not oldest first:\n%s", text)
	}
	if strings.Contains(text, elsewhere) {
		t.Errorf("a lease whose job started in another run is printed under run 4242:\n%s", text)
	}
	// A RUN'S JOBS ARE SHOWN WITHOUT STEPS, asking GitHub nothing per job.
	if strings.Count(text, "steps      not read for a run's jobs") != 2 {
		t.Errorf("a run's jobs do not each say their steps were not read:\n%s", text)
	}

	// THE LEASE WHOSE RUNNER GITHUB GAVE ANOTHER RUN'S JOB IS THAT RUN'S, and
	// its report names that run, with the one its lease was assigned.
	env, out = bufferedEnv()
	if err := Jobs(t.Context(), env, []string{"show", "--config", cfg, "--run", "9999"}); err != nil {
		t.Fatalf("billet jobs show --run 9999: %v", err)
	}
	if want := "run 9999, its lease assigned run 4242"; !strings.Contains(out.String(), want) ||
		!strings.Contains(out.String(), "lease      "+elsewhere) {
		t.Errorf("run 9999's report does not show lease %s saying %q:\n%s", elsewhere, want, out)
	}

	// --json IS ONE ARRAY of the same records.
	env, out = bufferedEnv()
	if err := Jobs(t.Context(), env, []string{"show", "--config", cfg, "--json", "--run", "4242"}); err != nil {
		t.Fatalf("billet jobs show --json --run: %v", err)
	}

	var records []jobJSON
	if err := json.Unmarshal(out.Bytes(), &records); err != nil {
		t.Fatalf("the run's --json is not an array of job records: %v\n%s", err, out)
	}
	if len(records) != 2 || records[0].Lease != first || records[1].Lease != second {
		t.Fatalf("the run's --json holds %+v, want %s then %s", records, first, second)
	}
	if records[0].LaunchedAt != "" || records[0].BoughtAt == "" {
		t.Errorf("the record's phases are launched %q and bought %q; the seeded job was bought and "+
			"never launched", records[0].LaunchedAt, records[0].BoughtAt)
	}
}

// THE JSON RECORD CARRIES EVERY PART OF A JOB'S LIFE THE LEDGER HOLDS, each
// under its own key: a record with a distinct value in every field reads back
// field for field, so no field is dropped or carried under another's name.
func TestTheJobsJSONRecordCarriesItsWholeLife(t *testing.T) {
	rec := alloc.JobRecord{
		LeaseID: "6f1c2a9e0b7d4c3e8a5f9d2b1c0e7a64", RunID: 600, GitHubRunID: 700,
		LaunchedAt: "t-launched", RegisteredAt: "t-registered", CustodyAt: "t-custody",
		TeardownAt: "t-teardown", QuarantinedAt: "t-quarantined", RunnerID: 91,
		LaunchIncarnation: "process-launch", HolderIncarnation: "process-held",
		FailureReason: "the reason", Disruption: "reclaimed", DisruptedAt: "t-disrupted",
		Caches: alloc.CacheObservation{ImageCache: "warm", CacheGeneration: "g7", ActionsCache: "served",
			BuildCaches: alloc.BuildCaches{Sticky: "cold", Git: "unused", Bazel: "disabled", Go: "unavailable"}},
	}

	var out bytes.Buffer
	if err := renderJobJSON(&out, rec, nil, nil, "", nil, jobrecord.Egress{}, jobrecord.Tests{}, nil); err != nil {
		t.Fatalf("renderJobJSON: %v", err)
	}
	var got jobJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode the record: %v\n%s", err, out.String())
	}

	want := jobJSON{
		Lease: rec.LeaseID, RunID: 600, GitHubRunID: 700, Tests: jobrecord.TestsJSON{Notice: jobrecord.GuestBanner},
		LaunchedAt: "t-launched", RegisteredAt: "t-registered", CustodyAt: "t-custody",
		TeardownAt: "t-teardown", QuarantinedAt: "t-quarantined", RunnerID: 91,
		LaunchIncarnation: "process-launch", HolderIncarnation: "process-held",
		FailureReason: "the reason", Disruption: "reclaimed", DisruptedAt: "t-disrupted",
		Cache: cacheJSON{Image: "warm", ImageGeneration: "g7", Actions: "served", Sticky: "cold",
			Git: "unused", Bazel: "disabled", Go: "unavailable"},
	}
	if got != want {
		t.Errorf("the record reads back as\n  %+v\nwant\n  %+v", got, want)
	}

	// AND UNDER THE KEYS A PROGRAM READS, decoded apart from the type that
	// wrote them, so a renamed tag cannot pass by renaming both directions.
	var keys map[string]any
	if err := json.Unmarshal(out.Bytes(), &keys); err != nil {
		t.Fatalf("decode the record's keys: %v", err)
	}
	for key, value := range map[string]any{
		"github_run_id": 700.0, "launched_at": "t-launched", "registered_at": "t-registered",
		"custody_at": "t-custody", "teardown_at": "t-teardown", "quarantined_at": "t-quarantined",
		"runner_id": 91.0, "launch_incarnation": "process-launch", "holder_incarnation": "process-held",
		"failure_reason": "the reason", "disruption": "reclaimed", "disrupted_at": "t-disrupted",
	} {
		if keys[key] != value {
			t.Errorf("the record's %q is %v, want %v", key, keys[key], value)
		}
	}
	cache, ok := keys["cache"].(map[string]any)
	if !ok {
		t.Fatalf("the record's cache is %T, want an object", keys["cache"])
	}
	for key, value := range map[string]string{"image": "warm", "image_generation": "g7", "actions": "served",
		"sticky": "cold", "git": "unused", "bazel": "disabled", "go": "unavailable"} {
		if cache[key] != value {
			t.Errorf("the record's cache %q is %v, want %q", key, cache[key], value)
		}
	}
}

// --run IS REFUSED WHERE IT CANNOT MEAN ONE THING: beside a lease, with --html,
// which is one lease's page, and as a run id no run has; and a run the ledger
// holds no job of says so rather than printing nothing.
func TestJobsShowRunRefusesWhatItCannotAnswer(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)
	lease := seedJob(t, stateDir, jobSeed{requestID: 77})

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"beside a lease":   {[]string{"--run", "4242", lease}, "give it or a lease, not both"},
		"with --html":      {[]string{"--run", "4242", "--html"}, "--html prints one lease's page"},
		"a zero run":       {[]string{"--run", "0"}, "positive id of a GitHub workflow run"},
		"a run of nothing": {[]string{"--run", "31337"}, "no job of run 31337 is recorded"},
	} {
		t.Run(name, func(t *testing.T) {
			env, out := bufferedEnv()
			err := Jobs(t.Context(), env, append([]string{"show", "--config", cfg}, tc.args...))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("billet jobs show %v: %v, want an error saying %q", tc.args, err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("a refused show printed:\n%s", out)
			}
		})
	}
}

// A JOB'S LIFE IS WORDED FROM WHAT THE LEDGER RECORDED, and what it did not
// record is said in those words: a phase with no time is left out rather than
// shown as never entered, a process nobody recorded is "not recorded", and a
// replacement is named only when both processes are known.
func TestTheJobsLifeIsWordedFromWhatWasRecorded(t *testing.T) {
	var lines []string
	line := func(label, format string, args ...any) {
		lines = append(lines, strings.TrimRight(label+"|"+fmt.Sprintf(format, args...), " "))
	}

	renderLifecycle(line, alloc.JobRecord{
		LeaseID:  "6f1c2a9e0b7d4c3e8a5f9d2b1c0e7a64",
		BoughtAt: "2026-10-20T12:00:00.000000000Z", AssignedAt: "2026-10-20T12:00:01.500000000Z",
		LaunchedAt: "2026-10-20T12:00:02.000000000Z", RegisteredAt: "2026-10-20T12:00:04.000000000Z",
		StartedAt: "2026-10-20T12:00:09.000000000Z", TeardownAt: "2026-10-20T12:03:09.000000000Z",
		FinishedAt: "2026-10-20T12:03:10.000000000Z", RunnerID: 91,
		LaunchIncarnation: "3333333333333333aaaa", HolderIncarnation: "5555555555555555bbbb",
		FailureReason: "spot\ninterruption", Disruption: "spot-interruption",
		DisruptedAt: "2026-10-20T12:03:00.000000000Z",
		Caches: alloc.CacheObservation{ImageCache: alloc.ImageCacheWarm, CacheGeneration: "g7",
			ActionsCache: "from-a-newer-binary"},
	})

	want := []string{
		"phases|bought      2026-10-20T12:00:00.000000000Z",
		"|assigned    2026-10-20T12:00:01.500000000Z  +1.5s",
		"|launched    2026-10-20T12:00:02.000000000Z  +500ms",
		"|registered  2026-10-20T12:00:04.000000000Z  +2s",
		"|started     2026-10-20T12:00:09.000000000Z  +5s",
		"|teardown    2026-10-20T12:03:09.000000000Z  +3m0s",
		"|finished    2026-10-20T12:03:10.000000000Z  +1s",
		"runner|GitHub runner 91, instance billet-6f1c2a9e0b7d4c3e8a5f9d2b1c0e7a64",
		"held by|launched by process 333333333333, held at the end by process 555555555555, which replaced it",
		`failure|reason "spot\ninterruption"; disrupted by billet: "spot-interruption" at 2026-10-20T12:03:00.000000000Z`,
		`caches|image warm (generation "g7"), actions "from-a-newer-binary", sticky not observed, git not observed, ` +
			"bazel not observed, go not observed, npm not observed",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("the job's life reads\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	// A ROW FROM BEFORE ANY OF IT WAS KEPT.
	lines = nil
	renderLifecycle(line, alloc.JobRecord{LeaseID: "6f1c2a9e0b7d4c3e8a5f9d2b1c0e7a64"})
	for _, want := range []string{"phases|none recorded", "held by|not recorded", "failure|none recorded"} {
		if !strings.Contains(strings.Join(lines, "\n"), want) {
			t.Errorf("an unrecorded job does not say %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}

	// A QUARANTINED LEASE'S HOLDER AFTER THE QUARANTINE IS NOT RECORDED, and the
	// report never says the process from before held it to the end.
	if got, want := describeProcesses("aaaa", "aaaa", true), "launched by process aaaa; last recorded "+
		"holding it, before its quarantine, process aaaa; the process that held it after its quarantine "+
		"is not recorded"; got != want {
		t.Errorf("a quarantined job's processes read %q, want %q", got, want)
	}

	for _, tc := range []struct{ launched, held, want string }{
		{"aaaa", "aaaa", "launched and held to the end by process aaaa"},
		{"aaaa", "", "launched by process aaaa; the process holding it at the end is not recorded"},
		{"", "bbbb", "held at the end by process bbbb; the process that launched it is not recorded"},
		// A NODE NAMES ITS OWN PROCESS, and a newline in the name would forge a line.
		{"a\nlease      forged", "", `launched by process "a\nlease      forged"; the process holding it at ` +
			"the end is not recorded"},
	} {
		if got := describeProcesses(tc.launched, tc.held, false); got != tc.want {
			t.Errorf("describeProcesses(%q, %q) = %q, want %q", tc.launched, tc.held, got, tc.want)
		}
	}
}
