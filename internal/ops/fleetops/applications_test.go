package fleetops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
)

// acmeOwner resolves acme to its GitHub id, and refuses anybody else as GitHub
// knowing no such account.
func acmeOwner(_ context.Context, _ *config.Config, login string) (github.Account, error) {
	if login != "acme" {
		return github.Account{}, github.ErrNoAccount
	}

	return github.Account{ID: 4242, Login: "acme", Type: github.OwnerOrganization}, nil
}

// appsEnv is an env whose stdout, stderr and stdin a test reads and writes.
func appsEnv(stdin string) (cli.Env, *bytes.Buffer, *bytes.Buffer) {
	var out, errs bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: &errs, Stdin: strings.NewReader(stdin), Getenv: os.Getenv}, &out, &errs
}

// apps runs `billet applications` with args against cfg, failing the test on an
// error, and answers what it printed.
func apps(t *testing.T, cfg, stdin string, args ...string) (string, string) {
	t.Helper()

	env, out, errs := appsEnv(stdin)
	if err := runApplications(t.Context(), env, append(args, "--config", cfg), acmeOwner); err != nil {
		t.Fatalf("billet applications %s: %v\n%s", strings.Join(args, " "), err, errs)
	}

	return out.String(), errs.String()
}

// appsErr runs `billet applications` with args and answers its error.
func appsErr(t *testing.T, cfg, stdin string, args ...string) error {
	t.Helper()

	env, _, _ := appsEnv(stdin)

	return runApplications(t.Context(), env, append(args, "--config", cfg), acmeOwner)
}

// ledgerOf opens the ledger at cfg for a test to read what a command wrote.
func ledgerOf(t *testing.T, cfg string) *alloc.Allocator {
	t.Helper()

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(closeDB)

	return a
}

// AN OPERATOR REGISTERS AN APPLICATION OWNED BY A SERVED ACCOUNT BY GITHUB'S ID,
// MAKES IT A KEY SHOWN ONCE, and the ledger keeps only the key's hash; the key is
// listed by its prefix, never in full.
func TestAnOperatorRegistersAnApplicationAndMakesItAKey(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())

	out, _ := apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme", "--concurrent-sessions", "8",
		"--json")
	var created applicationJSON
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if created.Name != "backend" || created.OwnerID != 4242 || created.OwnerType != "Organization" ||
		created.ConcurrentSessions != 8 || created.Contexts != config.DefaultApplicationQuotas.Contexts {
		t.Fatalf("registered %+v", created)
	}

	if err := appsErr(t, cfg, "", "create", "--name", "other", "--owner", "globex"); !errors.Is(err,
		github.ErrNoAccount) {
		t.Errorf("an owner GitHub does not know: %v", err)
	}
	if err := appsErr(t, cfg, "", "create", "--name", "greedy", "--owner", "acme", "--concurrent-sessions",
		"1001"); err == nil || !strings.Contains(err.Error(), "ceiling") {
		t.Errorf("past the ceiling: %v", err)
	}

	key, notes := apps(t, cfg, "", "keys", "create", "backend", "--scopes", "events:read,browser:sessions",
		"--label", "production")
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, webauth.ApplicationKeyPrefix) || strings.Contains(key, "\n") {
		t.Fatalf("stdout carried %q; want the key alone", key)
	}
	if !strings.Contains(notes, "shown once") || strings.Contains(notes, key) {
		t.Errorf("stderr said %q; want the warning and never the key", notes)
	}

	a := ledgerOf(t, cfg)
	k, err := a.ApplicationKeyByHash(t.Context(), webauth.Secret(key).Hash())
	if err != nil || k.ApplicationID != created.ID || strings.Join(k.Scopes, " ") != "browser:sessions events:read" ||
		k.Label != "production" || k.Prefix != webauth.KeyDisplayPrefix(webauth.Secret(key)) {
		t.Fatalf("the ledger holds %+v, %v", k, err)
	}

	listed, _ := apps(t, cfg, "", "keys", "list", created.ID)
	if strings.Contains(listed, key) || !strings.Contains(listed, k.Prefix) || !strings.Contains(listed, "standing") {
		t.Errorf("keys list printed:\n%s", listed)
	}
	shown, _ := apps(t, cfg, "", "show", "backend")
	if strings.Contains(shown, key) || !strings.Contains(shown, "key_created") ||
		!strings.Contains(shown, "application_created") {
		t.Errorf("show printed:\n%s", shown)
	}

	if err := appsErr(t, cfg, "", "keys", "create", "backend", "--scopes", "workspaces"); err == nil ||
		!strings.Contains(err.Error(), "not a scope a key may carry") {
		t.Error("a key with a scope no application's key carries was made")
	}
}

// A KEY IS REVOKED BY ITS ID, ITS LISTED PREFIX OR ITSELF ON STDIN, never as an
// argument, and once.
func TestAnOperatorRevokesAKeyWithoutNamingItInArgv(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	newKey := func() string {
		t.Helper()
		key, _ := apps(t, cfg, "", "keys", "create", "backend", "--scopes", "browser:sessions")

		return strings.TrimSpace(key)
	}
	a := ledgerOf(t, cfg)
	revoked := func(key string) bool {
		t.Helper()
		k, err := a.ApplicationKeyByHash(t.Context(), webauth.Secret(key).Hash())
		if err != nil {
			t.Fatal(err)
		}

		return !k.RevokedAt.IsZero()
	}

	whole := newKey()
	if err := appsErr(t, cfg, "", "keys", "revoke", whole); err == nil || !strings.Contains(err.Error(),
		"never given as an argument") || revoked(whole) {
		t.Errorf("a whole key as an argument: %v, revoked %v", err, revoked(whole))
	}
	apps(t, cfg, whole+"\n", "keys", "revoke", "--stdin")
	if !revoked(whole) {
		t.Error("the key piped to --stdin was not revoked")
	}
	if err := appsErr(t, cfg, whole+"\n", "keys", "revoke", "--stdin"); err == nil ||
		!strings.Contains(err.Error(), "had already been revoked") {
		t.Error("a second revocation of one key succeeded")
	}

	byPrefix := newKey()
	apps(t, cfg, "", "keys", "revoke", webauth.KeyDisplayPrefix(webauth.Secret(byPrefix)))
	if !revoked(byPrefix) {
		t.Error("the key named by its prefix was not revoked")
	}

	byID := newKey()
	k, err := a.ApplicationKeyByHash(t.Context(), webauth.Secret(byID).Hash())
	if err != nil {
		t.Fatal(err)
	}
	apps(t, cfg, "", "keys", "revoke", k.ID[:10])
	if !revoked(byID) {
		t.Error("the key named by its id's start was not revoked")
	}

	// A NAME TOO SHORT TO BE AN ID'S PREFIX names nothing, though a standing key's id
	// starts with it.
	short := newKey()
	sk, err := a.ApplicationKeyByHash(t.Context(), webauth.Secret(short).Hash())
	if err != nil {
		t.Fatal(err)
	}
	if err := appsErr(t, cfg, "", "keys", "revoke", sk.ID[:4]); err == nil ||
		!strings.Contains(err.Error(), "is not a key's id, a prefix of") || revoked(short) {
		t.Errorf("four digits of an id: %v, revoked %v", err, revoked(short))
	}

	// A WHOLE KEY ANYWHERE IN THE ARGUMENTS is refused before anything is parsed,
	// quoted or kept: as a stray argument, and as a label.
	for _, args := range [][]string{
		{"keys", "revoke", sk.ID, short},
		{"keys", "create", "backend", "--scopes", "browser:sessions", "--label", "the key is " + short},
	} {
		err := appsErr(t, cfg, "", args...)
		if err == nil || strings.Contains(err.Error(), short) ||
			!strings.Contains(err.Error(), "never given as an argument") {
			t.Errorf("%v: %v", args[:2], err)
		}
	}
	if revoked(short) {
		t.Error("a command refused for a whole key in its arguments revoked it")
	}

	// A KEY PASTED WITHOUT ITS PREFIX is refused as no name, and not quoted back.
	bare := strings.TrimPrefix(short, webauth.ApplicationKeyPrefix)
	if err := appsErr(t, cfg, "", "keys", "revoke", bare); err == nil || strings.Contains(err.Error(), bare) ||
		strings.Contains(err.Error(), strings.ToLower(bare)) {
		t.Errorf("a key without its prefix: %v", err)
	}

	// WHAT ONLY LOOKS LIKE THE START OF A KEY IS AN ORDINARY ARGUMENT.
	if _, notes := apps(t, cfg, "", "keys", "create", "backend", "--scopes", "browser:sessions", "--label",
		"bak_production"); !strings.Contains(notes, "Made key") {
		t.Errorf("a label beginning bak_ was refused: %q", notes)
	}
}

// A REVOKE'S PARSER QUOTES NOTHING IT WAS GIVEN, on stdout, on stderr or in its
// error: a key pasted without its prefix can begin with a dash and read as a flag,
// or follow an id as a second argument; and a listed prefix holding anything but a
// key's characters is no name.
func TestARevokeQuotesNothingItCannotPlace(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	const bare = "-QmZp3xK9vT2wLr8NcY5hJd7Gs1Fa4Eo6Ui0Wb2Xq9Rk" // a key's 43 characters, without bak_

	for _, args := range [][]string{
		{"keys", "revoke", bare},
		{"keys", "revoke", "0123abcd", bare[1:]},
		{"keys", "revoke", "--stdin", bare[1:]},
		{"keys", "revoke", "bak_ab\ncdefg"},
		{"keys", "revoke", "bak_ab\x1b[0mfg"},
	} {
		env, out, errs := appsEnv("")
		err := runApplications(t.Context(), env, append(args, "--config", cfg), acmeOwner)
		said := out.String() + errs.String()
		if err != nil {
			said += err.Error()
		}
		switch {
		case err == nil:
			t.Errorf("%q: taken", args[2:])
		case strings.Contains(said, bare[1:]), strings.Contains(said, "\n"+"cdefg"), strings.Contains(said, "\x1b"):
			t.Errorf("%q: quoted back: %q", args[2:], said)
		}
	}
}

// A KEY GIVEN AS A FLAG'S VALUE IS REFUSED BEFORE ANY PARSER OR CONFIG READ CAN
// QUOTE IT, and the refusal says why; a name of a key's length that is no key's
// encoding is not taken for one.
func TestABareKeyAsAFlagsValueIsRefusedUnquoted(t *testing.T) {
	t.Parallel()

	const key = "QmZp3xK9vT2wLr8NcY5hJd7Gs1Fa4Eo6Ui0Wb2Xq9Rk" // a key's 43 characters, without bak_
	for _, args := range [][]string{
		{"keys", "revoke", "--stdin", "--config", key},
		{"keys", "revoke", "--stdin", "--config=" + key},
		{"list", "--config", key},
	} {
		env, out, errs := appsEnv("")
		err := runApplications(t.Context(), env, args, acmeOwner)
		said := out.String() + errs.String()
		if err != nil {
			said += err.Error()
		}
		if err == nil || !strings.Contains(err.Error(), "looks like an application key") || strings.Contains(said, key) {
			t.Errorf("%q: %v; said %q", args, err, said)
		}
	}

	const name = "production-customer-browser-session-backend"
	if len(name) != len(key) {
		t.Fatalf("the name is %d characters, not a key's %d", len(name), len(key))
	}
	if isBareKey(name) || isBareKey("--name="+name) {
		t.Errorf("%q, which no key encodes as, was taken for one", name)
	}
	if !isBareKey(key) || !isBareKey("--config="+key) {
		t.Errorf("a bare key was not recognised")
	}
}

// A NAME SHAPED AS AN ID IS REFUSED BEFORE GITHUB IS ASKED ANYTHING.
func TestAnIDShapedNameAsksGitHubNothing(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())

	asked := 0
	resolve := func(ctx context.Context, cfg *config.Config, login string) (github.Account, error) {
		asked++

		return acmeOwner(ctx, cfg, login)
	}
	env, _, _ := appsEnv("")
	err := runApplications(t.Context(), env, []string{"create", "--name", strings.Repeat("ab", 16), "--owner",
		"acme", "--config", cfg}, resolve)
	if err == nil || !strings.Contains(err.Error(), "not 32 hexadecimal digits") || asked != 0 {
		t.Errorf("an id-shaped name: %v, GitHub asked %d times", err, asked)
	}
}

// failingWriter is a stdout whose every write fails, as a full disk's does.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// A KEY THAT COULD NOT BE WRITTEN OUT IS NAMED FOR ITS REVOCATION, and the command
// fails: billet keeps no copy of it. A given expiry is a real one.
func TestAKeyIsNeverMadeSilentlyLostOrForever(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	var errs bytes.Buffer
	env := cli.Env{Stdout: failingWriter{}, Stderr: &errs, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	err := runApplications(t.Context(), env, []string{"keys", "create", "backend", "--scopes", "browser:sessions",
		"--config", cfg}, acmeOwner)
	if err == nil || !strings.Contains(err.Error(), "could not be written out") {
		t.Fatalf("a key whose write failed: %v", err)
	}
	keys := mustKeys(t, cfg)
	if len(keys) != 1 || !strings.Contains(err.Error(), "keys revoke "+keys[0].ID) {
		t.Errorf("the failure %v does not name the one key made, %v", err, keys)
	}
	// SAID ON STDERR BEFORE STDOUT WAS TOUCHED, which a closed pipe can end the
	// process at before any error is returned.
	if len(keys) == 1 && !strings.Contains(errs.String(), "keys revoke "+keys[0].ID) {
		t.Errorf("stderr did not name the key made before stdout was written: %q", errs.String())
	}

	for _, bad := range []string{"0s", "-1h", "43801h"} {
		if err := appsErr(t, cfg, "", "keys", "create", "backend", "--scopes", "browser:sessions", "--expires-in",
			bad); err == nil || !strings.Contains(err.Error(), "more than 0") {
			t.Errorf("--expires-in %s: %v", bad, err)
		}
	}
	if n := len(mustKeys(t, cfg)); n != 1 {
		t.Errorf("refused expiries made keys: %d in all", n)
	}
}

// mustKeys is the keys of the application named backend.
func mustKeys(t *testing.T, cfg string) []alloc.ApplicationKey {
	t.Helper()

	a := ledgerOf(t, cfg)
	app, err := a.ApplicationNamed(t.Context(), "backend")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := a.ApplicationKeys(t.Context(), app.ID, 100)
	if err != nil {
		t.Fatal(err)
	}

	return keys
}

// THE CONFIGURATION'S DEFAULTS AND CEILINGS ARE WHAT THE COMMANDS HOLD QUOTAS TO,
// and an edge taking keys is not told it takes none.
func TestTheCommandsHoldQuotasToTheConfiguration(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	body, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const anchor = "  max_memory: 32GiB\n"
	if !bytes.Contains(body, []byte(anchor)) {
		t.Fatal("the jobs config has changed, so this edit tests nothing")
	}
	edge := anchor + `  edge:
    listen: 127.0.0.1:18443
    public_url: http://127.0.0.1:18443
    oidc:
      - name: corp
        issuer: https://idp.example.com
        audience: billet
        grant: {owners: [acme]}
    applications:
      defaults: {concurrent_sessions: 3}
      ceilings: {concurrent_sessions: 4}
`
	if err := os.WriteFile(cfg, bytes.Replace(body, []byte(anchor), []byte(edge), 1), 0o600); err != nil {
		t.Fatal(err)
	}

	_, notes := apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")
	if strings.Contains(notes, "takes no application") {
		t.Errorf("an edge taking keys was said to take none: %q", notes)
	}
	app, err := ledgerOf(t, cfg).ApplicationNamed(t.Context(), "backend")
	if err != nil || app.Quotas.ConcurrentSessions != 3 {
		t.Fatalf("registered with %+v, %v; want the configured default of 3", app.Quotas, err)
	}

	if err := appsErr(t, cfg, "", "quota", "backend", "--concurrent-sessions", "5"); err == nil ||
		!strings.Contains(err.Error(), "ceiling of 4") {
		t.Errorf("past the configured ceiling: %v", err)
	}
	apps(t, cfg, "", "quota", "backend", "--concurrent-sessions", "4")
}

// QUOTAS ARE RAISED WITHIN THE CEILING, and a removal ends the application and
// every key of it at once.
func TestAnOperatorSetsQuotasAndRemovesAnApplication(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")
	key, _ := apps(t, cfg, "", "keys", "create", "backend", "--scopes", "browser:sessions")
	key = strings.TrimSpace(key)

	apps(t, cfg, "", "quota", "backend", "--sessions-per-minute", "120")
	a := ledgerOf(t, cfg)
	app, err := a.ApplicationNamed(t.Context(), "backend")
	if err != nil || app.Quotas.SessionsPerMinute != 120 ||
		app.Quotas.ConcurrentSessions != config.DefaultApplicationQuotas.ConcurrentSessions {
		t.Fatalf("after the change: %+v, %v", app.Quotas, err)
	}
	if err := appsErr(t, cfg, "", "quota", "backend"); err == nil || !strings.Contains(err.Error(), "give --contexts") {
		t.Error("a quota change naming no quota succeeded")
	}
	if err := appsErr(t, cfg, "", "quota", "backend", "--sessions-per-minute", "601"); err == nil ||
		!strings.Contains(err.Error(), "ceiling") {
		t.Error("a quota past its ceiling was set")
	}

	out, _ := apps(t, cfg, "", "remove", "backend")
	if !strings.Contains(out, "revoked its 1 keys not yet revoked") {
		t.Errorf("remove said %q", out)
	}
	k, err := a.ApplicationKeyByHash(t.Context(), webauth.Secret(key).Hash())
	if err != nil || k.RevokedAt.IsZero() || k.RevokedReason != alloc.ApplicationKeyApplicationRemoved {
		t.Errorf("the key after its application's removal: %+v, %v", k, err)
	}
	if err := appsErr(t, cfg, "", "keys", "create", app.ID, "--scopes", "browser:sessions"); !errors.Is(err,
		alloc.ErrApplicationRemoved) {
		t.Error("a removed application was made a key")
	}
}

// A LIST CONTINUES AT A PAGE'S CURSOR (#1113): `list --after <cursor>` prints the
// applications that follow its place, the earlier ones not again, even when the
// application at the cursor was removed since; a cursor that is not one is
// refused, and a page past the last says no more follow.
func TestAListContinuesAtAPagesCursor(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	for _, name := range []string{"first", "second", "third"} {
		apps(t, cfg, "", "create", "--name", name, "--owner", "acme")
	}

	all, _ := apps(t, cfg, "", "list", "--json")
	var listed []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(all), &listed); err != nil || len(listed) != 3 {
		t.Fatalf("the whole list read as %q, %v", all, err)
	}

	at, err := ledgerOf(t, cfg).Application(t.Context(), listed[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	cursor := applicationCursorText(alloc.CursorAfter(&at))
	// THE APPLICATION AT THE CURSOR IS REMOVED BETWEEN THE PAGES.
	apps(t, cfg, "", "remove", listed[0].ID)

	rest, _ := apps(t, cfg, "", "list", "--json", "--after", cursor)
	var after []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(rest), &after); err != nil {
		t.Fatal(err)
	}
	if len(after) < 2 || after[0].ID != listed[1].ID || after[1].ID != listed[2].ID {
		t.Errorf("after the first, removed since, listed %+v; want %s and %s next", after, listed[1].ID,
			listed[2].ID)
	}

	if err := appsErr(t, cfg, "", "list", "--after", listed[0].ID); err == nil ||
		!strings.Contains(err.Error(), "cursor") {
		t.Errorf("--after a bare id: %v; want the cursor's shape named", err)
	}

	last, err := ledgerOf(t, cfg).Application(t.Context(), listed[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	end, _ := apps(t, cfg, "", "list", "--after", applicationCursorText(alloc.CursorAfter(&last)))
	if !strings.Contains(end, "No more applications follow") {
		t.Errorf("a page past the last printed %q", end)
	}
	if err := appsErr(t, cfg, "", "list", "--after", ""); err == nil {
		t.Error("an empty --after was taken for the first page")
	}
}

// A FULL PAGE PRINTS THE CURSOR ITS NEXT BEGINS AT, and that very cursor lists
// the rest: on stdout in text, on stderr with --json.
func TestAFullPagesPrintedCursorListsTheRest(t *testing.T) {
	prev := applicationsListed
	applicationsListed = 2
	t.Cleanup(func() { applicationsListed = prev })

	cfg := writeJobsConfig(t, t.TempDir())
	for _, name := range []string{"first", "second", "third"} {
		apps(t, cfg, "", "create", "--name", name, "--owner", "acme")
	}
	// THE NEWEST FIRST: third, second, then first after the cursor.
	third := ledgerOfName(t, cfg, "third")
	first := ledgerOfName(t, cfg, "first")

	for _, asJSON := range []bool{false, true} {
		args := []string{"list"}
		if asJSON {
			args = append(args, "--json")
		}
		out, errs := apps(t, cfg, "", args...)
		said := out
		if asJSON {
			said = errs
		}
		_, after, ok := strings.Cut(said, "--after ")
		cursor := strings.TrimRight(strings.Fields(after + " ")[0], ")")
		if !ok || !strings.HasPrefix(cursor, "standing.") || !strings.Contains(out, third) {
			t.Fatalf("json %t: a full page printed %q / %q; want its cursor", asJSON, out, errs)
		}

		next, _ := apps(t, cfg, "", "list", "--json", "--after", cursor)
		var rest []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(next), &rest); err != nil || len(rest) != 1 || rest[0].ID != first {
			t.Errorf("json %t: the printed cursor listed %q, %v; want %s alone", asJSON, next, err, first)
		}
	}
}

// ledgerOfName is the id of the standing application named name.
func ledgerOfName(t *testing.T, cfg, name string) string {
	t.Helper()

	ap, err := ledgerOf(t, cfg).ApplicationNamed(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}

	return ap.ID
}

// AN OPERATOR NAMES THE SITES THAT MAY FRAME AN APPLICATION'S LIVE VIEW (#1026): the
// whole list each time, held to the parser before the ledger is opened, or --none;
// `show` reads them and the change it recorded.
func TestAnOperatorNamesTheSitesThatMayFrameTheLiveView(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	out, _ := apps(t, cfg, "", "embed", "backend", "--origin", "https://B.example", "--origin",
		"https://a.example:8443")
	if !strings.Contains(out, "https://a.example:8443 https://b.example") {
		t.Errorf("embed printed %q", out)
	}

	shown, _ := apps(t, cfg, "", "show", "backend", "--json")

	var got struct {
		applicationJSON
		Events []struct{ Kind, Actor, Detail string } `json:"events"`
	}
	if err := json.Unmarshal([]byte(shown), &got); err != nil {
		t.Fatalf("show --json: %v\n%s", err, shown)
	}

	if strings.Join(got.EmbedOrigins, " ") != "https://a.example:8443 https://b.example" || len(got.Events) == 0 ||
		got.Events[0].Kind != "embed_origins" || got.Events[0].Detail != "https://a.example:8443 https://b.example" ||
		!strings.HasPrefix(got.Events[0].Actor, "operator ") {
		t.Errorf("show reads %+v", got)
	}

	if text, _ := apps(t, cfg, "", "show", "backend"); !strings.Contains(text,
		"embeds: https://a.example:8443 https://b.example") {
		t.Errorf("show printed %q", text)
	}

	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"embed", "backend", "--origin", "http://c.example"}, "https://"},
		{[]string{"embed", "backend", "--origin", "https://*.c.example"}, "character other than"},
		{[]string{"embed", "backend"}, "--none for none"},
		{[]string{"embed", "backend", "--none", "--origin", "https://c.example"}, "not both"},
		{[]string{"embed", "nobody", "--none"}, "nobody"},
	} {
		if err := appsErr(t, cfg, "", c.args...); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%q answered %v; want a refusal saying %q", c.args, err, c.why)
		}
	}

	// AN ORIGIN IS REFUSED BEFORE ANY CONFIGURATION OR LEDGER IS READ: with none there to
	// read, the refusal is still the origin's.
	absent := filepath.Join(t.TempDir(), "absent.yaml")
	for _, c := range []struct {
		origin, why string
	}{
		{"http://c.example", "https://"},
		{"https://*.c.example", "character other than"},
	} {
		if err := appsErr(t, absent, "", "embed", "backend", "--origin", c.origin); err == nil ||
			!strings.Contains(err.Error(), c.why) {
			t.Errorf("origin %q with no configuration answered %v; want the origin's refusal, %q", c.origin, err, c.why)
		}
	}

	if shown, _ := apps(t, cfg, "", "show", "backend"); !strings.Contains(shown,
		"embeds: https://a.example:8443 https://b.example") {
		t.Errorf("a refused change wrote: %q", shown)
	}

	out, _ = apps(t, cfg, "", "embed", "backend", "--none")
	if !strings.Contains(out, "nowhere") {
		t.Errorf("embed --none printed %q", out)
	}

	if text, _ := apps(t, cfg, "", "show", "backend"); !strings.Contains(text, "embeds: nowhere") {
		t.Errorf("show after --none printed %q", text)
	}
}
