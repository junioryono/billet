package onepassword

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	vaultID = "abcdefghijklmnopqrstuvwxyz"
	itemID  = "0123456789abcdefghijklmnop"
	token   = "ops_sentinel-token-0001"
)

// A REFERENCE IS BILLET'S GRAMMAR, both ways of every rule.
func TestAReferenceIsBilletsGrammar(t *testing.T) {
	t.Parallel()

	for s, want := range map[string]Reference{
		"op://" + vaultID + "/" + itemID:                  {Vault: vaultID, Item: itemID},
		"op://" + vaultID + "/" + itemID + "/credential":  {Vault: vaultID, Item: itemID, Field: "credential"},
		"op://" + vaultID + "/" + itemID + "/API key-2_x": {Vault: vaultID, Item: itemID, Field: "API key-2_x"},
	} {
		got, err := ParseReference(s)
		if err != nil || got != want || got.String() != s {
			t.Errorf("%q: %+v, %v; want %+v written back as itself", s, got, err, want)
		}
	}

	for _, s := range []string{
		"", "op://", "OP://" + vaultID + "/" + itemID, "op://" + vaultID, "op://Vault/" + itemID,
		"op://" + vaultID + "x/" + itemID, "op://" + vaultID + "/" + itemID[1:],
		"op://" + vaultID + "/" + itemID + "/a/b", "op://" + vaultID + "/" + itemID + "/",
		"op://" + vaultID + "/" + itemID + "/ lead", "op://" + vaultID + "/" + itemID + "/trail ",
		"op://" + vaultID + "/" + itemID + "/a?attribute=otp", "op://" + vaultID + "/" + itemID + "/a\nb",
		"op://" + vaultID + "/" + itemID + "/" + strings.Repeat("f", maxField+1),
		"op://" + strings.ToUpper(vaultID) + "/" + itemID,
	} {
		if _, err := ParseReference(s); !errors.Is(err, ErrBadReference) {
			t.Errorf("%q: %v, want ErrBadReference", s, err)
		}
	}

	if _, err := ParseReference("op://" + vaultID + "/" + itemID + "/" + strings.Repeat("f", maxField)); err != nil {
		t.Errorf("a field at its bound: %v", err)
	}
}

// A TOKEN IS NEVER RENDERED, whatever renders it, and a token that cannot be a
// service account's is refused.
func TestATokenIsNeverRendered(t *testing.T) {
	t.Parallel()

	tok, err := NewToken(token)
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}

	holder := struct {
		T   Token
		Ptr *Token
	}{T: tok, Ptr: &tok}

	var out bytes.Buffer

	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%t"} {
		fmt.Fprintf(&out, f+"\n", tok)
		fmt.Fprintf(&out, f+"\n", holder)
	}

	b, err := json.Marshal(holder)
	if err != nil {
		t.Fatal(err)
	}

	out.Write(b)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("t", "token", tok, "holder", holder)
	fmt.Fprint(&out, fmt.Errorf("wrapped: %v", tok))

	// EACH RENDERING CALLED DIRECTLY too: fmt reaches Format before String.
	text, err := tok.MarshalText()
	if err != nil {
		t.Fatal(err)
	}

	out.WriteString(tok.String() + tok.GoString() + string(text) + tok.LogValue().String())

	if strings.Contains(out.String(), "sentinel") {
		t.Errorf("a token was rendered:\n%s", out.String())
	}

	if tok.Reveal() != token {
		t.Errorf("Reveal is %q", tok.Reveal())
	}

	for _, s := range []string{"", "a b", "a\nb", "tok\x00en", "é", strings.Repeat("x", maxToken+1)} {
		if _, err := NewToken(s); !errors.Is(err, ErrBadToken) {
			t.Errorf("%q: %v, want ErrBadToken", s, err)
		}
	}

	if (Token{}).Reveal() != "" {
		t.Error("the zero token reveals something")
	}
}

// fakeOp writes an executable standing for `op` in dir: it records its arguments,
// its environment, its working directory and its standard input under dir, then
// runs body.
func fakeOp(t *testing.T, body string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "op")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > '" + dir + "/args'\n" +
		"env > '" + dir + "/env'\n" +
		"pwd > '" + dir + "/pwd'\n" +
		"cat > '" + dir + "/stdin'\n" +
		body + "\n"

	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return path, dir
}

func lines(t *testing.T, path string) []string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func tok(t *testing.T) Token {
	t.Helper()

	k, err := NewToken(token)
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// A READ RUNS OP WITH BILLET'S OWN ARGUMENTS, THE TOKEN IN AN ENVIRONMENT BUILT FROM
// NOTHING, a home of its own removed after, and nothing on its standard input; and
// answers exactly what op wrote.
func TestAReadRunsOpWithNothingButWhatItNeeds(t *testing.T) {
	t.Setenv("BILLET_TEST_INHERITED", "the controller's own")

	path, dir := fakeOp(t, `printf 'v@lue\n'`)
	r := Runner{Path: path, Max: 1 << 20}

	field := Reference{Vault: vaultID, Item: itemID, Field: "credential"}

	got, err := r.Read(t.Context(), tok(t), field)
	if err != nil || string(got) != "v@lue\n" {
		t.Fatalf("Read: %q, %v", got, err)
	}

	if args := lines(t, dir+"/args"); !slices.Equal(args, []string{"read", "--no-newline", field.String()}) {
		t.Errorf("op was run with %q", args)
	}

	env := lines(t, dir+"/env")

	var home string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			home = v
		}
	}

	// ITS HOME IS ITS WORKING DIRECTORY, a directory of its own (on macOS pwd spells
	// it under /private).
	if !strings.Contains(home, "billet-op-") || !strings.HasSuffix(lines(t, dir+"/pwd")[0], filepath.Base(home)) {
		t.Errorf("op ran in %q with home %q, want a directory of its own", lines(t, dir+"/pwd")[0], home)
	}

	for _, want := range []string{"OP_SERVICE_ACCOUNT_TOKEN=" + token, "HOME=" + home, "XDG_CONFIG_HOME=" + home,
		"PATH=/usr/bin:/bin"} {
		if !slices.Contains(env, want) {
			t.Errorf("the environment lacks %q: %q", want, env)
		}
	}

	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		if !slices.Contains([]string{"OP_SERVICE_ACCOUNT_TOKEN", "HOME", "PATH", "XDG_CONFIG_HOME", "LC_ALL", "PWD",
			"SHLVL", "_"}, name) {
			t.Errorf("the environment carries %q, which billet never gave it", e)
		}
	}

	if b, err := os.ReadFile(dir + "/args"); err != nil || strings.Contains(string(b), token) {
		t.Errorf("the token is in op's arguments, or they could not be read: %v", err)
	}

	if b, err := os.ReadFile(dir + "/stdin"); err != nil || len(b) != 0 {
		t.Errorf("op's standard input held %q, %v", b, err)
	}

	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("op's home %s is left behind: %v", home, err)
	}

	doc := Reference{Vault: vaultID, Item: itemID}
	if _, err := r.Read(t.Context(), tok(t), doc); err != nil {
		t.Fatalf("Read a document: %v", err)
	}

	if args := lines(t, dir+"/args"); !slices.Equal(args, []string{"document", "get", itemID, "--vault", vaultID}) {
		t.Errorf("a document was read with %q", args)
	}
}

// ANYTHING BUT A VALUE IS UNREAD, and nothing op wrote to its standard error reaches
// the answer: a failure, an empty read, and one past the bound.
func TestAnythingButAValueIsUnread(t *testing.T) {
	ref := Reference{Vault: vaultID, Item: itemID, Field: "credential"}

	for name, c := range map[string]struct {
		body string
		max  int
		want error
	}{
		"a failure":         {`echo "[ERROR] the-secret-word" >&2; exit 1`, 64, ErrUnread},
		"a failure writing": {`printf partial; exit 6`, 64, ErrUnread},
		"an empty read":     {`exit 0`, 64, ErrUnread},
		"past the bound":    {`printf '12345'`, 4, ErrTooLarge},
	} {
		path, _ := fakeOp(t, c.body)

		got, err := Runner{Path: path, Max: c.max}.Read(t.Context(), tok(t), ref)
		if !errors.Is(err, c.want) || got != nil {
			t.Errorf("%s: %q, %v; want %v", name, got, err, c.want)
		}

		if err != nil && strings.Contains(err.Error(), "secret-word") {
			t.Errorf("%s: the error quotes op: %v", name, err)
		}
	}

	path, _ := fakeOp(t, `printf '1234'`)
	if got, err := (Runner{Path: path, Max: 4}).Read(t.Context(), tok(t), ref); err != nil || string(got) != "1234" {
		t.Errorf("a value at the bound: %q, %v", got, err)
	}
}

// A READ THAT RUNS PAST ITS TIME ENDS, and everything op started ends with it.
func TestAReadPastItsTimeEndsEverythingOpStarted(t *testing.T) {
	path, dir := fakeOp(t, `sleep 300 & echo $! > `+"'"+`$DIR/child'; wait`)
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, bytes.ReplaceAll(script, []byte("$DIR"), []byte(dir)), 0o700); err != nil {
		t.Fatal(err)
	}

	start := time.Now()

	_, err = Runner{Path: path, Max: 64, Timeout: 500 * time.Millisecond}.Read(t.Context(), tok(t),
		Reference{Vault: vaultID, Item: itemID, Field: "credential"})
	if !errors.Is(err, ErrUnread) {
		t.Fatalf("a read past its time: %v, want ErrUnread", err)
	}

	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("a read past its time took %s", elapsed)
	}

	b, err := os.ReadFile(dir + "/child")
	if err != nil {
		t.Fatalf("the child's pid: %v", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("op's child %d outlived its read", pid)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// A RUNNER THAT NAMES OP BY A RELATIVE PATH, OR BOUNDS NOTHING, RUNS NOTHING; and a
// token or a reference that is not one is refused before anything runs.
func TestARunnerRefusesBeforeItRuns(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)
	ref := Reference{Vault: vaultID, Item: itemID, Field: "credential"}

	for name, c := range map[string]struct {
		r   Runner
		tok Token
		ref Reference
		err error
	}{
		"a relative op":   {Runner{Path: "op", Max: 64}, tok(t), ref, ErrBadRunner},
		"no bound":        {Runner{Path: path}, tok(t), ref, ErrBadRunner},
		"no token":        {Runner{Path: path, Max: 64}, Token{}, ref, ErrBadToken},
		"a bad reference": {Runner{Path: path, Max: 64}, tok(t), Reference{Vault: "v", Item: itemID}, ErrBadReference},
		"a bad field": {Runner{Path: path, Max: 64}, tok(t), Reference{Vault: vaultID, Item: itemID, Field: "a/b"},
			ErrBadReference},
	} {
		if _, err := c.r.Read(t.Context(), c.tok, c.ref); !errors.Is(err, c.err) {
			t.Errorf("%s: %v, want %v", name, err, c.err)
		}
	}

	if _, err := os.Stat(dir + "/args"); !os.IsNotExist(err) {
		t.Error("op ran for a refused read")
	}
}
