package onepassword

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// A TOKEN IS NEVER RENDERED, whatever renders it, by any verb, through an exported or
// an unexported field; and a token that cannot be a service account's is refused.
func TestATokenIsNeverRendered(t *testing.T) {
	t.Parallel()

	tok, err := NewToken(token)
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}

	exported := struct {
		T   Token
		Ptr *Token
	}{T: tok, Ptr: &tok}
	unexported := struct{ t Token }{t: tok}

	leaks := func(s string) bool {
		h := hex.EncodeToString([]byte("sentinel"))

		return strings.Contains(s, "sentinel") || strings.Contains(strings.ToLower(s), h)
	}

	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%p"} {
		for name, v := range map[string]any{"the token": tok, "an exported field": exported,
			"an unexported field": unexported, "a pointer": &unexported} {
			if s := fmt.Sprintf(f, v); leaks(s) {
				t.Errorf("%s through %s rendered %q", f, name, s)
			}
		}
	}

	var out bytes.Buffer

	b, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}

	out.Write(b)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("t", "token", tok, "holder", exported)
	fmt.Fprint(&out, fmt.Errorf("wrapped: %v", tok))

	// EACH RENDERING CALLED DIRECTLY too: fmt reaches Format before String.
	text, err := tok.MarshalText()
	if err != nil {
		t.Fatal(err)
	}

	out.WriteString(tok.String() + tok.GoString() + string(text) + tok.LogValue().String())

	if leaks(out.String()) {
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

// forkSafeWriteFile writes an executable a test is about to run, under
// syscall.ForkLock: a fork by another test while it is open for writing would make
// its exec fail with ETXTBSY (Go issue 22315).
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

// realTempDir is a test's own directory by a path with no link, as an op must be
// named: macOS reaches its temporary directories through /var, itself a link.
func realTempDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return dir
}

// fakeOp writes an executable standing for `op` in a directory of its own: it
// records its arguments, the NAMES of its environment (never a value), whether its
// token, PATH and homes are the ones billet gives, its home and its standard input,
// then runs body, in which $DIR is that directory.
func fakeOp(t *testing.T, body string) (string, string) {
	t.Helper()

	dir := realTempDir(t)
	path := filepath.Join(dir, "op")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > '" + dir + "/args'\n" +
		"/usr/bin/env | /usr/bin/cut -d= -f1 | /usr/bin/sort > '" + dir + "/names'\n" +
		"[ \"$OP_SERVICE_ACCOUNT_TOKEN\" = '" + token + "' ] && echo token >> '" + dir + "/checks'\n" +
		"[ \"$PATH\" = /usr/bin:/bin ] && echo path >> '" + dir + "/checks'\n" +
		"[ \"$HOME\" = \"$XDG_CONFIG_HOME\" ] && echo homes >> '" + dir + "/checks'\n" +
		"[ \"$TMPDIR\" = \"$HOME\" ] && echo tmp >> '" + dir + "/checks'\n" +
		"[ \"$OP_CACHE\" = false ] && echo nocache >> '" + dir + "/checks'\n" +
		"printf '%s' \"$HOME\" > '" + dir + "/home'\n" +
		"/bin/pwd -P > '" + dir + "/pwd'\n" +
		"/bin/cat > '" + dir + "/stdin'\n" +
		strings.ReplaceAll(body, "$DIR", dir) + "\n"

	if err := forkSafeWriteFile(path, []byte(script), 0o700); err != nil {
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

var field = Reference{Vault: vaultID, Item: itemID, Field: "credential"}

// A READ RUNS OP WITH BILLET'S OWN ARGUMENTS, THE TOKEN IN AN ENVIRONMENT BUILT FROM
// NOTHING, a home of its own removed after, and nothing on its standard input; and
// answers exactly what op wrote.
func TestAReadRunsOpWithNothingButWhatItNeeds(t *testing.T) {
	t.Setenv("BILLET_TEST_INHERITED", "the controller's own")

	path, dir := fakeOp(t, `printf 'v@lue\n'`)
	r := Runner{Path: path, Max: 1 << 20}

	got, err := r.Read(t.Context(), tok(t), field)
	if err != nil || string(got) != "v@lue\n" {
		t.Fatalf("Read: %q, %v", got, err)
	}

	if args := lines(t, dir+"/args"); !slices.Equal(args, []string{"read", "--no-newline", field.String()}) {
		t.Errorf("op was run with %q", args)
	}

	if checks := lines(t, dir+"/checks"); !slices.Equal(checks, []string{"token", "path", "homes", "tmp", "nocache"}) {
		t.Errorf("op's token, PATH and homes checked %q, want each the one billet gives", checks)
	}

	allowed := []string{"OP_SERVICE_ACCOUNT_TOKEN", "HOME", "PATH", "XDG_CONFIG_HOME", "TMPDIR", "LC_ALL", "OP_CACHE",
		"PWD", "SHLVL", "_"}
	for _, name := range lines(t, dir+"/names") {
		if !slices.Contains(allowed, name) {
			t.Errorf("the environment carries %s, which billet never gave it", name)
		}
	}

	home := lines(t, dir+"/home")[0]
	if !filepath.IsAbs(home) || !strings.Contains(home, "billet-op-") {
		t.Errorf("op's home is %q, want a directory of its own", home)
	}

	// OP RUNS IN ITS HOME, compared by name since the temporary directory may be
	// reached through a link (macOS's /var is /private/var).
	if pwd := lines(t, dir+"/pwd")[0]; filepath.Base(pwd) != filepath.Base(home) {
		t.Errorf("op ran in %q, want its home %q", pwd, home)
	}

	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("op's home %s is left behind: %v", home, err)
	}

	if b, err := os.ReadFile(dir + "/args"); err != nil || strings.Contains(string(b), token) {
		t.Errorf("the token is in op's arguments, or they could not be read: %v", err)
	}

	if b, err := os.ReadFile(dir + "/stdin"); err != nil || len(b) != 0 {
		t.Errorf("op's standard input held %q, %v", b, err)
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

		got, err := Runner{Path: path, Max: c.max}.Read(t.Context(), tok(t), field)
		if !errors.Is(err, c.want) || got != nil {
			t.Errorf("%s: %q, %v; want %v", name, got, err, c.want)
		}

		if err != nil && strings.Contains(err.Error(), "secret-word") {
			t.Errorf("%s: the error quotes op: %v", name, err)
		}
	}

	path, _ := fakeOp(t, `printf '1234'`)
	if got, err := (Runner{Path: path, Max: 4}).Read(t.Context(), tok(t), field); err != nil || string(got) != "1234" {
		t.Errorf("a value at the bound: %q, %v", got, err)
	}
}

// gone waits for pid to be gone, a zombie of it counted as gone.
func gone(t *testing.T, pid int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		zombie := err == nil && bytes.Contains(stat, []byte(") Z "))

		// ONLY ESRCH IS GONE: EPERM is a process that is there and another's.
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || zombie {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("op's child %d outlived its read", pid)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func childPid(t *testing.T, dir string) int {
	t.Helper()

	pid, err := strconv.Atoi(lines(t, dir+"/child")[0])
	if err != nil {
		t.Fatal(err)
	}

	return pid
}

// A READ PAST ITS TIME ENDS, and everything op started ends with it.
func TestAReadPastItsTimeEndsEverythingOpStarted(t *testing.T) {
	path, dir := fakeOp(t, `/bin/sleep 300 & echo $! > '$DIR/child'; wait`)

	start := time.Now()

	// TIME ENOUGH FOR THE FAKE TO START ITS CHILD under a loaded CI runner.
	_, err := Runner{Path: path, Max: 64, Timeout: 10 * time.Second}.Read(t.Context(), tok(t), field)
	if !errors.Is(err, ErrUnread) {
		t.Fatalf("a read past its time: %v, want ErrUnread", err)
	}

	if elapsed := time.Since(start); elapsed > 40*time.Second {
		t.Errorf("a read past its time took %s", elapsed)
	}

	gone(t, childPid(t, dir))
}

// OP EXITING WHILE SOMETHING IT LEFT STILL HOLDS ITS OUTPUT IS UNREAD: what was
// written so far may be a value cut short. What op left ends with the read, at its
// time.
func TestOpExitingWhileItsOutputIsHeldIsUnread(t *testing.T) {
	path, dir := fakeOp(t, `(/bin/sleep 300) & echo $! > '$DIR/child'; printf value; exit 0`)

	start := time.Now()

	got, err := Runner{Path: path, Max: 64, Timeout: 8 * time.Second}.Read(t.Context(), tok(t), field)
	if !errors.Is(err, ErrUnread) || got != nil {
		t.Errorf("a read whose output op left held: %q, %v; want ErrUnread", got, err)
	}

	if elapsed := time.Since(start); elapsed > 40*time.Second {
		t.Errorf("the read waited %s on what op left behind, past its time", elapsed)
	}

	gone(t, childPid(t, dir))
}

// WHAT OP LEFT THAT HOLDS NO OUTPUT ENDS WITH THE READ, and the value op wrote is
// answered whole. The helper forks its sleeper just as op exits, so on macOS a kill
// of the group can miss it, as it once did here; the runner kills again until op is
// alone, and only then answers.
func TestWhatOpLeftBehindEndsWithIt(t *testing.T) {
	path, dir := fakeOp(t, `(exec >&- 2>&-; /bin/sleep 300) & echo $! > '$DIR/child'; printf value; exit 0`)

	got, err := Runner{Path: path, Max: 64, Timeout: 30 * time.Second}.Read(t.Context(), tok(t), field)
	if err != nil || string(got) != "value" {
		t.Errorf("a read whose op left a child holding nothing: %q, %v; want what op wrote", got, err)
	}

	gone(t, childPid(t, dir))
}

// waitForPid reads the pid op wrote to path, waiting for it to be written.
func waitForPid(t *testing.T, path string) int {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		if b, err := os.ReadFile(path); err == nil && strings.HasSuffix(string(b), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}

			return pid
		}

		if time.Now().After(deadline) {
			t.Fatalf("op never wrote its pid to %s", path)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// OP LEADS A SESSION AND A GROUP OF ITS OWN: it cannot move itself into another group
// of billet's session, out of the group kill's reach.
func TestOpLeadsASessionOfItsOwn(t *testing.T) {
	// OP WAITS FOR THE TEST'S RELEASE after it says who it is, so it is there to be
	// asked however slow the test is.
	path, dir := fakeOp(t, `echo $$ > '$DIR/pid'; while [ ! -e '$DIR/release' ]; do /bin/sleep 0.05; done; printf value`)

	done := make(chan error, 1)

	go func() {
		_, err := Runner{Path: path, Max: 64, Timeout: time.Minute}.Read(t.Context(), tok(t), field)
		done <- err
	}()

	release := func() {
		if err := os.WriteFile(dir+"/release", nil, 0o600); err != nil {
			t.Error(err)
		}
	}

	pid := waitForPid(t, dir+"/pid")

	sid, sidErr := unix.Getsid(pid)
	pgid, pgidErr := unix.Getpgid(pid)

	release()

	if err := <-done; err != nil {
		t.Fatalf("Read: %v", err)
	}

	if sidErr != nil || pgidErr != nil || sid != pid || pgid != pid {
		t.Errorf("op %d is in session %d (%v) and group %d (%v), want its own of both", pid, sid, sidErr, pgid,
			pgidErr)
	}
}

// A READ THAT GIVES UP ON OP'S GROUP LEAVES OP TO A SUPERVISOR, which reaps it once
// it is alone: the read answers nothing, and op is never left unreaped.
func TestAGroupTheReadGivesUpOnIsLeftToASupervisor(t *testing.T) {
	path, dir := fakeOp(t, `echo $$ > '$DIR/pid'; printf value`)

	// THIS READ'S OWN HOOKS: it gives up on op's group once, and holds the supervisor
	// it starts as it begins, released on every path, so no other read sees them.
	var (
		calls atomic.Int32
		once  sync.Once
	)

	hold, started := make(chan struct{}), make(chan struct{})
	release := func() { once.Do(func() { close(hold) }) }

	t.Cleanup(release)

	r := Runner{Path: path, Max: 64, hooks: &hooks{
		untilAlone: func(pgid int, deadline time.Time) bool {
			if calls.Add(1) == 1 {
				return false
			}

			return killUntilAlone(pgid, deadline)
		},
		// THE SUPERVISOR'S OWN KILLING IS HELD, AND SIGNALS NOTHING: were op reaped
		// already, its group's id is no longer its own to signal.
		superviseUntilAlone: func(int, time.Time) bool {
			close(started)
			<-hold

			return true
		},
	}}

	type answer struct {
		bytes bool
		err   error
	}

	answered := make(chan answer, 1)
	k := tok(t)

	go func() {
		got, err := r.Read(t.Context(), k, field)
		answered <- answer{bytes: got != nil, err: err}
	}()

	limit := time.After(30 * time.Second)

	select {
	case a := <-answered:
		if a.bytes || !errors.Is(a.err, ErrUnread) {
			t.Fatalf("a read that gave up on op's group answered bytes %v and %v; want no bytes and ErrUnread",
				a.bytes, a.err)
		}
	case <-limit:
		t.Fatal("the read waited on its supervisor")
	}

	select {
	case <-started:
	case <-limit:
		t.Fatal("the read gave up on op's group and started no supervisor")
	}

	// STILL UNREAPED WHILE THE SUPERVISOR IS HELD: the read handed op over without
	// reaping it, which would free its group's id while the supervisor may still
	// signal it. An unreaped op, exited or not, answers a signal that sends nothing.
	pid := waitForPid(t, dir+"/pid")
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("op %d was reaped before its supervisor had it: %v", pid, err)
	}

	// A PROCESS THAT DRAINS WAITS FOR THE SUPERVISOR, and only while it runs.
	held, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	if Drain(held) {
		t.Error("Drain answered while a supervisor was still held")
	}

	stop()
	release()

	if !Drain(t.Context()) {
		t.Error("Drain did not see the supervisor finish")
	}

	// REAPED, not merely killed: a zombie still answers a signal that sends nothing,
	// and only its reap makes it ESRCH.
	deadline := time.Now().Add(10 * time.Second)

	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("op %d was never reaped after the read gave up on it", pid)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A HOME REPLACED WHILE OP RAN IS NOT THE ONE BILLET MADE: it is left where it is,
// never removed in the made one's place, and the value is withheld.
func TestAHomeReplacedWhileOpRanWithholdsTheValue(t *testing.T) {
	// THE FAKE DELETES NOTHING, and touches its home only when it is one the runner
	// made under this test's own temporary directory: were the home's isolation ever
	// lost, $HOME would be the developer's, and it is left alone.
	parent := realTempDir(t)
	t.Setenv("TMPDIR", parent)

	path, dir := fakeOp(t, `case "$HOME" in '`+parent+`'/billet-op-*) /bin/mv "$HOME" "$HOME.made" && /bin/mkdir "$HOME" ;; esac; printf value`)

	got, err := Runner{Path: path, Max: 64}.Read(t.Context(), tok(t), field)
	if !errors.Is(err, ErrUnread) || got != nil {
		t.Errorf("a read whose home was replaced: %q, %v; want ErrUnread", got, err)
	}

	home := lines(t, dir+"/home")[0]
	if filepath.Dir(home) != parent {
		t.Fatalf("op's home %s is not under the test's own directory", home)
	}

	if _, err := os.Stat(home); err != nil {
		t.Errorf("the replacement home was removed: %v", err)
	}

	if _, err := os.Stat(home + ".made"); err != nil {
		t.Errorf("the home billet made is not where the fake moved it: %v", err)
	}
}

// A VALUE OP WRITES SLOWLY, OR LARGE, IS READ WHOLE, so long as op ends within the
// read's time: what proves it whole is the output's end, never a clock.
func TestASlowOrLargeValueIsReadWhole(t *testing.T) {
	slow, _ := fakeOp(t, `printf part; /bin/sleep 2; printf ', and the rest'`)

	got, err := Runner{Path: slow, Max: 64, Timeout: 30 * time.Second}.Read(t.Context(), tok(t), field)
	if err != nil || string(got) != "part, and the rest" {
		t.Errorf("a value written over two seconds: %q, %v; want it whole", got, err)
	}

	big := make([]byte, 1<<20)
	for i := range big {
		big[i] = byte(i*7 + i/251)
	}

	src := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(src, big, 0o600); err != nil {
		t.Fatal(err)
	}

	large, _ := fakeOp(t, `/bin/cat '`+src+`'`)

	got, err = Runner{Path: large, Max: 1 << 20, Timeout: 30 * time.Second}.Read(t.Context(), tok(t), field)
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("a value of 1 MiB: %d bytes, %v; want it byte for byte", len(got), err)
	}
}

// A RUNNER THAT NAMES OP BY A RELATIVE PATH, OR BOUNDS NOTHING OR TOO MUCH, RUNS
// NOTHING, not even an op the PATH would find; and a token or a reference that is not
// one is refused before anything runs.
func TestARunnerRefusesBeforeItRuns(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)
	t.Setenv("PATH", dir)

	for name, c := range map[string]struct {
		r   Runner
		tok Token
		ref Reference
		err error
	}{
		"a relative op":     {Runner{Path: "op", Max: 64}, tok(t), field, ErrBadRunner},
		"no bound":          {Runner{Path: path}, tok(t), field, ErrBadRunner},
		"too great a bound": {Runner{Path: path, Max: maxRead + 1}, tok(t), field, ErrBadRunner},
		"no token":          {Runner{Path: path, Max: 64}, Token{}, field, ErrBadToken},
		"a bad reference":   {Runner{Path: path, Max: 64}, tok(t), Reference{Vault: "v", Item: itemID}, ErrBadReference},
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

// AN OP ANOTHER USER COULD HAVE REPLACED IS NEVER RUN: a file, or a directory above
// it, writable by others is refused before the token goes anywhere, as is one that is
// not an executable file; a directory writable by others but sticky, as /tmp is,
// lets no other user replace an entry it does not own.
func TestAnOpAnotherUserCouldReplaceIsNeverRun(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)

	writable := filepath.Join(realTempDir(t), "open")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}

	// SET AFTER CREATION: the umask would take the other bits away.
	if err := os.Chmod(writable, 0o777); err != nil {
		t.Fatal(err)
	}

	// EVERY OP HERE MARKS THAT IT RAN: a refused one must never have started.
	ran := filepath.Join(t.TempDir(), "ran")
	marking := []byte("#!/bin/sh\necho ran >> '" + ran + "'\nprintf v\n")

	inWritable := filepath.Join(writable, "op")
	if err := forkSafeWriteFile(inWritable, marking, 0o700); err != nil {
		t.Fatal(err)
	}

	sticky := filepath.Join(realTempDir(t), "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}

	inSticky := filepath.Join(sticky, "op")
	if err := forkSafeWriteFile(inSticky, []byte("#!/bin/sh\nprintf v\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	notExecutable := filepath.Join(realTempDir(t), "op")
	if err := os.WriteFile(notExecutable, marking, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, op := range map[string]string{
		"in a directory others can write": inWritable,
		"not executable":                  notExecutable,

		"absent": filepath.Join(dir, "none"),
	} {
		if got, err := (Runner{Path: op, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrUntrustedOp) ||
			got != nil {
			t.Errorf("%s: %q, %v; want ErrUntrustedOp", name, got, err)
		}
	}

	// WRITABLE BY ITS GROUP ALONE, and then by others: each is another user's to change.
	for _, mode := range []os.FileMode{0o720, 0o722} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}

		if _, err := (Runner{Path: path, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrUntrustedOp) {
			t.Errorf("an op of mode %o: %v, want ErrUntrustedOp", mode, err)
		}
	}

	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused op was started: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "args")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the op others could write was started: %v", err)
	}

	// OP'S OWN DIRECTORY STICKY is refused: another user takes op's name the moment its
	// owner replaces op. A private directory beneath a sticky one is run.
	if _, err := (Runner{Path: inSticky, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrUntrustedOp) {
		t.Errorf("an op whose own directory is sticky: %v, want ErrUntrustedOp", err)
	}

	beneath := filepath.Join(sticky, "private")
	if err := os.Mkdir(beneath, 0o700); err != nil {
		t.Fatal(err)
	}

	underSticky := filepath.Join(beneath, "op")
	if err := forkSafeWriteFile(underSticky, []byte("#!/bin/sh\nprintf v\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got, err := (Runner{Path: underSticky, Max: 64}).Read(t.Context(), tok(t), field); err != nil ||
		string(got) != "v" {
		t.Errorf("an op in a private directory beneath a sticky one: %q, %v; want it run", got, err)
	}
}

// AN OP NAMED THROUGH A LINK IS NEVER RUN, wherever the link is and whatever it
// leads to: what a link names is the link's owner's to change, so the path to run
// holds none, and the operator names op by its real path.
func TestAnOpNamedThroughALinkIsNeverRun(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)

	trusted := filepath.Join(realTempDir(t), "op")
	if err := os.Symlink(path, trusted); err != nil {
		t.Fatal(err)
	}

	open := filepath.Join(realTempDir(t), "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	inOpen := filepath.Join(open, "op")
	if err := os.Symlink(path, inOpen); err != nil {
		t.Fatal(err)
	}

	// A DIRECTORY ON THE WAY THAT IS A LINK, as macOS's /var is.
	linkedDir := filepath.Join(realTempDir(t), "linked")
	if err := os.Symlink(filepath.Dir(path), linkedDir); err != nil {
		t.Fatal(err)
	}

	for name, op := range map[string]string{
		"a link in a directory of its own":       trusted,
		"a link in a directory others can write": inOpen,
		"through a linked directory":             filepath.Join(linkedDir, "op"),
		"unclean":                                filepath.Dir(path) + "/./op",
	} {
		if got, err := (Runner{Path: op, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrUntrustedOp) ||
			got != nil {
			t.Errorf("%s: %q, %v; want ErrUntrustedOp", name, got, err)
		}
	}

	if _, err := os.Stat(dir + "/args"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an op named through a link was started: %v", err)
	}

	if got, err := (Runner{Path: path, Max: 64}).Read(t.Context(), tok(t), field); err != nil || string(got) != "v" {
		t.Errorf("the same op by its real path: %q, %v; want it run", got, err)
	}
}

// A READ THAT CANNOT SET ITSELF UP NEVER RAN OP: no home for it is ErrOpNotRun,
// never a read 1Password answered without a value.
func TestAReadThatCannotSetUpNeverRanOp(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))

	if _, err := (Runner{Path: path, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrOpNotRun) {
		t.Errorf("a read with no home for op: %v, want ErrOpNotRun", err)
	}

	if _, err := os.Stat(dir + "/args"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("op ran for a read that could not set up: %v", err)
	}
}

// A SUPERVISOR THAT ENDS WITH SOMETHING OP STARTED STILL ALIVE IS ONE DRAIN REPORTS:
// the process that drains says so, rather than exiting as if op's group were empty.
func TestDrainReportsASupervisorThatGaveUp(t *testing.T) {
	path, _ := fakeOp(t, `printf value`)

	t.Cleanup(func() { gaveUp.Store(0) })

	var calls atomic.Int32

	r := Runner{Path: path, Max: 64, hooks: &hooks{
		untilAlone: func(int, time.Time) bool {
			calls.Add(1)

			return false
		},
		superviseUntilAlone: func(int, time.Time) bool { return false },
	}}

	if _, err := r.Read(t.Context(), tok(t), field); !errors.Is(err, ErrUnread) {
		t.Fatalf("a read that gave up on op's group: %v, want ErrUnread", err)
	}

	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()

	if Drain(ctx) {
		t.Error("Drain reported everything gone after a supervisor gave up")
	}
}

// AN OP WITH A SECOND NAME IS NEVER RUN: a hard link another user made would carry
// root's file under their name.
func TestAnOpWithASecondNameIsNeverRun(t *testing.T) {
	path, dir := fakeOp(t, `printf v`)

	if err := os.Link(path, filepath.Join(realTempDir(t), "second")); err != nil {
		t.Fatal(err)
	}

	if got, err := (Runner{Path: path, Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err, ErrUntrustedOp) ||
		got != nil {
		t.Errorf("an op with two names: %q, %v; want ErrUntrustedOp", got, err)
	}

	if _, err := os.Stat(dir + "/args"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an op with two names was started: %v", err)
	}
}

// OP'S HOME IS NEVER MADE WHERE ANOTHER USER COULD RENAME IT: a temporary directory
// others may write, and that is not sticky, could have the home replaced between its
// making and its removal, so nothing is made there; a sticky one is used.
func TestOpsHomeIsNeverMadeWhereAnotherUserCouldReplaceIt(t *testing.T) {
	open := filepath.Join(realTempDir(t), "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMPDIR", open)

	if h, err := newHome(); !errors.Is(err, ErrOpNotRun) || h != nil {
		t.Errorf("a home under a directory others may write: %v, %v; want ErrOpNotRun", h, err)
	}

	// NOR BENEATH A DIRECTORY ANOTHER USER COULD RENAME IT IN, however private the parent.
	private := filepath.Join(open, "private")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMPDIR", private)

	if h, err := newHome(); !errors.Is(err, ErrOpNotRun) || h != nil {
		t.Errorf("a home beneath a directory others may write: %v, %v; want ErrOpNotRun", h, err)
	}

	t.Setenv("TMPDIR", open)

	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}

	h, err := newHome()
	if err != nil {
		t.Fatalf("a home under a sticky directory: %v", err)
	}

	if err := h.remove(); err != nil {
		t.Errorf("remove: %v", err)
	}
}
