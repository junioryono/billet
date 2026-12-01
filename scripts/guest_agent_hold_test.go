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

// A GOLDEN BUILD'S AGENT READS NOTHING PER-LEASE UNTIL ITS HOLD IS RELEASED (#508), and
// then reads it from a fresh token and a contract read again, since a released guest is
// a fork whose metadata service is a new VMM's. A hold that ends any other way runs
// nothing; a guest told nothing about a hold never holds. The block is executed against
// a fetch, a token, a contract check and a billet that record what they were asked.
func TestTheAgentReadsNothingPerLeaseUntilItsHoldIsReleased(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_AGENT_HOLD")

	for _, tc := range []struct {
		name string
		// hold is what the metadata says for hold-for-capture, "" for no such key and
		// "?" for a read that got no answer.
		hold     string
		holdExit int
		want     []string
		wantExit int
	}{
		{"a released golden build", "1", 0,
			[]string{"fetch hold-for-capture", "billet guest hold", "mint", "contract", "after"}, 0},
		{"a hold that ends without a release", "1", 1,
			[]string{"fetch hold-for-capture", "billet guest hold"}, 1},
		{"a job's guest", "", 0, []string{"fetch hold-for-capture", "after"}, 0},
		{"a value that is not 1", "yes", 0, []string{"fetch hold-for-capture", "after"}, 0},
		{"a key that could not be read", "?", 0, []string{"fetch hold-for-capture"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")

			if err := forkSafeWriteFile(billet, []byte("#!/bin/bash\necho \"billet $*\" >>\""+calls+
				"\"\nexit \"$HOLD_EXIT\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
fetch_gave_up="` + filepath.Join(dir, "gave-up") + `"
fetch() {
	echo "fetch $1" >>"$CALLS"
	if [ "$1" = hold-for-capture ] && [ "$HOLD" = "?" ]; then
		return 1
	fi
	if [ "$1" = hold-for-capture ] && [ -n "$HOLD" ]; then
		printf '%s' "$HOLD"
		return 0
	fi
	return 3
}
mint_token() { echo mint >>"$CALLS"; }
check_contract() { echo contract >>"$CALLS"; }
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "HOLD="+tc.hold,
				"HOLD_EXIT="+map[int]string{0: "0", 1: "1"}[tc.holdExit], "GUEST_BILLET="+billet)

			out, err := cmd.CombinedOutput()

			exit := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatalf("run the hold block: %v\n%s", err, out)
			}

			if exit != tc.wantExit {
				t.Errorf("the block exited %d, want %d\n%s", exit, tc.wantExit, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, tc.want) {
				t.Errorf("the block asked %v, want %v\n%s", got, tc.want, out)
			}
		})
	}
}

// EVERYTHING PER-LEASE COMES AFTER THE HOLD, AND DOCKER AFTER THE MIRRORS: a golden is
// captured at its hold, so a fork configures its own registration, mirrors and their
// authority, and cache session, and dockerd's first start reads the fork's mirrors,
// never a golden's.
func TestTheAgentHoldsBeforeAnythingPerLease(t *testing.T) {
	t.Parallel()

	body := guestAgentBody(t)

	order := []string{
		"check_contract\n\n",
		"BILLET_AGENT_HOLD_BEGIN",
		"jit=$(fetch jit-config)",
		"fetch registry-mirrors",
		"BILLET_REGISTRY_MIRROR_TRUST_BEGIN",
		"fetch cache-endpoint",
		"/usr/local/bin/billet-docker-cache prepare",
	}

	last := -1

	for _, marker := range order {
		at := strings.Index(body, marker)
		if at < 0 {
			t.Fatalf("the agent no longer carries %q", marker)
		}

		if at < last {
			t.Errorf("%q comes before the step listed ahead of it", marker)
		}

		last = at
	}

	// THE ONLY KEY READ BEFORE THE HOLD IS THE CONTRACT.
	hold := strings.Index(body, "BILLET_AGENT_HOLD_BEGIN")
	if hold < 0 {
		t.Fatal("the agent no longer marks its hold")
	}

	before := body[:hold]
	if reads := strings.Count(before, "$(fetch "); reads != 1 || !strings.Contains(before, "$(fetch contract)") {
		t.Errorf("the agent reads %d keys before it holds, want only its contract", reads)
	}
}
