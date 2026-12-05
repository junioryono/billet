package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// agentStateUnitHead is where the build writes the agent's state service's unit.
const agentStateUnitHead = `"$rootfs/etc/systemd/system/billet-guest-agent-state.service" <<'UNIT'`

// THE CODING AGENT'S STATE SERVICE (#1324) SHIPS AS A UNIT OF ITS OWN, root's, restarted
// whenever it ends and enabled nowhere, which only a workspace's agent starts, once, before
// the coding agent's own start; and the image's gate passes it as the build writes it.
func TestTheAgentStateServiceShipsAsAUnitOnlyTheWorkspaceStarts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	_, rest, found := strings.Cut(script, agentStateUnitHead)
	if !found {
		t.Fatal("the image ships no billet-guest-agent-state.service")
	}

	unit, _, _ := strings.Cut(rest, "\nUNIT\n")

	for _, want := range []string{"Restart=always", "StartLimitIntervalSec=0",
		"ExecStart=/usr/libexec/billet/billet guest agent serve"} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Errorf("the state service's unit lacks %s:\n%s", want, unit)
		}
	}

	for _, refused := range []string{"User=", "[Install]", "DynamicUser", "PrivateMounts"} {
		if strings.Contains(unit, refused) {
			t.Errorf("the state service's unit says %s:\n%s", refused, unit)
		}
	}

	if strings.Contains(script, "enable billet-guest-agent-state") {
		t.Error("the image enables the state service, which only a workspace's agent starts")
	}

	if n := strings.Count(script, "systemctl start --no-block billet-guest-agent-state.service"); n != 1 {
		t.Errorf("the build starts the state service %d times, want once", n)
	}

	// IN A WORKSPACE'S BRANCH, BEFORE THE CODING AGENT'S OWN START, so its host is told no
	// agent started rather than nothing at all.
	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")
	started := strings.Index(workspace, "systemctl start --no-block billet-guest-agent-state.service")
	agent := strings.LastIndex(workspace, "start_agent")

	if started < 0 || agent < 0 || started >= agent {
		t.Errorf("the state service is started at %d of the workspace's branch, want before the agent's start (%d)",
			started, agent)
	}

	if got := runAgentStateGate(t, "\n"+unit+"\n", nil); got != "PASS" {
		t.Errorf("the image gate answers %q for the unit the build writes, want PASS", got)
	}
}

// builtUnit is the unit the guest image's build writes as name, as it writes it.
func builtUnit(t *testing.T, name string) string {
	t.Helper()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(raw), `"$rootfs/etc/systemd/system/`+name+`" <<'UNIT'`)
	if !found {
		t.Fatalf("the image ships no %s", name)
	}

	unit, _, _ := strings.Cut(rest, "\nUNIT\n")

	return unit + "\n"
}

// runAgentStateGate executes check-guest-image.sh's state-service block against an image
// root holding unit ("" for none) and, for each of links, an enabling link, and answers
// what it said. A link named "no-lib" removes usr/lib/systemd, so the search fails.
func runAgentStateGate(t *testing.T, unit string, links []string) string {
	t.Helper()

	return runUnitGate(t, "BILLET_GUEST_AGENT_STATE_GATE", "billet-guest-agent-state.service", unit, links, nil)
}

// runUnitGate executes check-guest-image.sh's block between marker's BEGIN and END against an
// image root holding unit ("" for none) as name, each of others by its name, and, for each of
// links, an enabling link, and answers what it said. A link named "no-lib" removes
// usr/lib/systemd, so the search fails.
func runUnitGate(t *testing.T, marker, name, unit string, links []string, others map[string]string) string {
	t.Helper()

	raw, err := os.ReadFile("check-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(raw), "# "+marker+"_BEGIN\n")
	block, _, ended := strings.Cut(rest, "# "+marker+"_END")

	if !found || !ended {
		t.Fatalf("check-guest-image.sh no longer marks %s's gate", name)
	}

	mnt := t.TempDir()
	system := filepath.Join(mnt, "etc", "systemd", "system")

	for _, d := range []string{system, filepath.Join(mnt, "usr", "lib", "systemd", "system")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// EACH OF OTHERS BY ITS PATH beneath the image's root where it names a directory (a drop-in's),
	// and in etc/systemd/system otherwise.
	for other, text := range others {
		path := filepath.Join(system, other)
		if strings.HasPrefix(other, "/") {
			path = filepath.Join(mnt, other)
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if unit != "" {
		if err := os.WriteFile(filepath.Join(system, name), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, link := range links {
		// AN ALIAS: a link of another name to the unit, whose own drop-ins systemd applies to it.
		if alias, ok := strings.CutPrefix(link, "alias:"); ok {
			if err := os.Symlink(name, filepath.Join(system, alias)); err != nil {
				t.Fatal(err)
			}

			continue
		}

		if link == "no-lib" {
			if err := os.RemoveAll(filepath.Join(mnt, "usr", "lib", "systemd")); err != nil {
				t.Fatal(err)
			}

			continue
		}

		dir := filepath.Join(system, link)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("../"+name, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	// THE READER EVERY AGENT UNIT'S GATE READS ITS UNITS WITH, defined before it as in the script.
	_, readerRest, readerFound := strings.Cut(string(raw), "# BILLET_GUEST_AGENT_UNIT_READER_BEGIN\n")
	reader, _, readerEnded := strings.Cut(readerRest, "# BILLET_GUEST_AGENT_UNIT_READER_END")

	if !readerFound || !readerEnded {
		t.Fatal("check-guest-image.sh no longer marks the agent units' reader")
	}

	script := "set -uo pipefail\npass() { echo PASS; }\nfail() { echo FAIL; }\nMNT=\"$1\"\n" + reader + block

	out, err := exec.CommandContext(t.Context(), "bash", "-c", script, "gate", mnt).Output()
	if err != nil {
		t.Fatalf("the gate's block failed to run: %v", err)
	}

	return strings.TrimSpace(string(out))
}

// THE IMAGE GATE REFUSES EVERY STATE UNIT THAT IS NOT THE ONE THE BUILD WRITES, every
// enabling link, and a search for one that failed: executed, not read.
func TestTheImageGateRefusesAnAgentStateServiceItCannotVouchFor(t *testing.T) {
	t.Parallel()

	good := builtUnit(t, "billet-guest-agent-state.service")

	for name, tc := range map[string]struct {
		unit   string
		links  []string
		others map[string]string
	}{
		"no unit":               {unit: ""},
		"another command":       {unit: strings.Replace(good, "agent serve", "agent start", 1)},
		"not always started":    {unit: strings.Replace(good, "Restart=always", "Restart=no", 1)},
		"an account of its own": {unit: good + "User=runner\n"},
		"installed":             {unit: good + "\n[Install]\nWantedBy=multi-user.target\n"},
		"wanted by a target":    {unit: good, links: []string{"multi-user.target.wants"}},
		"required by a target":  {unit: good, links: []string{"workspace.target.requires"}},
		"a search that failed":  {unit: good, links: []string{"no-lib"}},
		// #1463: READ AS SYSTEMD READS IT, and nothing beside it changes it.
		"a command before it": {unit: strings.Replace(good, "[Service]\n", "[Service]\nExecStartPre=/bin/true\n", 1)},
		"its command moved out of [Service]": {unit: strings.Replace(strings.Replace(good,
			"ExecStart=/usr/libexec/billet/billet guest agent serve\n", "", 1), "[Unit]\n",
			"[Unit]\nExecStart=/usr/libexec/billet/billet guest agent serve\n", 1)},
		// A LINE SYSTEMD JOINS TO THE NEXT: its description swallows the setting after it.
		"a continued line": {unit: strings.Replace(good, "\nStartLimitIntervalSec=0\n",
			" \\\nStartLimitIntervalSec=0\n", 1)},
		"a drop-in of its own": {unit: good, others: map[string]string{
			"billet-guest-agent-state.service.d/user.conf": "[Service]\nUser=runner\n"}},
		"a drop-in by its prefix": {unit: good, others: map[string]string{
			"/usr/lib/systemd/system/billet-guest-.service.d/user.conf": "[Service]\nUser=runner\n"}},
		"every service's drop-in": {unit: good, others: map[string]string{
			"service.d/user.conf": "[Service]\nUser=runner\n"}},
		// A CR ENDS A LINE FOR SYSTEMD, which then reads what follows it in a comment as a setting.
		"a CR in a comment": {unit: strings.Replace(good, "[Service]\n",
			"[Service]\n# a note\rExecStartPre=/bin/true\n", 1)},
		"a section left open": {unit: good + "[Install\n"},
		"a control drop-in": {unit: good, others: map[string]string{
			"/etc/systemd/system.control/billet-guest-agent-state.service.d/user.conf": "[Service]\nUser=runner\n"}},
		"an alias": {unit: good, links: []string{"alias:billet-guest-agent-shadow.service"}},
		"a unit that shadows it": {unit: good, others: map[string]string{
			"/run/systemd/transient/billet-guest-agent-state.service": "[Service]\nExecStart=/bin/true\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := runUnitGate(t, "BILLET_GUEST_AGENT_STATE_GATE", "billet-guest-agent-state.service", tc.unit,
				tc.links, tc.others); got != "FAIL" {
				t.Errorf("the image gate answers %q, want FAIL", got)
			}
		})
	}

	if got := runAgentStateGate(t, good, nil); got != "PASS" {
		t.Errorf("the image gate answers %q for a good unit, want PASS", got)
	}
}

// THE STATE SERVICE STARTS IN EVERY WORKSPACE WHOSE GUEST CARRIES BILLET, and a service
// that does not start leaves the branch to go on to the agent's start. Executed against a
// systemctl that records what it was asked.
func TestTheWorkspaceStartsItsAgentStateServiceAndGoesOn(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_AGENT_STATE_START")

	if strings.Contains(block, "fetch") {
		t.Fatal("the state service's start reads the metadata, so a host could keep it from starting")
	}

	for _, tc := range []struct {
		name             string
		noBillet         bool
		startFails       bool
		stuck            bool
		attemptStuck     bool
		supervisionStuck bool
		empty            bool
		unlisted         bool
		started          bool
	}{
		{name: "a guest with billet", started: true},
		{name: "no billet in the guest", noBillet: true},
		{name: "a service that does not start", startFails: true, started: true},
		{name: "an earlier record that cannot be removed", stuck: true},
		{name: "an earlier attempt that cannot be removed", attemptStuck: true},
		{name: "an earlier supervision that cannot be removed", supervisionStuck: true},
		{name: "a directory that cannot be listed", unlisted: true},
		{name: "nothing earlier at all", empty: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// A SNAPSHOT'S ATTEMPT AND ITS RECORD, A RECORD OF BEFORE ATTEMPTS, AND A LINK TO A
			// FILE THAT MUST SURVIVE: rm removes the name it is given, never what a link names.
			agentDir := filepath.Join(dir, "agent")
			record := filepath.Join(agentDir, "state.json")
			attempt := filepath.Join(dir, "agent-attempt")
			supervision := filepath.Join(dir, "agent-supervision")
			restart := filepath.Join(dir, "agent-restart")
			lineage := filepath.Join(dir, "agent-lineage")
			ownerStart := filepath.Join(dir, "agent-owner-start")
			finished := filepath.Join(dir, "agent-finished")
			scoped := filepath.Join(agentDir, "state."+strings.Repeat("ab", 16)+".json")
			exited := filepath.Join(agentDir, "exit."+strings.Repeat("ab", 16)+".json")
			kept := filepath.Join(dir, "kept.json")

			// FILES OF THE ACCOUNT'S THAT ARE NO RECORD, which survive every case.
			stray := filepath.Join(agentDir, "state.backup.json")
			strayExit := filepath.Join(agentDir, "exit.backup.json")

			if err := os.MkdirAll(agentDir, 0o755); err != nil {
				t.Fatal(err)
			}

			if !tc.empty {
				for _, f := range []string{kept, attempt, supervision, restart, lineage, ownerStart, finished, scoped,
					exited, stray, strayExit} {
					if err := os.WriteFile(f, []byte(`{"state":"finished"}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			switch {
			case tc.unlisted:
				// A DIRECTORY ITS READER CANNOT LIST, whose glob would say nothing is there.
				if os.Geteuid() == 0 {
					t.Skip("root lists any directory")
				}

				if err := os.Chmod(agentDir, 0o300); err != nil {
					t.Fatal(err)
				}

				// LISTABLE AGAIN, so the test's own directory can be removed.
				t.Cleanup(func() {
					if err := os.Chmod(agentDir, 0o755); err != nil {
						t.Error(err)
					}
				})
			case tc.empty:
			case tc.stuck:
				// A NON-EMPTY DIRECTORY IN THE RECORD'S PLACE, which nothing here can remove.
				if err := os.MkdirAll(filepath.Join(record, "x"), 0o755); err != nil {
					t.Fatal(err)
				}
			case tc.attemptStuck:
				// AND ONE IN THE ATTEMPT'S, which rm -f cannot remove either.
				if err := os.Remove(attempt); err != nil {
					t.Fatal(err)
				}

				if err := os.MkdirAll(filepath.Join(attempt, "x"), 0o755); err != nil {
					t.Fatal(err)
				}
			case tc.supervisionStuck:
				// AND ONE IN THE SUPERVISOR'S RECORD'S, which would answer a fork's agent as its
				// source's restarting or exited.
				if err := os.Remove(supervision); err != nil {
					t.Fatal(err)
				}

				if err := os.MkdirAll(filepath.Join(supervision, "x"), 0o755); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Symlink(kept, record); err != nil {
					t.Fatal(err)
				}
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
systemctl() {
	echo "systemctl $*" >>"$CALLS"
	return "$START"
}
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "GUEST_BILLET="+billet, "BILLET_AGENT_DIR="+agentDir,
				"BILLET_AGENT_ATTEMPT_FILE="+attempt, "BILLET_AGENT_SUPERVISION_FILE="+supervision,
				"BILLET_AGENT_RESTART_FILE="+restart, "BILLET_AGENT_LINEAGE_FILE="+lineage,
				"BILLET_AGENT_OWNER_START_FILE="+ownerStart, "BILLET_AGENT_FINISHED_FILE="+finished,
				"START="+map[bool]string{false: "0", true: "1"}[tc.startFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			if !tc.empty {
				if _, err := os.Stat(kept); err != nil {
					t.Errorf("what a link in the record's place named was touched: %v", err)
				}

				for _, f := range []string{stray, strayExit} {
					if _, err := os.Stat(f); err != nil {
						t.Errorf("a file of the account's that is no record was removed: %v", err)
					}
				}
			}

			cleared := !tc.noBillet && !tc.stuck && !tc.attemptStuck && !tc.supervisionStuck && !tc.empty &&
				!tc.unlisted
			for _, f := range []string{record, attempt, supervision, restart, lineage, ownerStart, finished, scoped,
				exited} {
				if _, err := os.Lstat(f); cleared && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the snapshot's %s is still there: %v", filepath.Base(f), err)
				}
			}

			// THE ATTEMPT GOES EVEN WHEN A RECORD CANNOT: no record left behind is any attempt's.
			if _, err := os.Lstat(attempt); tc.stuck && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the snapshot's attempt survived a record that could not be removed: %v", err)
			}

			// AND WHEN THE ATTEMPT CANNOT GO, NOTHING AFTER IT IS TOUCHED.
			if _, err := os.Stat(scoped); tc.attemptStuck && err != nil {
				t.Errorf("a record was removed after its attempt could not be: %v", err)
			}

			want := []string{"after"}
			if tc.started {
				// THE SUPERVISOR AFTER THE SERVICE, each whether or not the other started.
				want = []string{"systemctl start --no-block billet-guest-agent-state.service",
					"systemctl start --no-block billet-guest-agent-supervise.service", "after"}
			}

			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}
		})
	}
}
