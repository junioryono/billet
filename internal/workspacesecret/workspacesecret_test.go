package workspacesecret_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspacesecret"
)

func TestAnEnvironmentNameIsRefusedOnlyWhenNoWorkspaceCouldNeedIt(t *testing.T) {
	t.Parallel()

	allowed := []string{"API_KEY", "DATABASE_URL", "_x", "a1", "JWT_SECRET_KEY", "AWS_PROFILE", "NODEJS_CACHE",
		"GITHUB_SERVER_URL_X", "PATHS", "HOMEPAGE_URL", strings.Repeat("A", 256), "GH_TOKENS", "GITHUB_TOKEN_SCOPE"}
	for _, name := range allowed {
		if err := workspacesecret.CheckEnvName(name); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}

	refused := map[string]error{
		"LD_PRELOAD": workspacesecret.ErrReservedName, "ld_library_path": workspacesecret.ErrReservedName,
		"DYLD_INSERT_LIBRARIES": workspacesecret.ErrReservedName, "GIT_SSH_COMMAND": workspacesecret.ErrReservedName,
		"BASH_ENV": workspacesecret.ErrReservedName, "PYTHONSTARTUP": workspacesecret.ErrReservedName,
		"PERL5OPT": workspacesecret.ErrReservedName, "RUBYOPT": workspacesecret.ErrReservedName,
		"NODE_OPTIONS": workspacesecret.ErrReservedName, "PATH": workspacesecret.ErrReservedName,
		"path": workspacesecret.ErrReservedName, "ENV": workspacesecret.ErrReservedName,
		"HOME": workspacesecret.ErrReservedName, "SHELL": workspacesecret.ErrReservedName,
		"PROMPT_COMMAND": workspacesecret.ErrReservedName, "IFS": workspacesecret.ErrReservedName,
		"CDPATH": workspacesecret.ErrReservedName, "BILLET_ANYTHING": workspacesecret.ErrReservedName,
		"GH_TOKEN": workspacesecret.ErrReservedName, "GITHUB_TOKEN": workspacesecret.ErrReservedName,
		"gh_token": workspacesecret.ErrReservedName, "billet_x": workspacesecret.ErrReservedName,
		"SHELLOPTS": workspacesecret.ErrReservedName, "BASHOPTS": workspacesecret.ErrReservedName,
		"ZDOTDIR": workspacesecret.ErrReservedName, "zdotdir": workspacesecret.ErrReservedName,
		"": nil, "1ABC": nil, "A-B": nil, "A B": nil, "A=B": nil, "Ä": nil, strings.Repeat("A", 257): nil,
	}
	for name, sentinel := range refused {
		err := workspacesecret.CheckEnvName(name)
		if err == nil {
			t.Errorf("%q was accepted", name)

			continue
		}

		if sentinel != nil && !errors.Is(err, sentinel) {
			t.Errorf("%q was refused with %v, not %v", name, err, sentinel)
		}
	}
}

func TestAFilePathIsAcceptedOnlyUnderItsTwoRoots(t *testing.T) {
	t.Parallel()

	cases := []struct {
		declared string
		root     workspacesecret.Root
		confirm  bool
	}{
		{"api/.env", workspacesecret.RootCheckout, false},
		{".env", workspacesecret.RootCheckout, false},
		{"config/credentials.json", workspacesecret.RootCheckout, false},
		{"~/.billet/secrets/oauth_client.json", workspacesecret.RootHome, false},
		{"~/.billet/secrets/a/b/c.pem", workspacesecret.RootHome, false},
		{".envrc", workspacesecret.RootCheckout, true},
		{"sub/Makefile", workspacesecret.RootCheckout, true},
		{".npmrc", workspacesecret.RootCheckout, true},
		{"deploy/docker-compose.override.yml", workspacesecret.RootCheckout, true},
		{".husky/pre-commit", workspacesecret.RootCheckout, true},
		{"app/.vscode/settings.json", workspacesecret.RootCheckout, true},
		{"~/.aws/config", workspacesecret.RootHome, true},
		{"~/.ssh/config", workspacesecret.RootHome, true},
		{"~/.kube/config", workspacesecret.RootHome, true},
	}

	for _, c := range cases {
		p, err := workspacesecret.ParsePath(c.declared)
		if err != nil {
			t.Errorf("%s was refused: %v", c.declared, err)

			continue
		}

		if p.Root != c.root || p.ConfirmRequired != c.confirm || p.String() != c.declared {
			t.Errorf("%s parsed as %+v (%s), want root %s confirm %v", c.declared, p, p, c.root, c.confirm)
		}
	}
}

func TestAFilePathIsRefusedWhereNoSecretMayStand(t *testing.T) {
	t.Parallel()

	for _, declared := range []string{
		"", "/etc/passwd", "~/../etc/passwd", "../outside", "a/../../b", "a/./b", "a//b", "a/", "./a",
		".git/config", "sub/.git/hooks/pre-commit", ".GIT/config", "~/.billet/secrets/.git/x",
		"~/.bashrc_extra", "~/.config/tool/key.json", "~/.billet/secrets", "~/.billet/secretsx/a", "~/x",
		"~", "~/", "~user/x", "a\\b", "a\x00b", "a\nb", "a\x7fb", "\xff", "a\u0085b", "a\u009bb",
		strings.Repeat("a/", 2049) + "a", strings.Repeat("a", 256),
	} {
		if p, err := workspacesecret.ParsePath(declared); err == nil {
			t.Errorf("%q was accepted as %+v", declared, p)
		} else if !errors.Is(err, workspacesecret.ErrRefusedPath) {
			t.Errorf("%q was refused with %v, not ErrRefusedPath", declared, err)
		}
	}
}

func TestATargetIsCheckedTheSameWayItIsDeclaredAndDelivered(t *testing.T) {
	t.Parallel()

	if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, ".envrc", false); !errors.Is(err,
		workspacesecret.ErrConfirmRequired) {
		t.Errorf("an unconfirmed .envrc: %v, want ErrConfirmRequired", err)
	}

	if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, ".envrc", true); err != nil {
		t.Errorf("a confirmed .envrc: %v", err)
	}

	if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, "api/.env", true); err == nil {
		t.Error("a confirmation of a path that needs none was accepted")
	}

	if err := workspacesecret.CheckTarget(workspacesecret.TargetEnv, "API_KEY", true); err == nil {
		t.Error("a confirmed environment variable was accepted")
	}

	if err := workspacesecret.CheckTarget(workspacesecret.TargetEnv, "NODE_OPTIONS", false); !errors.Is(err,
		workspacesecret.ErrReservedName) {
		t.Errorf("NODE_OPTIONS: %v, want ErrReservedName", err)
	}

	if err := workspacesecret.CheckTarget("dir", "x", false); err == nil {
		t.Error("a target kind outside the vocabulary was accepted")
	}
}

func TestAScopeIsItsIDsAndNothingElse(t *testing.T) {
	t.Parallel()

	good := []workspacesecret.Scope{
		workspacesecret.Owner(10, 20), workspacesecret.Repository(30), workspacesecret.Organisation(10),
	}
	for _, s := range good {
		if err := s.Validate(); err != nil {
			t.Errorf("%v: %v", s, err)
		}

		back, err := workspacesecret.ParseScope(s.Kind, s.ID())
		if err != nil || back != s {
			t.Errorf("%v did not survive its own ID %q: %+v, %v", s, s.ID(), back, err)
		}
	}

	bad := []workspacesecret.Scope{
		{}, workspacesecret.Owner(0, 20), workspacesecret.Owner(10, 0), workspacesecret.Owner(-1, 2),
		workspacesecret.Repository(0), workspacesecret.Organisation(-5),
		{Kind: workspacesecret.ScopeRepository, Repository: 3, User: 4},
		{Kind: workspacesecret.ScopeRepository, Repository: 3, Organisation: 4},
		{Kind: workspacesecret.ScopeOrganisation, Organisation: 3, User: 4},
		{Kind: workspacesecret.ScopeOrganisation, Organisation: 3, Repository: 4},
		{Kind: workspacesecret.ScopeOwner, Organisation: 1, User: 2, Repository: 3},
		{Kind: "team", Organisation: 1},
	}
	for _, s := range bad {
		if err := s.Validate(); !errors.Is(err, workspacesecret.ErrBadScope) {
			t.Errorf("%+v: %v, want ErrBadScope", s, err)
		}
	}

	for kind, id := range map[workspacesecret.ScopeKind]string{
		workspacesecret.ScopeOwner: "10", workspacesecret.ScopeRepository: "007",
		workspacesecret.ScopeOrganisation: "+1", "team": "1",
	} {
		if s, err := workspacesecret.ParseScope(kind, id); err == nil {
			t.Errorf("%s %q parsed as %+v", kind, id, s)
		}
	}

	if _, err := workspacesecret.ParseScope(workspacesecret.ScopeOwner, "10:20:30"); err == nil {
		t.Error("an owner scope with a third id parsed")
	}
}

func TestANarrowerScopeWinsByName(t *testing.T) {
	t.Parallel()

	owner, repo, org := workspacesecret.ScopeOwner, workspacesecret.ScopeRepository, workspacesecret.ScopeOrganisation

	if !owner.Narrower(repo) || !repo.Narrower(org) || !owner.Narrower(org) {
		t.Error("an owner's secret does not win over a repository's, or a repository's over an organisation's")
	}

	if repo.Narrower(owner) || org.Narrower(repo) || owner.Narrower(owner) {
		t.Error("a wider or an equal scope wins")
	}
}

func TestAValueIsHeldToItsTargetsBound(t *testing.T) {
	t.Parallel()

	env, file := workspacesecret.TargetEnv, workspacesecret.TargetFile

	if err := workspacesecret.NewValue(bytes.Repeat([]byte("a"), workspacesecret.MaxEnvValue)).Check(env); err != nil {
		t.Errorf("an environment value at its bound: %v", err)
	}

	if err := workspacesecret.NewValue(bytes.Repeat([]byte("a"), workspacesecret.MaxEnvValue+1)).Check(env); !errors.Is(err,
		workspacesecret.ErrValueTooLarge) {
		t.Errorf("an environment value past its bound: %v", err)
	}

	if err := workspacesecret.NewValue([]byte("a\x00b")).Check(env); err == nil {
		t.Error("an environment value with a NUL was accepted")
	}

	if err := workspacesecret.NewValue([]byte("a\x00b")).Check(file); err != nil {
		t.Errorf("a file with a NUL byte: %v", err)
	}

	// PAST MMDS'S 51,200 BYTES, which a file secret never travels through.
	if err := workspacesecret.NewValue(make([]byte, 51201)).Check(file); err != nil {
		t.Errorf("a file of 51,201 bytes: %v", err)
	}

	if err := workspacesecret.NewValue(make([]byte, workspacesecret.MaxFileValue+1)).Check(file); !errors.Is(err,
		workspacesecret.ErrValueTooLarge) {
		t.Errorf("a file past its bound: %v", err)
	}
}

func TestAValueIsNeverRendered(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-value-123"

	v := workspacesecret.NewValue([]byte(secret))
	holder := struct {
		Name  string
		Value workspacesecret.Value
	}{"API_KEY", v}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "value", v, "holder", holder)

	marshalled, err := json.Marshal(holder)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	text, err := v.MarshalText()
	if err != nil {
		t.Fatalf("marshal text: %v", err)
	}

	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("[%v]", v), "%s": fmt.Sprintf("[%s]", v), "%q": fmt.Sprintf("%q", v),
		"%x": fmt.Sprintf("%x", v), "%#v": fmt.Sprintf("%#v", v), "%+v holder": fmt.Sprintf("%+v", holder),
		"%#v holder": fmt.Sprintf("%#v", holder), "json": string(marshalled), "text": string(text),
		"slog": logged.String(),
	} {
		if strings.Contains(rendered, secret) || strings.Contains(rendered, fmt.Sprintf("%x", secret)) {
			t.Errorf("%s rendered the value: %s", verb, rendered)
		}

		if !strings.Contains(rendered, "redacted") {
			t.Errorf("%s rendered %q, not the redaction", verb, rendered)
		}
	}

	// A VERB THAT DOES NOT FIT turns the value's methods off, and fmt prints it as it
	// is: a pointer, never the bytes. (The formats are variables, or vet refuses them.)
	// AN UNEXPORTED FIELD turns them off too, and fmt follows one pointer from it.
	inner := struct{ v workspacesecret.Value }{v}

	for _, bad := range []string{"%p", "%w", "%t", "%v", "%+v", "%#v"} {
		for name, rendered := range map[string]string{
			"value": fmt.Sprintf(bad, v), "holder": fmt.Sprintf(bad, holder), "error": fmt.Errorf(bad, v).Error(),
			"unexported field": fmt.Sprintf(bad, inner),
		} {
			if strings.Contains(rendered, secret) || strings.Contains(rendered, fmt.Sprintf("%v", []byte(secret))[1:9]) {
				t.Errorf("%s of the %s rendered the value: %s", bad, name, rendered)
			}
		}
	}

	// EACH RENDERER ALONE: Format answers every fmt verb first, and a JSON handler asks
	// LogValue before MarshalJSON, so each is asked directly.
	jsonDirect, jsonErr := v.MarshalJSON()

	for name, rendered := range map[string]string{
		"String": v.String(), "GoString": v.GoString(), "LogValue": v.LogValue().String(),
		"MarshalJSON": string(jsonDirect),
	} {
		if strings.Contains(rendered, secret) || !strings.Contains(rendered, "redacted") || jsonErr != nil {
			t.Errorf("%s renders %q, %v", name, rendered, jsonErr)
		}
	}

	if string(v.Reveal()) != secret || v.Len() != len(secret) {
		t.Error("Reveal or Len does not answer the value")
	}

	// A COPY BOTH WAYS: what it was made from and what it answers are not its bytes.
	source := []byte(secret)
	w := workspacesecret.NewValue(source)
	source[0] = 'X'
	w.Reveal()[1] = 'Y'

	if string(w.Reveal()) != secret {
		t.Error("a Value shares its bytes with what made it or with what it answered")
	}
}

func FuzzAParsedPathNeverEscapesItsRoot(f *testing.F) {
	for _, seed := range []string{
		"api/.env", "~/.billet/secrets/oauth_client.json", "~/.aws/config", ".envrc", "../x", ".git/config",
		"a/./b", "~/../x", "sub/Makefile", "~/.ssh/config", "a\\b",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, declared string) {
		p, err := workspacesecret.ParsePath(declared)
		if err != nil {
			return
		}

		if p.String() != declared {
			t.Fatalf("%q parsed into %q, a different spelling", declared, p)
		}

		for _, c := range strings.Split(p.Rel, "/") {
			if c == "" || c == "." || c == ".." || strings.EqualFold(c, ".git") {
				t.Fatalf("%q was accepted with component %q", declared, c)
			}
		}

		if strings.ContainsAny(p.Rel, "\\\x00") || strings.HasPrefix(p.Rel, "/") {
			t.Fatalf("%q was accepted though it is not a plain relative path", declared)
		}

		if p.Root == workspacesecret.RootHome && !p.ConfirmRequired &&
			!strings.HasPrefix(p.Rel, workspacesecret.SecretsDir+"/") {
			t.Fatalf("%q reaches the home outside %s without confirmation", declared, workspacesecret.SecretsDir)
		}
	})
}

// A DEV CONTAINER'S MANIFEST AT THE CHECKOUT'S ROOT NEEDS ITS CONFIRMATION as the one
// in its directory does; a path past the bound both engines index is refused; and an
// unmade value is no value, where an empty one is.
func TestTheRulesHoldAtTheirEdges(t *testing.T) {
	t.Parallel()

	for _, name := range []string{".devcontainer.json", ".devcontainer/devcontainer.json"} {
		if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, name, false); !errors.Is(err,
			workspacesecret.ErrConfirmRequired) {
			t.Errorf("%s unconfirmed: %v, want ErrConfirmRequired", name, err)
		}

		if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, name, true); err != nil {
			t.Errorf("%s confirmed: %v", name, err)
		}
	}

	// AT THE ROOT ONLY: a fixture of the same name deeper in the checkout is a file.
	if err := workspacesecret.CheckTarget(workspacesecret.TargetFile, "fixtures/.devcontainer.json", false); err != nil {
		t.Errorf("a nested .devcontainer.json: %v, want it declared unconfirmed", err)
	}

	atBound := strings.Repeat("a/", 511) + "bb"
	if len(atBound) != 1024 {
		t.Fatalf("the path at the bound is %d bytes", len(atBound))
	}

	if _, err := workspacesecret.ParsePath(atBound); err != nil {
		t.Errorf("a path of 1024 bytes: %v", err)
	}

	if _, err := workspacesecret.ParsePath(atBound + "b"); !errors.Is(err, workspacesecret.ErrRefusedPath) {
		t.Errorf("a path of 1025 bytes: %v, want ErrRefusedPath", err)
	}

	var unmade workspacesecret.Value
	if err := unmade.Check(workspacesecret.TargetEnv); err == nil {
		t.Error("an unmade value passed its check")
	}

	if err := workspacesecret.NewValue(nil).Check(workspacesecret.TargetEnv); err != nil {
		t.Errorf("an empty value someone made: %v", err)
	}
}

// A TOKEN'S FIELDS SHARE NO NAME WITH A VALUE'S, so neither is ever sealed for the
// other's place, whatever its id and version.
func TestATokensSealedFieldsShareNoNameWithAValues(t *testing.T) {
	t.Parallel()

	value := map[string]bool{}
	for _, f := range workspacesecret.SealedFields("s", workspacesecret.TargetEnv, "N", 1) {
		value[f.Name] = true
	}

	token := workspacesecret.SourceTokenFields("s", 1)
	if len(token) != 2 || token[0].Value != "s" || token[1].Value != "1" {
		t.Fatalf("a token is sealed for %+v, want its source and its version", token)
	}

	for _, f := range token {
		if value[f.Name] {
			t.Errorf("a token's field %q is also a value's", f.Name)
		}
	}
}

// A DELIVERED SET IS HELD TO EVERY RULE AT ONCE (#1008, stage 4): each target as a
// declaration's, a confirmed path without its confirmation, no target twice, each value
// within its bound, and the set within its count, its union and its environment.
func TestADeliveredSetIsHeldToEveryRule(t *testing.T) {
	t.Parallel()

	v := func(n int) workspacesecret.Value { return workspacesecret.NewValue(bytes.Repeat([]byte("x"), n)) }
	env := func(name string, n int) workspacesecret.Delivered {
		return workspacesecret.Delivered{Target: workspacesecret.TargetEnv, Name: name, Value: v(n)}
	}
	file := func(path string, n int) workspacesecret.Delivered {
		return workspacesecret.Delivered{Target: workspacesecret.TargetFile, Name: path, Value: v(n)}
	}

	ok := []workspacesecret.Delivered{env("API_KEY", 10), file("api/.env", 10), file("~/.aws/config", 10),
		file(".envrc", 1), file("~/.billet/secrets/k", 0)}
	if err := workspacesecret.CheckDelivered(ok); err != nil {
		t.Fatalf("a set of declared targets, confirmed paths among them, was refused: %v", err)
	}

	if err := workspacesecret.CheckDelivered(nil); err != nil {
		t.Errorf("the empty set was refused: %v", err)
	}

	many := make([]workspacesecret.Delivered, 0, workspacesecret.MaxEntries+1)
	for i := range workspacesecret.MaxEntries + 1 {
		many = append(many, file(fmt.Sprintf("f/%d", i), 0))
	}

	bigEnv := make([]workspacesecret.Delivered, 0, 9)
	for i := range 9 {
		bigEnv = append(bigEnv, env(fmt.Sprintf("BIG_%d", i), workspacesecret.MaxEnvValue))
	}

	bigUnion := make([]workspacesecret.Delivered, 0, 5)
	for i := range 5 {
		bigUnion = append(bigUnion, file(fmt.Sprintf("big/%d", i), workspacesecret.MaxFileValue))
	}

	for name, set := range map[string][]workspacesecret.Delivered{
		"a reserved name":               {env("PATH", 1)},
		"a name billet sets":            {env("BILLET_TOKEN", 1)},
		"a path into .git":              {file("x/.git/config", 1)},
		"a path out of the home":        {file("~/notes.txt", 1)},
		"a climbing path":               {file("a/../b", 1)},
		"an unknown target":             {{Target: "argv", Name: "X", Value: v(1)}},
		"a target twice":                {env("A", 1), env("A", 2)},
		"a value past its bound":        {env("A", workspacesecret.MaxEnvValue+1)},
		"a value never made":            {{Target: workspacesecret.TargetEnv, Name: "A"}},
		"too many names":                many,
		"an environment past its bound": bigEnv,
		"a union past its bound":        bigUnion,
	} {
		if err := workspacesecret.CheckDelivered(set); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
