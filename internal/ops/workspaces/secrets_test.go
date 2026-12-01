package workspaces

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspacesecret"
)

const secretsDeployment = "0123456789abcdef0123456789abcdef"

// secretsHost writes a control-plane config over a fresh state directory holding
// this deployment's identity, and answers its path.
func secretsHost(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "server")

	if _, err := state.AdoptDeploymentID(stateDir, secretsDeployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}

	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}), 0o600); err != nil {
		t.Fatalf("write the App key: %v", err)
	}

	cfgPath := filepath.Join(dir, "billet.yaml")
	body := fmt.Sprintf(`server:
  listen: 127.0.0.1:7717
  state_dir: %s
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 7
  installation_id: 42
  private_key_path: %s
tiers:
  - label: billet-4vcpu
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ghcr.io/actions/actions-runner:latest
    trust: untrusted
`, stateDir, keyPath)

	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	return cfgPath
}

// mintKey makes the deployment's first sealing key, as `billet sealing key init` does.
func mintKey(t *testing.T, cfgPath string) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	if _, _, _, err := app.MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, secretsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}
}

// runSecrets runs `billet workspaces secrets` with stdin and args, answering what it
// printed.
func runSecrets(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(stdin),
		Getenv: func(string) string { return "" }}, append([]string{"secrets"}, args...))

	return out.String(), err
}

var declaredID = regexp.MustCompile(`as secret ([0-9a-f]{32})`)

// declare declares through the command and answers the declaration's id.
func declare(t *testing.T, cfgPath string, args ...string) string {
	t.Helper()

	out, err := runSecrets(t, "", append([]string{"declare", "--config", cfgPath}, args...)...)
	if err != nil {
		t.Fatalf("declare %v: %v\n%s", args, err, out)
	}

	m := declaredID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("declare printed no id:\n%s", out)
	}

	return m[1]
}

// openSecret opens a declaration's stored value through the host's own ring, as a
// delivery would, from what the ledger holds.
func openSecret(t *testing.T, cfgPath, id string) ([]byte, int64) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	s, err := a.WorkspaceSecret(t.Context(), id)
	if err != nil {
		t.Fatalf("WorkspaceSecret: %v", err)
	}

	var sealed, dataKeyID string

	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT sealed, data_key_id FROM workspace_secrets WHERE id = $1`,
			id).Scan(&sealed, &dataKeyID)
	}); err != nil {
		t.Fatalf("read the sealed value: %v", err)
	}

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), s.Scope.SealingOwner())
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	if dk.ID != dataKeyID {
		t.Fatalf("the value names data key %s, the scope's is %s", dataKeyID, dk.ID)
	}

	opened, err := app.SealingRing(t.Context(), cfg, secretsDeployment, a).OpenValue(t.Context(),
		sealing.DataKeyPlace{Domain: sealing.Domain(dk.Domain), Owner: dk.Owner, DataKeyID: dk.ID, KeyID: dk.KeyID},
		dk.Wrapped, app.SecretValuePlace(s.ID, s.Scope, s.Target, s.Name, s.Version, dk.ID), sealed)
	if err != nil {
		t.Fatalf("open the stored value: %v", err)
	}

	return opened.Reveal(), s.Version
}

// A VALUE IS READ FROM STANDARD INPUT OR A FILE AND STORED AS IT WILL BE RECEIVED:
// an environment variable's without the newline that ended its line, a file's byte
// for byte; and nothing the commands print carries it.
func TestASecretSetByAnOperatorOpensToWhatItsTargetReceives(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	envID := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY",
		"--by", "ana")

	out, err := runSecrets(t, "s3cret-env\r\n", "set", envID, "--config", cfgPath, "--by", "ana")
	if err != nil {
		t.Fatalf("set from stdin: %v\n%s", err, out)
	}

	if got, version := openSecret(t, cfgPath, envID); string(got) != "s3cret-env" || version != 1 {
		t.Errorf("the environment value opened to %q at version %d, want %q at 1", got, version, "s3cret-env")
	}

	fileID := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--file", "api/.env")
	body := "A=1\nB=2\n\n"

	src := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatalf("write the value: %v", err)
	}

	if out, err := runSecrets(t, "", "set", fileID, "--config", cfgPath, "--from-file", src); err != nil {
		t.Fatalf("set from a file: %v\n%s", err, out)
	}

	if got, _ := openSecret(t, cfgPath, fileID); string(got) != body {
		t.Errorf("the file value opened to %q, want it byte for byte %q", got, body)
	}

	// A SECOND VALUE IS THE NEXT VERSION, and only a trailing newline is dropped.
	if out, err := runSecrets(t, "two\nlines\n", "set", envID, "--config", cfgPath); err != nil {
		t.Fatalf("set again: %v\n%s", err, out)
	}

	if got, version := openSecret(t, cfgPath, envID); string(got) != "two\nlines" || version != 2 {
		t.Errorf("the second value opened to %q at version %d, want %q at 2", got, version, "two\nlines")
	}

	var printed strings.Builder

	for _, args := range [][]string{
		{"ls", "--config", cfgPath}, {"show", envID, "--config", cfgPath}, {"show", fileID, "--config", cfgPath},
		{"audit", "--config", cfgPath},
	} {
		out, err := runSecrets(t, "", args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}

		printed.WriteString(out)
	}

	for _, secret := range []string{"s3cret", "two", "A=1"} {
		if strings.Contains(printed.String(), secret) {
			t.Errorf("a command printed the value %q:\n%s", secret, printed.String())
		}
	}

	for _, want := range []string{"API_KEY", "api/.env", "operator ana", "current"} {
		if !strings.Contains(printed.String(), want) {
			t.Errorf("the listings never say %q:\n%s", want, printed.String())
		}
	}
}

// A VALUE IS NEVER AN ARGUMENT, and a value past its target's bound is refused whole.
func TestASecretValueIsNeitherAnArgumentNorPastItsBound(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")

	// A VALUE WRITTEN WHERE AN ARGUMENT STANDS is refused and never quoted back.
	for _, args := range [][]string{
		{"set", id, "the-value-0001", "--config", cfgPath},
		{"set", "--config", cfgPath, id, "the-value-0001"},
		{"set", id, "--config", cfgPath, "the-value-0001"},
		{"set", "the-value-0001", "--config", cfgPath},
		{"set", id, "--the-value-0001", "--config", cfgPath},
	} {
		out, err := runSecrets(t, "", args...)
		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: %v, want the usage", args, err)
		}

		if err != nil && strings.Contains(err.Error()+out, "the-value-0001") {
			t.Errorf("%v: the value was quoted back: %v\n%s", args, err, out)
		}
	}

	// HELP IS STILL HELP.
	if out, err := runSecrets(t, "", "set", "-h"); !errors.Is(err, flag.ErrHelp) || !strings.Contains(out, "from-file") {
		t.Errorf("set -h: %v\n%s", err, out)
	}

	// THE ID MAY STAND AFTER THE FLAGS.
	if out, err := runSecrets(t, "flagged", "set", "--config", cfgPath, "--by", "ana", id); err != nil {
		t.Errorf("an id after the flags: %v\n%s", err, out)
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != "flagged" || version != 1 {
		t.Errorf("the value set with the id after the flags opened to %q at %d", got, version)
	}

	big := strings.Repeat("x", workspacesecret.MaxEnvValue+1)
	if _, err := runSecrets(t, big, "set", id, "--config", cfgPath); !errors.Is(err, alloc.ErrSecretRefused) {
		t.Errorf("an environment value past its bound: %v, want it refused", err)
	}

	fileID := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--file", "big.bin")

	huge := strings.Repeat("y", workspacesecret.MaxFileValue+1)
	if _, err := runSecrets(t, huge, "set", fileID, "--config", cfgPath); !errors.Is(err, alloc.ErrSecretRefused) {
		t.Errorf("a file value past its bound: %v, want it refused", err)
	}

	if got, version := openSecretState(t, cfgPath, id); got != alloc.SecretCurrent || version != 1 {
		t.Errorf("a refused value moved the declaration to %s at %d", got, version)
	}
}

// openSecretState is a declaration's value state.
func openSecretState(t *testing.T, cfgPath, id string) (alloc.SecretValueState, int64) {
	t.Helper()

	a, closeDB, err := app.OpenReport(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenReport: %v", err)
	}
	defer closeDB()

	s, err := a.WorkspaceSecret(t.Context(), id)
	if err != nil {
		t.Fatalf("WorkspaceSecret: %v", err)
	}

	return s.ValueState, s.Version
}

// A LEDGER WITH NO SEALING KEY names the command that makes one, and records nothing.
func TestASecretSetBeforeAnyKeyNamesTheCommandThatMakesOne(t *testing.T) {
	cfgPath := secretsHost(t)
	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")

	_, err := runSecrets(t, "v", "set", id, "--config", cfgPath)
	if !errors.Is(err, alloc.ErrNoSealingKey) || !strings.Contains(err.Error(), "billet sealing key init") {
		t.Errorf("set with no key: %v, want ErrNoSealingKey naming `billet sealing key init`", err)
	}

	if got, version := openSecretState(t, cfgPath, id); got != alloc.SecretUnset || version != 0 {
		t.Errorf("a refused value left %s at version %d", got, version)
	}
}

// AN ORGANISATION'S SECRET IS REFUSED BY NAME, and a scope is GitHub's ids.
func TestADeclarationsScopeIsByIDsAndNeverAnOrganisations(t *testing.T) {
	cfgPath := secretsHost(t)

	for _, tc := range []struct {
		scope string
		want  error
	}{
		{"organisation:42", ErrOrganisationScope},
		{"repository:acme/api", workspacesecret.ErrBadScope},
		{"owner:42", workspacesecret.ErrBadScope},
		{"owner:42:0", workspacesecret.ErrBadScope},
		{"repository:007", workspacesecret.ErrBadScope},
	} {
		_, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", tc.scope, "--env", "API_KEY")
		if !errors.Is(err, tc.want) {
			t.Errorf("scope %q: %v, want %v", tc.scope, err, tc.want)
		}
	}

	if _, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", "repository:7", "--scope-name", "acme/api", "--env", "A",
		"--file", "a"); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("both an environment name and a file: %v, want the usage", err)
	}

	if _, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", "repository:7", "--scope-name", "acme/api", "--env",
		"LD_PRELOAD"); !errors.Is(err, workspacesecret.ErrReservedName) {
		t.Errorf("a reserved name: %v, want ErrReservedName", err)
	}

	owner := declare(t, cfgPath, "--scope", "owner:42:9", "--env", "MINE", "--repo", "7777:acme/api", "--by", "ana")

	out, err := runSecrets(t, "", "show", owner, "--config", cfgPath)
	if err != nil || !strings.Contains(out, "7777 acme/api") || !strings.Contains(out, "reaches     1 repositories") {
		t.Errorf("an owner's secret shows %v:\n%s, want it to reach 7777 acme/api", err, out)
	}

	if _, err := runSecrets(t, "", "access", owner, "--config", cfgPath, "--repo", "7777:acme/api", "--repo",
		"8888:acme/web"); err != nil {
		t.Fatalf("access: %v", err)
	}

	// A REPOSITORY'S SECRET NAMES ITS REPOSITORY, and its reach is not changed.
	if _, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", "repository:7", "--env",
		"NAMELESS"); err == nil || !strings.Contains(err.Error(), "--scope-name owner/name") {
		t.Errorf("a repository's secret without its name: %v", err)
	}

	repo := declare(t, cfgPath, "--scope", "repository:7", "--scope-name", "acme/api", "--env", "REPOS")
	if _, err := runSecrets(t, "", "access", repo, "--config", cfgPath); !errors.Is(err, alloc.ErrSecretRefused) {
		t.Errorf("an access change of a repository's secret: %v, want it refused", err)
	}

	if out, err := runSecrets(t, "", "show", owner, "--config", cfgPath); err != nil ||
		!strings.Contains(out, "8888 acme/web") {
		t.Errorf("the access list was not replaced: %v\n%s", err, out)
	}
}

// A REMOVED DECLARATION takes no value and is shown removed by whom.
func TestARemovedSecretTakesNoValue(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")

	if out, err := runSecrets(t, "", "remove", id, "--config", cfgPath, "--by", "bo"); err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}

	if _, err := runSecrets(t, "v", "set", id, "--config", cfgPath); !errors.Is(err, alloc.ErrSecretNotFound) {
		t.Errorf("set after remove: %v, want ErrSecretNotFound", err)
	}

	out, err := runSecrets(t, "", "show", id, "--config", cfgPath)
	if err != nil || !strings.Contains(out, "removed") || !strings.Contains(out, "operator bo") {
		t.Errorf("show after remove: %v\n%s", err, out)
	}
}
