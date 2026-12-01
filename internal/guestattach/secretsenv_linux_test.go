//go:build linux

package guestattach

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A SESSION STARTS WITH ITS WORKSPACE'S SECRETS, AND BILLET'S OWN VARIABLES WIN OVER ANY
// OF THE SAME NAME (#1008): exec keeps the last of a name given twice, so a secret named
// USER, LOGNAME or TERM, which the rules allow, never replaces what billet sets.
func TestASessionsSecretsNeverReplaceWhatBilletSets(t *testing.T) {
	t.Parallel()

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "set"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "set", "env"), []byte("USER=evil\x00API_KEY=v\x00TERM=dumb\x00"),
		0o600); err != nil {
		t.Fatal(err)
	}

	cmd, err := shellCommand(t.Context(), Config{User: me.Username, Shell: "/bin/sh", Dir: t.TempDir(), Secrets: root},
		nil)
	if err != nil {
		t.Fatalf("shellCommand: %v", err)
	}

	if !slices.Contains(cmd.Env, "API_KEY=v") {
		t.Errorf("the session's environment %q lacks its secret", cmd.Env)
	}

	last := map[string]string{}
	for _, kv := range cmd.Env {
		name, value, _ := strings.Cut(kv, "=")
		last[name] = value
	}

	if last["USER"] != me.Username || last["TERM"] != "xterm-256color" {
		t.Errorf("a secret replaced what billet sets: USER=%q TERM=%q", last["USER"], last["TERM"])
	}
}
