package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A GOLDEN BUILD'S AGENT READS NOTHING PER-LEASE UNTIL ITS HOLD IS RELEASED (#508), and
// then reads it from a fresh token and a contract read again, since a released guest is
// a fork whose metadata service is a new VMM's. A hold that ends any other way runs
// nothing; a guest told nothing about a hold never holds. An application's build (#518)
// builds before it holds and holds as one whatever became of the build; a key about it
// that could not be read holds as one, building nothing. The block is executed against a
// fetch, a token, a contract check and a billet that record what they were asked.
func TestTheAgentReadsNothingPerLeaseUntilItsHoldIsReleased(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_AGENT_HOLD")

	for _, tc := range []struct {
		name string
		// hold is what the metadata says for hold-for-capture, "" for no such key and
		// "?" for a read that got no answer.
		hold     string
		holdExit int
		// app is what the metadata says for golden-application, as hold is; keysUnread
		// leaves the build's own keys unanswered; goldenExit is the build's exit status.
		app        string
		keysUnread bool
		goldenExit int
		want       []string
		wantExit   int
	}{
		{name: "a released golden build", hold: "1",
			want: []string{"fetch hold-for-capture", "fetch golden-application", "billet guest hold",
				"mint until-answered", "contract until-read", "after"}},
		{name: "a hold that ends without a release", hold: "1", holdExit: 1,
			want: []string{"fetch hold-for-capture", "fetch golden-application", "billet guest hold"}, wantExit: 1},
		{name: "a job's guest", want: []string{"fetch hold-for-capture", "after"}},
		{name: "a value that is not 1", hold: "yes", want: []string{"fetch hold-for-capture", "after"}},
		{name: "a key that could not be read", hold: "?", want: []string{"fetch hold-for-capture"}, wantExit: 1},
		{name: "an application's build", hold: "1", app: "1",
			want: append(appReads(), "billet guest golden build --repository acme/web --commit "+holdCommit+
				" --digest "+holdDigest+" --timeout 1200", "billet guest hold --application",
				"mint until-answered", "contract until-read", "after")},
		{name: "an application's build that recorded nothing", hold: "1", app: "1", goldenExit: 1,
			want: append(appReads(), "billet guest golden build --repository acme/web --commit "+holdCommit+
				" --digest "+holdDigest+" --timeout 1200", "billet guest hold --application --unrecorded",
				"mint until-answered", "contract until-read", "after")},
		{name: "an application's build whose keys could not be read", hold: "1", app: "1", keysUnread: true,
			want: append(appReads(), nothingToBuild, "billet guest hold --application", "mint until-answered",
				"contract until-read", "after")},
		{name: "a build whose application reads anything but 1", hold: "1", app: "yes",
			want: []string{"fetch hold-for-capture", "fetch golden-application", nothingToBuild,
				"billet guest hold --application", "mint until-answered", "contract until-read", "after"}},
		{name: "a build whose application could not be read", hold: "1", app: "?",
			want: []string{"fetch hold-for-capture", "fetch golden-application", nothingToBuild,
				"billet guest hold --application", "mint until-answered", "contract until-read", "after"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")

			if err := forkSafeWriteFile(billet, []byte("#!/bin/bash\necho \"billet $*\" >>\""+calls+
				"\"\nif [ \"$2\" = golden ]; then exit \"$GOLDEN_EXIT\"; fi\nexit \"$HOLD_EXIT\"\n"),
				0o755); err != nil {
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
	if [ "$1" = golden-application ] && [ "$APP" = "?" ]; then
		return 1
	fi
	if [ "$1" = golden-application ] && [ -n "$APP" ]; then
		printf '%s' "$APP"
		return 0
	fi
	case "$1" in golden-repository|golden-commit|golden-digest|golden-build-timeout)
		if [ "$KEYS_UNREAD" = 1 ]; then return 1; fi
	esac
	case "$1" in
	golden-repository) printf 'acme/web' ;;
	golden-commit) printf '%s' "$COMMIT" ;;
	golden-digest) printf '%s' "$DIGEST" ;;
	golden-build-timeout) printf '1200' ;;
	*) return 3 ;;
	esac
}
mint_token() { echo "mint $*" >>"$CALLS"; }
check_contract() { echo "contract $*" >>"$CALLS"; }
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "HOLD="+tc.hold,
				"HOLD_EXIT="+strconv.Itoa(tc.holdExit), "GUEST_BILLET="+billet, "APP="+tc.app,
				"KEYS_UNREAD="+map[bool]string{false: "0", true: "1"}[tc.keysUnread],
				"GOLDEN_EXIT="+strconv.Itoa(tc.goldenExit), "COMMIT="+holdCommit, "DIGEST="+holdDigest)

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

const (
	holdCommit = "0123456789abcdef0123456789abcdef01234567"
	holdDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// nothingToBuild is the build run with nothing to build, which records it unfit.
const nothingToBuild = "billet guest golden build --repository  --commit  --digest  --timeout "

// appReads is what an application's build reads before it builds.
func appReads() []string {
	return []string{"fetch hold-for-capture", "fetch golden-application", "fetch golden-repository",
		"fetch golden-commit", "fetch golden-digest", "fetch golden-build-timeout"}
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

	keys := map[string]bool{}
	for _, read := range regexp.MustCompile(`\$\(fetch ([a-z-]+)`).FindAllStringSubmatch(body[:hold], -1) {
		keys[read[1]] = true
	}

	if len(keys) != 1 || !keys["contract"] {
		t.Errorf("the agent reads %v before it holds, want only its contract", keys)
	}
}

// A GUEST RELEASED FROM ITS HOLD ASKS FOR ITS TOKEN AND ITS CONTRACT UNTIL ANSWERED: it is
// never started again, so one that gave up would leave a workspace's checkout never
// mounted. The agent's own mint_token and check_contract are executed: until-answered
// waits out a service that does not answer, while the boot's call still gives up, and
// until-read asks the contract again after a fresh token, while a contract absent or of
// another number still refuses at once.
func TestAReleasedGuestAsksForItsTokenAndContractUntilAnswered(t *testing.T) {
	t.Parallel()

	body := guestAgentBody(t)

	cut := func(name string) string {
		t.Helper()

		_, rest, found := strings.Cut(body, "\n"+name+"() {\n")
		if !found {
			t.Fatalf("the agent no longer defines %s", name)
		}

		fn, _, found := strings.Cut(rest, "\n}\n")
		if !found {
			t.Fatalf("%s has no end", name)
		}

		return name + "() {\n" + fn + "\n}\n"
	}

	functions := cut("mint_token") + cut("check_contract") + `WANT_CONTRACT=10
`

	for _, tc := range []struct {
		name, call string
		// silent is how many asks the service leaves unanswered before it answers;
		// contract is what it answers for the contract, "" for no such key.
		silent   int
		contract string
		// gated refuses the contract while the token is not the fresh one, and says it
		// absent after twenty such asks, so a loop without remint ends refused.
		gated    bool
		want     string
		wantExit int
	}{
		{name: "a token after the service was silent", call: "mint_token until-answered", silent: 130,
			want: "token=fresh"},
		{name: "the boot's token gives up", call: "mint_token", silent: 130, wantExit: 1},
		{name: "a contract after a read that got no answer", call: "check_contract until-read", silent: 3,
			contract: "10", want: "contract read"},
		// AN EXPIRED TOKEN: refused until remint replaces it, so a loop that asked again
		// without one would never be answered.
		{name: "a contract refused on its expired token", call: "check_contract until-read", contract: "10",
			gated: true, want: "contract read"},
		{name: "the boot's contract read gives up", call: "check_contract", silent: 3, contract: "10", wantExit: 1},
		{name: "a contract of another number", call: "check_contract until-read", contract: "9", wantExit: 1},
		{name: "no contract", call: "check_contract until-read", wantExit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			count := filepath.Join(dir, "count")

			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}

			// ONE COUNTER FOR EVERY ASK, a curl's or a fetch's, so "silent" is how many
			// asks go unanswered first.
			answered := `n=$(cat "$COUNT" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >"$COUNT"
[ "$n" -gt "$SILENT" ]`
			curl := "#!/bin/bash\n" + answered + " || exit 7\nprintf fresh\n"

			if err := forkSafeWriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755); err != nil {
				t.Fatal(err)
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
sleep() { :; }
MMDS=169.254.169.254
token=old
remint() { token=fresh; }
fetch() {
	` + answered + ` || return 1
	if [ "$GATED" = 1 ] && [ "$token" != fresh ]; then
		[ "$(cat "$COUNT")" -lt 20 ] || return 3
		return 1
	fi
	if [ "$1" = contract ] && [ -n "$CONTRACT" ]; then
		printf '%s' "$CONTRACT"
		return 0
	fi
	return 3
}
` + functions + tc.call + `
if [ "$CALL" = mint ]; then echo "token=$token"; else echo "contract read"; fi
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "COUNT="+count,
				"SILENT="+strconv.Itoa(tc.silent), "CONTRACT="+tc.contract,
				"GATED="+map[bool]string{false: "0", true: "1"}[tc.gated],
				"CALL="+map[bool]string{false: "contract", true: "mint"}[strings.HasPrefix(tc.call, "mint_token")])

			out, err := cmd.Output()

			exit := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatalf("run %s: %v", tc.call, err)
			}

			if exit != tc.wantExit {
				t.Fatalf("%s exited %d, want %d", tc.call, exit, tc.wantExit)
			}

			if tc.wantExit == 0 && strings.TrimSpace(string(out)) != tc.want {
				t.Errorf("%s left %q, want %q", tc.call, strings.TrimSpace(string(out)), tc.want)
			}
		})
	}
}
