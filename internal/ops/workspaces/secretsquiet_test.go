package workspaces

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
)

// A CREDENTIAL TYPED WHERE AN ID OR AN ARGUMENT BELONGS NEVER COMES BACK: an id no
// declaration has, a stray argument after declare's flags, and a padded repository
// name are each refused in words that quote none of them.
func TestNothingTypedComesBackInAnError(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	credential := "0123456789abcdef0123456789abcdef"

	for _, args := range [][]string{
		{"set", credential, "--config", cfgPath},
		{"show", credential, "--config", cfgPath},
		{"remove", credential, "--config", cfgPath},
		{"access", credential, "--config", cfgPath, "--repo", "7:acme/api"},
	} {
		out, err := runSecrets(t, "v", args...)
		if !errors.Is(err, alloc.ErrSecretNotFound) {
			t.Errorf("%v: %v, want ErrSecretNotFound", args[0], err)
		}

		if err != nil && strings.Contains(err.Error()+out, credential) {
			t.Errorf("%v: the id came back: %v\n%s", args[0], err, out)
		}
	}

	stray := "stray-credential-0002"

	for _, args := range [][]string{
		{"declare", "--config", cfgPath, "--scope", "repository:7", "--scope-name", "acme/api", "--env", "A", stray},
		{"ls", "--config", cfgPath, stray},
		{"audit", "--config", cfgPath, stray},
		{"declare", "--config", cfgPath, "--" + stray},
	} {
		out, err := runSecrets(t, "", args...)
		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: %v, want the usage", args, err)
		}

		if err != nil && strings.Contains(err.Error()+out, stray) {
			t.Errorf("%v: the argument came back: %v\n%s", args[0], err, out)
		}
	}

	// NEITHER AN UNKNOWN COMMAND NOR A SCOPE that is not one is quoted back.
	for _, args := range [][]string{
		{stray, "--config", cfgPath},
		{"ls", "--config", cfgPath, "--scope=" + stray},
		{"ls", "--config", cfgPath, "--scope=repository:" + stray},
		{"declare", "--config", cfgPath, "--scope", "owner:" + stray, "--env", "A"},
	} {
		out, err := runSecrets(t, "", args...)
		if err == nil || strings.Contains(err.Error()+out, stray) {
			t.Errorf("%v: %v\n%s, want a refusal quoting nothing", args, err, out)
		}
	}

	for _, name := range []string{" acme/api", "acme/api ", "acme/a\x01pi", "acme//api", "acme/a pi"} {
		if _, err := runSecrets(t, "", "declare", "--config", cfgPath, "--scope", "repository:7", "--scope-name", name,
			"--env", "A"); err == nil || !strings.Contains(err.Error(), "--scope-name owner/name") {
			t.Errorf("--scope-name %q: %v", name, err)
		}
	}
}
