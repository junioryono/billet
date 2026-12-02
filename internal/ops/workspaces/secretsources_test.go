package workspaces

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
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
	cliToken    = "ops_cli-sentinel-0001"
	cliRotated  = "ops_cli-sentinel-0002"
	vaultValue  = "from-the-vault-sentinel"
	opVault     = "abcdefghijklmnopqrstuvwxyz"
	opItem      = "0123456789abcdefghijklmnop"
	sentinelArg = "sentinel"
)

func opRef(field string) string { return "op://" + opVault + "/" + opItem + "/" + field }

// fakeOpAt writes an executable standing for `op` at an absolute path: it answers a
// reference's field with its value only when the token is token, fails otherwise,
// and records each time it ran.
func fakeOpAt(t *testing.T, token string, values map[string]string) (string, string) {
	t.Helper()

	// BY A PATH WITH NO LINK, as an op must be named (macOS's /var is one).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "op")

	var cases strings.Builder
	for field, v := range values {
		cases.WriteString("  " + opRef(field) + ") printf '%s' '" + v + "' ;;\n")
	}

	script := "#!/bin/sh\n" +
		"echo ran >> '" + dir + "/ran'\n" +
		"[ \"$OP_SERVICE_ACCOUNT_TOKEN\" = '" + token + "' ] || exit 7\n" +
		"case \"$3\" in\n" + cases.String() + "  *) exit 1 ;;\nesac\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return path, dir
}

func runs(t *testing.T, dir string) int {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(dir, "ran"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.Count(string(b), "ran")
}

// quiet runs a command and fails the test if its output or its error carries a
// token or a value.
func quiet(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()

	out, err := runSecrets(t, stdin, args...)

	words := out
	if err != nil {
		words += err.Error()
	}

	if strings.Contains(words, sentinelArg) {
		t.Errorf("%v printed a token or a value:\n%s", args[:min(2, len(args))], words)
	}

	return out, err
}

var sourceID = regexp.MustCompile(`as source ([0-9a-f]{32})`)

func registerSource(t *testing.T, cfgPath, scope, name string) string {
	t.Helper()

	out, err := quiet(t, cliToken+"\n", "source", "add", "--config", cfgPath, "--scope", scope, "--name", name,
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

// A SOURCE IS REGISTERED, NAMED BY A DECLARATION, SYNCED AND GIVEN A NEW TOKEN FROM
// THE COMMAND LINE: its token read from standard input and never printed by any
// command, each value read through the op the operator named and stored as its
// declaration receives it; and it is removed only once nothing names it.
func TestASourceIsSyncedFromTheCommandLine(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	src := registerSource(t, cfgPath, "repository:7777", "vault")

	out, err := quiet(t, "", "declare", "--config", cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api",
		"--env", "API_KEY", "--source", src, "--reference", opRef("credential"), "--by", "ana")
	if err != nil {
		t.Fatalf("declare: %v\n%s", err, out)
	}

	m := declaredID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("declare printed no id:\n%s", out)
	}

	id := m[1]

	listed, err := quiet(t, "", "source", "ls", "--config", cfgPath, "--scope", "repository:7777")
	if err != nil || !strings.Contains(listed, src) || !strings.Contains(listed, "onepassword") ||
		!strings.Contains(listed, "never") {
		t.Errorf("source ls: %v\n%s; want the source, its kind and no sync yet", err, listed)
	}

	op, opDir := fakeOpAt(t, cliToken, map[string]string{"credential": vaultValue})

	out, err = quiet(t, "", "sync", src, "--config", cfgPath, "--op", op, "--by", "ana")
	if err != nil || !strings.Contains(out, "read 1 values, 1 changed") {
		t.Fatalf("sync: %v\n%s", err, out)
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != vaultValue || version != 1 {
		t.Errorf("the synced value opened to %q at version %d", got, version)
	}

	listed, err = quiet(t, "", "source", "ls", "--config", cfgPath)
	if err != nil || !strings.Contains(listed, src) || !strings.Contains(listed, "current") {
		t.Errorf("source ls after a sync: %v\n%s; want it current", err, listed)
	}

	for _, args := range [][]string{
		{"show", id, "--config", cfgPath}, {"audit", "--config", cfgPath}, {"ls", "--config", cfgPath},
	} {
		if out, err := quiet(t, "", args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}

	// A NEW TOKEN, FROM THE COMMAND LINE, IS WHAT THE NEXT SYNC READS WITH: an op that
	// takes only the new one reads the value, so the old one is no longer used.
	if out, err := quiet(t, cliRotated+"\n", "source", "token", src, "--config", cfgPath); err != nil ||
		!strings.Contains(out, "version 2") {
		t.Fatalf("source token: %v\n%s", err, out)
	}

	rotated, rotatedDir := fakeOpAt(t, cliRotated, map[string]string{"credential": vaultValue})

	if out, err := quiet(t, "", "sync", src, "--config", cfgPath, "--op", rotated); err != nil ||
		!strings.Contains(out, "0 changed") {
		t.Fatalf("a sync with the new token: %v\n%s", err, out)
	}

	if runs(t, rotatedDir) != 1 {
		t.Errorf("the new token's op ran %d times, want once", runs(t, rotatedDir))
	}

	// A VALUE THE SOURCE NO LONGER GIVES IS KEPT, STALE, and the sync says so in
	// billet's words.
	failing, _ := fakeOpAt(t, cliRotated, nil)

	if _, err := quiet(t, "", "sync", src, "--config", cfgPath, "--op", failing); err == nil ||
		!strings.Contains(err.Error(), "read no value") {
		t.Errorf("a sync that could not read: %v, want it said in billet's words", err)
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != vaultValue || version != 1 {
		t.Errorf("a failed sync left %q at version %d, want the last good value", got, version)
	}

	if _, err := quiet(t, "", "source", "remove", src, "--config", cfgPath); !errors.Is(err,
		alloc.ErrSecretRefused) {
		t.Errorf("removing a source a declaration names: %v, want ErrSecretRefused", err)
	}

	if out, err := quiet(t, "", "remove", id, "--config", cfgPath); err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}

	if out, err := quiet(t, "", "source", "remove", src, "--config", cfgPath); err != nil {
		t.Fatalf("source remove: %v\n%s", err, out)
	}

	if runs(t, opDir) != 1 {
		t.Errorf("the first op ran %d times, want once, for the one sync it served", runs(t, opDir))
	}
}

// A TOKEN IS NEVER AN ARGUMENT, A SOURCE IS NAMED BY ITS ID, A REFERENCE IS HELD TO
// 1PASSWORD'S GRAMMAR, AND OP IS NAMED BY AN ABSOLUTE PATH: each refused before
// anything is read or recorded, quoting nothing it was given.
func TestASourceRefusesWhatIsNotOneBeforeAnythingRuns(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	src := registerSource(t, cfgPath, "repository:7777", "vault")
	declare := []string{"declare", "--config", cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api",
		"--env", "A"}

	for name, c := range map[string]struct {
		args  []string
		usage bool
		err   error
	}{
		"a token as an argument": {args: []string{"source", "add", "--config", cfgPath, "--scope",
			"repository:7777", "--name", "other", cliToken}, usage: true},
		"an organisation's source": {args: []string{"source", "add", "--config", cfgPath, "--scope",
			"organisation:42", "--name", "other"}, err: ErrOrganisationScope},
		"a source with no reference":  {args: append(append([]string{}, declare...), "--source", src), usage: true},
		"a reference with no source":  {args: append(append([]string{}, declare...), "--reference", opRef("f")), usage: true},
		"a token as the source":       {args: append(append([]string{}, declare...), "--source", cliToken, "--reference", opRef("f")), usage: true},
		"a token as the source, by =": {args: append(append([]string{}, declare...), "--source="+cliToken, "--reference", opRef("f")), usage: true},
		"a source given empty":        {args: append(append([]string{}, declare...), "--source=", "--reference="), usage: true},
		"op by a relative path":       {args: []string{"sync", src, "--config", cfgPath, "--op", "op"}, usage: true},
		"a read with no time":         {args: []string{"sync", src, "--config", cfgPath, "--op", "/bin/false", "--timeout", "0s"}, usage: true},
		"a reference by names": {args: append(append([]string{}, declare...), "--source", src, "--reference",
			"op://Vault/Item/credential"), err: onepassword.ErrBadReference},
		"a token pasted as its file": {args: []string{"source", "add", "--config", cfgPath, "--scope",
			"repository:7777", "--name", "other", "--token-file", cliToken}},
	} {
		out, err := quiet(t, cliToken+"\n", c.args...)

		// NOTHING GIVEN SURVIVES IN THE ERROR'S CHAIN EITHER, for a caller that unwraps.
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			t.Errorf("%s: the error carries a path a caller can unwrap: %q", name, pathErr.Path)
		}

		switch {
		case err == nil:
			t.Errorf("%s: no error\n%s", name, out)
		case c.usage && !strings.Contains(err.Error(), "usage"):
			t.Errorf("%s: %v, want the usage", name, err)
		case c.err != nil && !errors.Is(err, c.err):
			t.Errorf("%s: %v, want %v", name, err, c.err)
		}
	}

	// NONE OF THEM REACHED THE SOURCE: no sync was recorded, and none declared.
	if listed, err := quiet(t, "", "source", "ls", "--config", cfgPath); err != nil || !strings.Contains(listed, "never") {
		t.Errorf("a refused command moved the source: %v\n%s", err, listed)
	}

	if listed, err := quiet(t, "", "ls", "--config", cfgPath); err != nil || !strings.Contains(listed, "No workspace secret") {
		t.Errorf("a refused command declared something: %v\n%s", err, listed)
	}

	// AN ID-SHAPED SOURCE NO ONE REGISTERED, GIVEN EITHER WAY, IS NEVER QUOTED.
	const unknown = "0123456789abcdef0123456789abcdef"

	for _, flag := range [][]string{{"--source", unknown}, {"--source=" + unknown}} {
		args := append(append(append([]string{}, declare...), flag...), "--reference", opRef("f"))

		_, err := quiet(t, "", args...)
		if !errors.Is(err, alloc.ErrSourceNotFound) {
			t.Errorf("%v: %v, want ErrSourceNotFound", flag, err)
		}

		// NO LAYER OF THE ERROR QUOTES IT, for a caller that unwraps.
		for e := err; e != nil; e = errors.Unwrap(e) {
			if strings.Contains(e.Error(), unknown) {
				t.Errorf("%v: a layer of the error quotes the id: %v", flag, e)
			}
		}
	}

	// AN ID NO DECLARATION HAS, scrubbed by the wrapper every secrets command's errors
	// pass through: no layer a caller can unwrap to quotes it.
	_, err := quiet(t, "", "show", unknown, "--config", cfgPath)
	if !errors.Is(err, alloc.ErrSecretNotFound) {
		t.Errorf("show of an unknown id: %v, want ErrSecretNotFound", err)
	}

	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), unknown) {
			t.Errorf("a layer of show's error quotes the id: %v", e)
		}
	}

	if _, err := quiet(t, "not a token\n", "source", "add", "--config", cfgPath, "--scope", "repository:7777",
		"--name", "other"); !errors.Is(err, onepassword.ErrBadToken) {
		t.Errorf("a token with spaces: %v, want ErrBadToken", err)
	}
}

func cliEnv(out io.Writer, stdin io.Reader) cli.Env {
	return cli.Env{Stdout: out, Stderr: out, Stdin: stdin, Getenv: func(string) string { return "" }}
}

// A TOKEN OR A VALUE IS NEVER TYPED AT A TERMINAL, where it would be shown: standard
// input that is not proved a pipe, a socket or a regular file is refused before
// anything is read. A character device stands in for the terminal, as a terminal is
// one; a directory is a file whose kind is neither.
func TestASecretIsNeverTypedAtATerminal(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")

	device, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = device.Close() })

	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = dir.Close() })

	for _, tty := range []*os.File{device, dir} {
		refusedFrom(t, cfgPath, id, tty)
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = pr.Close() })

	if !fedInput(pr) || pw.Close() != nil {
		t.Error("a pipe is not taken as standard input fed by something other than a person")
	}
}

func refusedFrom(t *testing.T, cfgPath, id string, tty *os.File) {
	t.Helper()

	for name, args := range map[string][]string{
		"a source's token": {"source", "add", "--config", cfgPath, "--scope", "repository:7777", "--name", "vault"},
		"a value":          {"set", id, "--config", cfgPath},
	} {
		var out strings.Builder

		err := Run(t.Context(), cliEnv(&out, tty), append([]string{"secrets"}, args...))
		if !errors.Is(err, ErrTypedSecret) {
			t.Errorf("%s from a terminal: %v, want ErrTypedSecret", name, err)
		}
	}

	if listed, err := quiet(t, "", "source", "ls", "--config", cfgPath); err != nil ||
		!strings.Contains(listed, "No workspace secret source") {
		t.Errorf("a token typed at a terminal registered a source: %v\n%s", err, listed)
	}
}
