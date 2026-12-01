package workspaces

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/onepassword"
)

// forkSafeWriteFile writes an executable a test is about to run, under
// syscall.ForkLock: a fork by another test while it is open for writing would make
// its exec fail with ETXTBSY (Go issue 22315).
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

const (
	cliToken = "ops_cli-sentinel-0001"
	opVault  = "abcdefghijklmnopqrstuvwxyz"
	opItem   = "0123456789abcdefghijklmnop"
)

func opRef(field string) string { return "op://" + opVault + "/" + opItem + "/" + field }

// fakeOpAt writes an executable standing for `op` at an absolute path: it answers the
// reference's field as its value when the token is the one the source was given,
// and fails otherwise, and records that it ran.
func fakeOpAt(t *testing.T, values map[string]string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "op")

	var cases strings.Builder
	for field, v := range values {
		cases.WriteString("  " + opRef(field) + ") printf '%s' '" + v + "' ;;\n")
	}

	script := "#!/bin/sh\n" +
		"echo ran >> '" + dir + "/ran'\n" +
		"[ \"$OP_SERVICE_ACCOUNT_TOKEN\" = '" + cliToken + "' ] || exit 7\n" +
		"case \"$3\" in\n" + cases.String() + "  *) exit 1 ;;\nesac\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return path, dir
}

var sourceID = regexp.MustCompile(`as source ([0-9a-f]{32})`)

func registerSource(t *testing.T, cfgPath, scope, name string) string {
	t.Helper()

	out, err := runSecrets(t, cliToken+"\n", "source", "add", "--config", cfgPath, "--scope", scope, "--name", name,
		"--by", "ana")
	if err != nil {
		t.Fatalf("source add: %v\n%s", err, out)
	}

	m := sourceID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("source add printed no id:\n%s", out)
	}

	return m[1]
}

// A SOURCE IS REGISTERED, NAMED BY A DECLARATION AND SYNCED FROM THE COMMAND LINE:
// its token read from standard input and never printed, each value read through the
// op the operator named and stored as its declaration receives it; and it is removed
// only once nothing names it.
func TestASourceIsSyncedFromTheCommandLine(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	src := registerSource(t, cfgPath, "repository:7777", "vault")

	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY",
		"--source", src, "--reference", opRef("credential"), "--by", "ana")

	op, opDir := fakeOpAt(t, map[string]string{"credential": "from-the-vault"})

	out, err := runSecrets(t, "", "sync", src, "--config", cfgPath, "--op", op, "--by", "ana")
	if err != nil || !strings.Contains(out, "read 1 values, 1 changed") {
		t.Fatalf("sync: %v\n%s", err, out)
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != "from-the-vault" || version != 1 {
		t.Errorf("the synced value opened to %q at version %d", got, version)
	}

	var printed strings.Builder

	for _, args := range [][]string{
		{"source", "ls", "--config", cfgPath}, {"show", id, "--config", cfgPath}, {"audit", "--config", cfgPath},
		{"ls", "--config", cfgPath},
	} {
		out, err := runSecrets(t, "", args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}

		printed.WriteString(out)
	}

	for _, secret := range []string{"sentinel", "from-the-vault"} {
		if strings.Contains(printed.String(), secret) {
			t.Errorf("a command printed %q:\n%s", secret, printed.String())
		}
	}

	for _, want := range []string{"vault", "onepassword", opRef("credential"), "sync vault"} {
		if !strings.Contains(printed.String(), want) {
			t.Errorf("the listings never say %q:\n%s", want, printed.String())
		}
	}

	// A VALUE THE SOURCE NO LONGER GIVES IS KEPT, STALE, and the sync says so in
	// billet's words.
	failing, _ := fakeOpAt(t, nil)

	if _, err := runSecrets(t, "", "sync", src, "--config", cfgPath, "--op", failing); err == nil ||
		!strings.Contains(err.Error(), "read no value") {
		t.Errorf("a sync that could not read: %v, want it said in billet's words", err)
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != "from-the-vault" || version != 1 {
		t.Errorf("a failed sync left %q at version %d, want the last good value", got, version)
	}

	if _, err := runSecrets(t, "", "source", "remove", src, "--config", cfgPath); !errors.Is(err,
		alloc.ErrSecretRefused) {
		t.Errorf("removing a source a declaration names: %v, want ErrSecretRefused", err)
	}

	if out, err := runSecrets(t, "", "remove", id, "--config", cfgPath); err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}

	if out, err := runSecrets(t, "", "source", "remove", src, "--config", cfgPath); err != nil {
		t.Fatalf("source remove: %v\n%s", err, out)
	}

	if b, err := os.ReadFile(filepath.Join(opDir, "ran")); err != nil || strings.Count(string(b), "ran") != 1 {
		t.Errorf("op ran %q, %v; want once, for the one sync it served", b, err)
	}
}

// A TOKEN IS NEVER AN ARGUMENT, a reference is held to 1Password's grammar, and op is
// named by an absolute path; each refusal quotes nothing it was given.
func TestASourceRefusesWhatIsNotOneBeforeAnythingRuns(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	src := registerSource(t, cfgPath, "repository:7777", "vault")

	for name, args := range map[string][]string{
		"a token as an argument": {"source", "add", "--config", cfgPath, "--scope", "repository:7777", "--name",
			"other", cliToken},
		"an organisation's source": {"source", "add", "--config", cfgPath, "--scope", "organisation:42", "--name",
			"other"},
		"a source with no reference": {"declare", "--config", cfgPath, "--scope", "repository:7777", "--scope-name",
			"acme/api", "--env", "A", "--source", src},
		"op by a relative path": {"sync", src, "--config", cfgPath, "--op", "op"},
	} {
		out, err := runSecrets(t, cliToken+"\n", args...)
		if err == nil {
			t.Errorf("%s: no error\n%s", name, out)

			continue
		}

		if strings.Contains(err.Error()+out, "sentinel") {
			t.Errorf("%s quoted the token: %v\n%s", name, err, out)
		}
	}

	if _, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", "repository:7777", "--scope-name",
		"acme/api", "--env", "A", "--source", src, "--reference", "op://Vault/Item/credential"); !errors.Is(err,
		onepassword.ErrBadReference) {
		t.Errorf("a reference by names: %v, want ErrBadReference", err)
	}

	if _, err := runSecrets(t, "not a token\n", "source", "add", "--config", cfgPath, "--scope", "repository:7777",
		"--name", "other"); !errors.Is(err, onepassword.ErrBadToken) {
		t.Errorf("a token with spaces: %v, want ErrBadToken", err)
	}
}
