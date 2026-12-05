package scripts_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A WORKSPACE'S GIT IS GIVEN ITS OWNER'S IDENTITY BEFORE ANYTHING OF THE OWNER'S RUNS
// (#1521): the agent asks it once, after git's credential helper and before the checkout
// is mounted.
func TestTheWorkspaceAgentGivesGitItsOwnersIdentityBeforeItsCheckout(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	branch := strings.Index(script, `[ "$workload" = workspace ]; then`)
	if branch < 0 {
		t.Fatal("the agent has no workspace branch")
	}

	helper := strings.Index(script[branch:], "\tconfigure_git\n")
	identity := strings.Index(script[branch:], "\tconfigure_git_identity\n")
	mounted := strings.Index(script[branch:], "if ! mount_checkout; then")

	if helper < 0 || identity < helper || mounted < identity {
		t.Errorf("git is given its identity at %d of the workspace's branch, want after its helper (%d) and before "+
			"its checkout (%d)", identity, helper, mounted)
	}

	if n := strings.Count(script, "\tconfigure_git_identity\n"); n != 1 {
		t.Errorf("the agent gives git its identity %d times, want once", n)
	}
}

// GIT COMMITS AS THE OWNER, AT THE SYSTEM'S LEVEL, AND ONLY ON VALUES GITHUB'S GRAMMAR
// ADMITS: the block is executed against a real git whose system and global files are the
// test's own, its metadata read through a stand-in fetch that answers as the agent's does
// (a value, 3 for a key billet did not send, 1 for one it could not read).
func TestGitIsGivenTheOwnersIdentity(t *testing.T) {
	t.Parallel()

	requireSystemGit(t)

	block := agentBlock(t, "BILLET_GUEST_GIT_IDENTITY")
	longest := strings.Repeat("a", 39)

	const gave = "583231+octocat@users.noreply.github.com"

	for _, tc := range []struct {
		name string
		// meta is each key's answer; a key absent here is one billet did not send, and
		// "UNREAD" one fetch could not read.
		meta      map[string]string
		wantName  string
		wantEmail string
		says      string
	}{
		{name: "an owner and their id", meta: map[string]string{"owner": "octocat", "owner-id": "583231"},
			wantName: "octocat", wantEmail: gave, says: "git commits as octocat"},
		{name: "the longest login", meta: map[string]string{"owner": longest, "owner-id": "1"},
			wantName: longest, wantEmail: "1+" + longest + "@users.noreply.github.com"},
		{name: "a hyphenated login", meta: map[string]string{"owner": "mona-lisa-1", "owner-id": "9"},
			wantName: "mona-lisa-1", wantEmail: "9+mona-lisa-1@users.noreply.github.com"},
		// AS CHECKLOGIN TAKES IT: a hyphen anywhere but first.
		{name: "a login that ends with a hyphen", meta: map[string]string{"owner": "octo-", "owner-id": "1"},
			wantName: "octo-", wantEmail: "1+octo-@users.noreply.github.com"},
		{name: "a login with two hyphens", meta: map[string]string{"owner": "octo--cat", "owner-id": "1"},
			wantName: "octo--cat", wantEmail: "1+octo--cat@users.noreply.github.com"},
		// CAPITALS, A DIGIT FIRST, AND A MANAGED USER'S UNDERSCORE.
		{name: "a managed user's login", meta: map[string]string{"owner": "Octo_Cat", "owner-id": "7"},
			wantName: "Octo_Cat", wantEmail: "7+Octo_Cat@users.noreply.github.com"},
		{name: "a login led by a digit", meta: map[string]string{"owner": "1mona_Lisa", "owner-id": "8"},
			wantName: "1mona_Lisa", wantEmail: "8+1mona_Lisa@users.noreply.github.com"},
		{name: "a login led by an underscore", meta: map[string]string{"owner": "_octo", "owner-id": "8"},
			wantName: "_octo", wantEmail: "8+_octo@users.noreply.github.com"},
		// THE LONGEST ID THE NODE CAN SEND, an int64's largest.
		{name: "the longest id", meta: map[string]string{"owner": "octocat", "owner-id": "9223372036854775807"},
			wantName: "octocat", wantEmail: "9223372036854775807+octocat@users.noreply.github.com"},
		{name: "no id sent", meta: map[string]string{"owner": "octocat"}, says: "no identity"},
		{name: "no owner sent", meta: map[string]string{"owner-id": "583231"}, says: "no identity"},
		{name: "the id unread", meta: map[string]string{"owner": "octocat", "owner-id": "UNREAD"}, says: "no identity"},
		{name: "the owner unread", meta: map[string]string{"owner": "UNREAD", "owner-id": "583231"},
			says: "no identity"},
		{name: "a login too long", meta: map[string]string{"owner": longest + "a", "owner-id": "1"}, says: "no identity"},
		{name: "a login that starts with a hyphen", meta: map[string]string{"owner": "-octo", "owner-id": "1"},
			says: "no identity"},
		{name: "a login with a letter not ASCII", meta: map[string]string{"owner": "octo\u00e7at", "owner-id": "1"},
			says: "no identity"},
		{name: "a login with a dot", meta: map[string]string{"owner": "octo.cat", "owner-id": "1"},
			says: "no identity"},
		{name: "a login with a space", meta: map[string]string{"owner": "octo cat", "owner-id": "1"},
			says: "no identity"},
		{name: "a login that is an address", meta: map[string]string{"owner": "a@b.c", "owner-id": "1"},
			says: "no identity"},
		{name: "a login on two lines", meta: map[string]string{"owner": "octo\ncat", "owner-id": "1"},
			says: "no identity"},
		{name: "an id of zero", meta: map[string]string{"owner": "octocat", "owner-id": "0"}, says: "no identity"},
		{name: "an id led by zero", meta: map[string]string{"owner": "octocat", "owner-id": "01"}, says: "no identity"},
		{name: "an id with a letter", meta: map[string]string{"owner": "octocat", "owner-id": "12a"},
			says: "no identity"},
		{name: "an id too long", meta: map[string]string{"owner": "octocat", "owner-id": strings.Repeat("9", 20)},
			says: "no identity"},
		{name: "an id that is negative", meta: map[string]string{"owner": "octocat", "owner-id": "-5"},
			says: "no identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			meta := filepath.Join(dir, "meta")
			system := filepath.Join(dir, "system")

			if err := os.Mkdir(meta, 0o700); err != nil {
				t.Fatal(err)
			}

			// AN UNREAD KEY STILL PRINTS A VALUE, a whole and valid one: fetch answers 1 for a
			// value it could not write whole, after writing what it could, so only its status
			// may say it was not read.
			whole := map[string]string{"owner": "octocat", "owner-id": "583231"}

			for key, value := range tc.meta {
				name := filepath.Join(meta, key)
				if value == "UNREAD" {
					name, value = name+".unread", whole[key]
				}

				if err := os.WriteFile(name, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// ANOTHER'S IDENTITY LEFT ON THIS DISK, which none given must clear.
			env := identityEnv(dir, system)
			identityGit(t, env, "", "config", "--system", "user.name", "someone-else")
			identityGit(t, env, "", "config", "--system", "--add", "user.name", "someone-else-2")
			identityGit(t, env, "", "config", "--system", "user.email", "1+someone-else@users.noreply.github.com")
			identityGit(t, env, "", "config", "--system", "--add", "user.email", "2+someone-else-2@users.noreply.github.com")

			logged := runIdentity(t, block, meta, env)

			name, email := identitySystem(t, env, "user.name"), identitySystem(t, env, "user.email")
			if name != tc.wantName || email != tc.wantEmail {
				t.Errorf("git's system identity is %q <%s>, want %q <%s>", name, email, tc.wantName, tc.wantEmail)
			}

			if tc.says != "" && !strings.Contains(logged, tc.says) {
				t.Errorf("the agent said %q, want %q", logged, tc.says)
			}

			if !strings.HasSuffix(logged, "after\n") {
				t.Errorf("the agent did not go on: %s", logged)
			}
		})
	}
}

// AN IDENTITY IN THE WORKSPACE ACCOUNT'S OWN CONFIG OR THE REPOSITORY'S WINS: billet's is
// the system's, the level every other overrides.
func TestTheOwnersOwnGitIdentityWins(t *testing.T) {
	t.Parallel()

	requireSystemGit(t)

	dir := t.TempDir()
	meta := filepath.Join(dir, "meta")
	system := filepath.Join(dir, "system")
	repo := filepath.Join(dir, "repo")

	if err := os.Mkdir(meta, 0o700); err != nil {
		t.Fatal(err)
	}

	for key, value := range map[string]string{"owner": "octocat", "owner-id": "583231"} {
		if err := os.WriteFile(filepath.Join(meta, key), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	env := identityEnv(dir, system)
	runIdentity(t, agentBlock(t, "BILLET_GUEST_GIT_IDENTITY"), meta, env)

	if got := identityEffective(t, env, "", "user.email"); got != "583231+octocat@users.noreply.github.com" {
		t.Fatalf("with nothing of the owner's, git commits as %q", got)
	}

	// BILLET'S IS THE SYSTEM'S, and nothing of the account's own.
	if got := identitySystem(t, env, "user.email"); got != "583231+octocat@users.noreply.github.com" {
		t.Errorf("git's system file holds %q, want billet's identity there", got)
	}

	if _, err := os.Stat(filepath.Join(dir, "global")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("billet wrote the account's own git config: %v", err)
	}

	// THE WORKSPACE ACCOUNT'S OWN.
	identityGit(t, env, "", "config", "--global", "user.name", "Mona Lisa")
	identityGit(t, env, "", "config", "--global", "user.email", "mona@example.com")

	if name, email := identityEffective(t, env, "", "user.name"), identityEffective(t, env, "", "user.email"); name != "Mona Lisa" ||
		email != "mona@example.com" {
		t.Errorf("with the account's own identity, git commits as %q <%s>, want its own", name, email)
	}

	// THE REPOSITORY.
	identityGit(t, env, "", "init", "-q", repo)
	identityGit(t, env, repo, "config", "user.email", "bot@example.com")

	if got := identityEffective(t, env, repo, "user.email"); got != "bot@example.com" {
		t.Errorf("in a repository naming its own, git commits as %q, want the repository's", got)
	}
}

// A GIT THAT CANNOT BE GIVEN THE IDENTITY IS SAID AND PASSED OVER: the checkout must still
// mount.
func TestAGitIdentityThatCannotBeSetIsPassedOver(t *testing.T) {
	t.Parallel()

	requireSystemGit(t)

	dir := t.TempDir()
	meta := filepath.Join(dir, "meta")

	if err := os.Mkdir(meta, 0o700); err != nil {
		t.Fatal(err)
	}

	for key, value := range map[string]string{"owner": "octocat", "owner-id": "583231"} {
		if err := os.WriteFile(filepath.Join(meta, key), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A SYSTEM FILE IN A DIRECTORY THAT IS NOT THERE, which git cannot write.
	logged := runIdentity(t, agentBlock(t, "BILLET_GUEST_GIT_IDENTITY"), meta,
		identityEnv(dir, filepath.Join(dir, "absent", "system")))

	if !strings.Contains(logged, "could not be given the owner's identity") || !strings.HasSuffix(logged, "after\n") {
		t.Errorf("the agent said %q, want the failure said and the start gone on", logged)
	}
}

// identityEnv is an environment in which git's system file is system, its global one is under
// dir, and nothing of this host's is read; its locale is UTF-8's, so the block's own C locale
// is what keeps its match to bytes.
func identityEnv(dir, system string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_SYSTEM=" + system,
		"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "global"), "LC_ALL=C.UTF-8"}
}

// runIdentity runs the block's function under env, its metadata read from meta, and answers
// what it logged, then "after" once it returned.
func runIdentity(t *testing.T, block, meta string, env []string) string {
	t.Helper()

	logged := filepath.Join(t.TempDir(), "logged")
	script := "set -euo pipefail\nlog() { echo \"$*\" >>\"$LOGGED\"; }\n" +
		"fetch() { if [ -e \"$META/$1.unread\" ]; then cat \"$META/$1.unread\"; return 1; fi; " +
		"[ -e \"$META/$1\" ] || return 3; " +
		"cat \"$META/$1\"; }\n" + block + "\nconfigure_git_identity\necho after >>\"$LOGGED\"\n"

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append(slices.Clone(env), "LOGGED="+logged, "META="+meta)
	// NOT IN THIS REPOSITORY: git reads no config of the directory the test runs in.
	cmd.Dir = t.TempDir()

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the block failed: %v\n%s", err, out)
	}

	got, err := os.ReadFile(logged)
	if err != nil {
		t.Fatal(err)
	}

	return string(got)
}

// identityGit runs git with args under env in dir, failing the test on an error.
func identityGit(t *testing.T, env []string, dir string, args ...string) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Env, cmd.Dir = env, outside(t, dir)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// identitySystem is key in git's system file under env, or none.
func identitySystem(t *testing.T, env []string, key string) string {
	t.Helper()

	return identityValue(t, env, "", "--system", key)
}

// identityEffective is the value git uses for key in dir under env, every level read.
func identityEffective(t *testing.T, env []string, dir, key string) string {
	t.Helper()

	return identityValue(t, env, dir, "", key)
}

// identityValue is git config's answer for key at level (every level where empty), or none where
// git says it has none (exit 1).
func identityValue(t *testing.T, env []string, dir, level, key string) string {
	t.Helper()

	args := []string{"config", "--get"}
	if level != "" {
		args = []string{"config", level, "--get"}
	}

	cmd := exec.CommandContext(t.Context(), "git", append(args, key)...)
	cmd.Env, cmd.Dir = env, outside(t, dir)

	out, err := cmd.Output()

	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return ""
	}

	if err != nil {
		t.Fatalf("git config %s %s: %v", level, key, err)
	}

	return strings.TrimSuffix(string(out), "\n")
}

// outside is dir, or where it is none, a directory of the test's own outside any repository,
// so git reads no config of the directory the test runs in.
func outside(t *testing.T, dir string) string {
	t.Helper()

	if dir != "" {
		return dir
	}

	return t.TempDir()
}

// requireSystemGit skips without a git, and fails with one older than 2.32, which ignores
// GIT_CONFIG_SYSTEM and would write the host's own system config.
func requireSystemGit(t *testing.T) {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}

	out, err := exec.CommandContext(t.Context(), "git", "version").Output()
	if err != nil {
		t.Fatalf("git version: %v", err)
	}

	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimPrefix(strings.TrimSpace(string(out)), "git version "), "%d.%d", &major,
		&minor); err != nil {
		t.Fatalf("git version %q: %v", out, err)
	}

	if major < 2 || major == 2 && minor < 32 {
		t.Fatalf("git %d.%d ignores GIT_CONFIG_SYSTEM, so these tests would write this host's system config",
			major, minor)
	}
}
