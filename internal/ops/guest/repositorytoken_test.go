package guest

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestsecrets"
)

const pushToken = "ghs_PUSH-TOKEN-DO-NOT-LEAK"

// tokenDocument is a repository token's document for acme/widgets, as the receiver holds
// it.
func tokenDocument(t *testing.T, expires time.Time) string {
	t.Helper()

	doc, err := agentauth.RepositoryToken{Repository: "acme/widgets", Token: pushToken, Expiration: expires}.Document()
	if err != nil {
		t.Fatal(err)
	}

	return doc
}

// tokenHeld is a secrets store holding a repository token for acme/widgets, as the
// receiver writes one: its root, for --secrets.
func tokenHeld(t *testing.T, expires time.Time) string {
	t.Helper()

	return holding(t, []byte(tokenDocument(t, expires)))
}

// holding is a secrets store whose token's path holds raw.
func holding(t *testing.T, raw []byte) string {
	t.Helper()

	root := t.TempDir()
	path := guestsecrets.TokenPath(root)

	if err := os.MkdirAll(filepath.Dir(path), 0o711); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, raw, 0o400); err != nil {
		t.Fatal(err)
	}

	return root
}

// unreadable is a secrets store whose token cannot be read at all: its path is a
// directory, which the helper refuses, so a helper that answers without an error never read
// it.
func unreadable(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(guestsecrets.TokenPath(root), 0o700); err != nil {
		t.Fatal(err)
	}

	return root
}

func runHelper(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()

	env, stdout, stderr := testEnv()
	env.Stdin = strings.NewReader(stdin)

	err := Run(t.Context(), env, append([]string{"repository-token"}, args...))

	return stdout.String(), stderr.String(), err
}

// GIT GETS THE TOKEN FOR ITS REPOSITORY ON GITHUB, AND NOTHING ELSE ANYWHERE.
func TestGitIsAnsweredWithTheTokenForTheRepository(t *testing.T) {
	t.Parallel()

	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	root := tokenHeld(t, expires)

	stdout, stderr, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n\n",
		"--secrets", root, "get")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	want := "username=x-access-token\npassword=" + pushToken + "\npassword_expiry_utc=" +
		strconv.FormatInt(expires.Unix(), 10) + "\n"
	if stdout != want || stderr != "" {
		t.Errorf("stdout %q, stderr %q; want stdout %q", stdout, stderr, want)
	}

	// WITHOUT A PATH git is asking for every repository on github.com alike, so it
	// gets nothing, and is told how to name the repository (credential.useHttpPath).
	for name, stdin := range map[string]string{
		"no path":       "protocol=https\nhost=github.com\n",
		"an empty path": "protocol=https\nhost=github.com\npath=\n",
	} {
		stdout, _, err = runHelper(t, stdin, "--secrets", root, "get")
		if stdout != "" || err == nil || !strings.Contains(err.Error(), "useHttpPath") {
			t.Errorf("%s: answered %q, %v; want nothing and the setting named", name, stdout, err)
		}
	}
}

// ANYWHERE ELSE IS ANSWERED WITH NOTHING, so git asks its next helper.
func TestAnotherHostOrRepositoryIsAnsweredWithNothing(t *testing.T) {
	t.Parallel()

	root := tokenHeld(t, time.Now().Add(time.Hour))

	for name, stdin := range map[string]string{
		"another host":             "protocol=https\nhost=gitlab.com\n",
		"a lookalike host":         "protocol=https\nhost=github.com.evil.example\n",
		"a port":                   "protocol=https\nhost=github.com:8443\n",
		"plain http":               "protocol=http\nhost=github.com\n",
		"another repository":       "protocol=https\nhost=github.com\npath=acme/gadgets.git\n",
		"another account's name":   "protocol=https\nhost=github.com\nusername=mallory\n",
		"a repository in its path": "protocol=https\nhost=github.com\npath=acme/widgets-fork\n",
		"a whole url beside":       "protocol=https\nhost=github.com\npath=acme/widgets.git\nurl=https://evil.example/x\n",
		"a whole url alone":        "url=https://github.com/acme/widgets.git\n",
	} {
		stdout, _, err := runHelper(t, stdin, "--secrets", root, "get")
		if err != nil || stdout != "" {
			t.Errorf("%s: answered %q, %v; want nothing", name, stdout, err)
		}
	}
}

// A REQUEST FOR ANOTHER HOST NEVER READS THE TOKEN AT ALL, and neither does a store or an
// erase: each is answered from a store whose token cannot be read.
func TestTheTokenIsReadOnlyForGitHub(t *testing.T) {
	t.Parallel()

	root := unreadable(t)

	for _, tc := range []struct {
		stdin string
		args  []string
	}{
		{"protocol=https\nhost=gitlab.com\n", []string{"get"}},
		{"protocol=https\nhost=github.com\npassword=x\n", []string{"store"}},
		{"protocol=https\nhost=github.com\n", []string{"erase"}},
	} {
		if _, _, err := runHelper(t, tc.stdin, append([]string{"--secrets", root}, tc.args...)...); err != nil {
			t.Errorf("%v: %v", tc.args, err)
		}
	}

	// THE STORE IS UNREADABLE INDEED: a request it would answer is refused.
	if _, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets\n", "--secrets", root,
		"get"); err == nil || errors.Is(err, errNoRepositoryToken) {
		t.Fatalf("a request for the repository read an unreadable token: %v", err)
	}
}

func TestAnExpiredTokenIsNeverHandedToGit(t *testing.T) {
	t.Parallel()

	root := tokenHeld(t, time.Now().Add(-time.Minute))

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets\n", "--secrets", root, "get")
	if err == nil || stdout != "" || !strings.Contains(err.Error(), "has expired") {
		t.Errorf("an expired token: %q, %v", stdout, err)
	}

	stdout, _, err = runHelper(t, "", "--secrets", root, "--format", "token")
	if err == nil || stdout != "" {
		t.Errorf("an expired token printed bare: %q, %v", stdout, err)
	}
}

// A GUEST GIVEN NO TOKEN (a workspace before #1001) TELLS GIT TO QUIT, so neither
// another helper nor the terminal answers for the repository, and prints no bare token.
// A token that could not be read is not "no token": it tells git nothing.
func TestAGuestGivenNoTokenRefusesRatherThanPassesOn(t *testing.T) {
	t.Parallel()

	for name, root := range map[string]string{
		"a store holding none": t.TempDir(),
		"no store at all":      filepath.Join(t.TempDir(), "never-mounted"),
	} {
		stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n", "--secrets", root,
			"get")
		if !errors.Is(err, errNoRepositoryToken) || stdout != "quit=1\n" {
			t.Errorf("%s: get with no token: %q, %v; want quit=1 and errNoRepositoryToken", name, stdout, err)
		}

		stdout, _, err = runHelper(t, "", "--secrets", root, "--format", "token")
		if !errors.Is(err, errNoRepositoryToken) || stdout != "" {
			t.Errorf("%s: a bare token with none: %q, %v; want nothing and errNoRepositoryToken", name, stdout, err)
		}
	}

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n", "--secrets",
		unreadable(t), "get")
	if err == nil || errors.Is(err, errNoRepositoryToken) || stdout != "" {
		t.Errorf("get of a token that could not be read: %q, %v; want an error and nothing", stdout, err)
	}
}

// WHAT IS AT THE TOKEN'S PATH IS READ ONLY AS THE RECEIVER WRITES IT: a link, a FIFO, a
// document past its bound or one that is not a token is refused, never followed, waited on
// or quoted.
func TestOnlyATokenTheReceiverWroteIsRead(t *testing.T) {
	t.Parallel()

	link := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(guestsecrets.TokenPath(link)), 0o711); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(guestsecrets.TokenPath(tokenHeld(t, time.Now().Add(time.Hour))),
		guestsecrets.TokenPath(link)); err != nil {
		t.Fatal(err)
	}

	fifo := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(guestsecrets.TokenPath(fifo)), 0o711); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Mkfifo(guestsecrets.TokenPath(fifo), 0o600); err != nil {
		t.Fatal(err)
	}

	// unread is the read's own refusal: a link, a FIFO or a file past the bound is refused by
	// the read, never by a parse that happens to fail on what it read.
	const unread = "could not be read as the file its receiver wrote"

	for name, c := range map[string]struct {
		root, clause string
	}{
		"a link to a token":    {link, unread},
		"a FIFO":               {fifo, unread},
		"past the bound":       {holding(t, []byte(strings.Repeat("x", maxHeldToken+1))), unread},
		"zeros":                {holding(t, make([]byte, 200)), ""},
		"not a token, secrets": {holding(t, []byte(`{"repository":"acme/widgets","token":"SECRET-BYTES"}`)), ""},
	} {
		root := c.root

		done := make(chan struct{})

		var (
			stdout string
			err    error
		)

		go func() {
			defer close(done)

			stdout, _, err = runHelper(t, "protocol=https\nhost=github.com\npath=acme/widgets.git\n", "--secrets",
				root, "get")
		}()

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the helper waited on what is at the token's path", name)
		}

		if err == nil || errors.Is(err, errNoRepositoryToken) || stdout != "" ||
			(c.clause != "" && !strings.Contains(err.Error(), c.clause)) {
			t.Errorf("%s: answered %q, %v; want a refusal and nothing", name, stdout, err)

			continue
		}

		if strings.Contains(err.Error(), "SECRET-BYTES") || strings.Contains(err.Error(), pushToken) {
			t.Errorf("%s: the refusal quotes what the file holds: %v", name, err)
		}
	}
}

func TestTheBareTokenIsPrintedForAnEnvironment(t *testing.T) {
	t.Parallel()

	root := tokenHeld(t, time.Now().Add(time.Hour))

	stdout, stderr, err := runHelper(t, "", "--secrets", root, "--format", "token")
	if err != nil || stdout != pushToken+"\n" || stderr != "" {
		t.Errorf("stdout %q, stderr %q, %v", stdout, stderr, err)
	}
}

// WHAT GIT SENT IS NEVER QUOTED, and a helper run without its operation, or with
// one git never sends, is refused.
func TestTheHelperRefusesWhatGitNeverSends(t *testing.T) {
	t.Parallel()

	root := tokenHeld(t, time.Now().Add(time.Hour))

	for name, tc := range map[string]struct {
		stdin string
		args  []string
	}{
		"no operation":             {"", []string{}},
		"an unknown operation":     {"", []string{"fill"}},
		"two operations":           {"", []string{"get", "get"}},
		"an operation for a token": {"", []string{"--format", "token", "get"}},
		"a line without =":         {"protocol=https\nSECRET-LINE\n", []string{"get"}},
		"a carriage return":        {"protocol=https\r\nhost=github.com\r\npath=acme/widgets\r\n", []string{"get"}},
		// THE BOUND IS ON THE BYTES, NOT THE LINES: a description cut short by it is
		// refused whole, never answered as far as it got.
		"a host line past the bound": {"protocol=https\nhost=github.com\npath=acme/widgets\n" +
			strings.Repeat("x=\n", 6<<10) + "host=evil.example\n", []string{"get"}},
		"a description too long": {"protocol=https\nhost=github.com\npath=" + strings.Repeat("a", 20<<10) + "\n",
			[]string{"get"}},
		"an unknown format": {"", []string{"--format", "netrc"}},
	} {
		stdout, _, err := runHelper(t, tc.stdin, append([]string{"--secrets", root}, tc.args...)...)
		if err == nil || stdout != "" {
			t.Errorf("%s: %q, %v; want a refusal and no output", name, stdout, err)

			continue
		}

		if strings.Contains(err.Error(), "SECRET-LINE") {
			t.Errorf("%s: the refusal quotes what git sent: %v", name, err)
		}
	}
}

// A REQUEST THAT NAMES NO REPOSITORY IS TOLD HOW TO SET THE CLIENT UP without the token
// being read, so a guest whose token cannot be read hears it.
func TestARequestWithNoPathIsToldWithoutReadingTheToken(t *testing.T) {
	t.Parallel()

	stdout, _, err := runHelper(t, "protocol=https\nhost=github.com\n", "--secrets", unreadable(t), "get")
	if stdout != "" || err == nil || !strings.Contains(err.Error(), "useHttpPath") {
		t.Errorf("a request with no path: %q, %v", stdout, err)
	}
}

// THE RECEIVER HOLDS ONLY A DOCUMENT ITS HELPER WOULD READ: one the rules refuse is refused
// by them, never handed to the store, and one they take is the store's to hold.
func TestTheReceiverHoldsOnlyATokenItsHelperWouldRead(t *testing.T) {
	t.Parallel()

	var handed [][]byte

	hold := holdToken(func(doc []byte) guestsecrets.TokenAnswer {
		handed = append(handed, append([]byte(nil), doc...))

		return guestsecrets.TokenAnswer{Outcome: guestsecrets.Held}
	})

	for name, doc := range map[string]string{
		"not json":            "SECRET-BYTES",
		"no expiry":           `{"repository":"acme/widgets","token":"SECRET-BYTES"}`,
		"another field":       `{"repository":"acme/widgets","token":"x","expiration":"2026-12-03T10:00:00Z","url":"u"}`,
		"a token with spaces": `{"repository":"acme/widgets","token":"a b","expiration":"2026-12-03T10:00:00Z"}`,
		"a repository path":   `{"repository":"acme/widgets/x","token":"x","expiration":"2026-12-03T10:00:00Z"}`,
	} {
		if got := hold([]byte(doc)); got != (guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused,
			Reason: guestsecrets.TokenReasonRules}) {
			t.Errorf("%s: answered %+v, want refused by the rules", name, got)
		}
	}

	if len(handed) != 0 {
		t.Fatalf("the store was handed %d documents the rules refuse", len(handed))
	}

	doc := tokenDocument(t, time.Now().Add(time.Hour))
	if got := hold([]byte(doc)); got.Outcome != guestsecrets.Held || len(handed) != 1 || string(handed[0]) != doc {
		t.Errorf("a token the helper reads answered %+v, the store handed %d", got, len(handed))
	}
}

// THE LARGEST TOKEN AGENTAUTH TAKES FITS EVERY BOUND IT CROSSES: its document, whatever
// its bytes, is within what the receiver takes and the helper reads, and parses back.
func TestTheLargestTokenFitsEveryBoundItCrosses(t *testing.T) {
	t.Parallel()

	for _, b := range []string{`"`, `\`, `<`, `&`, "x"} {
		tok := agentauth.RepositoryToken{Repository: "a" + strings.Repeat("b", 38) + "/" + strings.Repeat("c", 100),
			Token: agentauth.Secret(strings.Repeat(b, 4096)), Expiration: time.Now().Add(time.Hour)}

		doc, err := tok.Document()
		if err != nil {
			t.Fatalf("%q: %v", b, err)
		}

		if len(doc) > guestsecrets.MaxTokenDocument || len(doc) > maxHeldToken {
			t.Errorf("a token of %q encodes to %d bytes, past the %d the receiver takes", b, len(doc),
				guestsecrets.MaxTokenDocument)
		}

		if back, err := agentauth.ParseRepositoryToken(doc); err != nil || back.Token.Reveal() != tok.Token.Reveal() {
			t.Errorf("a token of %q does not parse back: %v", b, err)
		}
	}
}

// A READ THE RECEIVER'S REPLACEMENT CROSSED IS READ AGAIN, ONCE: one that met the old
// file's zeros, its closed directory or its file removed, and an absence read twice is the
// answer that none is held.
func TestATokenReadThatCrossedItsReplacementIsReadAgainOnce(t *testing.T) {
	t.Parallel()

	doc := []byte(tokenDocument(t, time.Now().Add(time.Hour)))

	for name, first := range map[string]struct {
		raw []byte
		err error
	}{
		"the old file's zeros":       {raw: make([]byte, len(doc))},
		"its closed directory":       {err: os.ErrPermission},
		"its file removed":           {err: os.ErrNotExist},
		"a document cut mid-replace": {raw: doc[:len(doc)/2]},
	} {
		reads := 0

		tok, err := heldToken("path", func(string) ([]byte, error) {
			reads++
			if reads == 1 {
				return append([]byte(nil), first.raw...), first.err
			}

			return append([]byte(nil), doc...), nil
		})
		if err != nil || tok.Token.Reveal() != pushToken || reads != 2 {
			t.Errorf("%s: read %d times, %v; want the token on the second read", name, reads, err)
		}
	}

	reads := 0

	if _, err := heldToken("path", func(string) ([]byte, error) {
		reads++

		return make([]byte, 8), nil
	}); err == nil || reads != 2 {
		t.Errorf("a token that never reads answered %v after %d reads, want a refusal after 2", err, reads)
	}

	reads = 0

	if _, err := heldToken("path", func(string) ([]byte, error) {
		reads++

		return nil, os.ErrNotExist
	}); !errors.Is(err, os.ErrNotExist) || reads != 2 {
		t.Errorf("an absent token answered %v after %d reads, want the absence read twice", err, reads)
	}

	// ONE ABSENCE BESIDE A READ THAT COULD NOT TELL, in either order, is never the answer
	// that none is held.
	for name, answers := range map[string][2]error{
		"refused, then absent": {os.ErrPermission, os.ErrNotExist},
		"absent, then refused": {os.ErrNotExist, os.ErrPermission},
	} {
		reads = 0

		_, err := heldToken("path", func(string) ([]byte, error) {
			reads++

			return nil, answers[reads-1]
		})
		if err == nil || errors.Is(err, os.ErrNotExist) || reads != 2 {
			t.Errorf("%s: answered %v after %d reads, want could-not-tell, never an absence", name, err, reads)
		}
	}

	reads = 0

	if _, err := heldToken("path", func(string) ([]byte, error) {
		reads++
		if reads == 1 {
			return make([]byte, 8), nil
		}

		return nil, os.ErrNotExist
	}); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("zeros then an absence answered %v, want could-not-tell, never an absence", err)
	}
}
