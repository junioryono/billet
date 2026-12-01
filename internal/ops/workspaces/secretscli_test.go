package workspaces

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// EACH COMMAND SAYS WHAT IT IS FOR: a listing names every declaration of its scope and
// no other, the audit records a value written by the operator named, and nothing any
// of them prints, set's own answer included, carries the value.
func TestEachSecretsCommandSaysWhatItShows(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	envID := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")
	otherID := declare(t, cfgPath, "--scope", "repository:8888", "--scope-name", "acme/web", "--env", "WEB_KEY")
	hookID := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--file", ".envrc",
		"--confirm")

	out, err := runSecrets(t, "set-value-0001\n", "set", envID, "--config", cfgPath, "--by", "ana")
	if err != nil || strings.Contains(out, "set-value-0001") || !strings.Contains(out, "Sealed version 1") {
		t.Errorf("set: %v\n%s", err, out)
	}

	ls, err := runSecrets(t, "", "ls", "--config", cfgPath, "--scope", "repository:7777")
	if err != nil {
		t.Fatalf("ls: %v", err)
	}

	for _, want := range []string{envID, hookID, "API_KEY", ".envrc", "current"} {
		if !strings.Contains(ls, want) {
			t.Errorf("ls --scope does not name %q:\n%s", want, ls)
		}
	}

	if strings.Contains(ls, otherID) {
		t.Errorf("ls --scope names another scope's declaration:\n%s", ls)
	}

	if all, err := runSecrets(t, "", "ls", "--config", cfgPath); err != nil || !strings.Contains(all, otherID) {
		t.Errorf("ls of every scope: %v\n%s", err, all)
	}

	audit, err := runSecrets(t, "", "audit", "--config", cfgPath, "--scope", "repository:7777")
	if err != nil {
		t.Fatalf("audit: %v", err)
	}

	var valueRow string

	for line := range strings.SplitSeq(audit, "\n") {
		if strings.Contains(line, "value") && strings.Contains(line, "API_KEY") {
			valueRow = line
		}
	}

	if !strings.Contains(valueRow, "operator ana") {
		t.Errorf("the audit has no value written by operator ana:\n%s", audit)
	}

	show, err := runSecrets(t, "", "show", hookID, "--config", cfgPath)
	if err != nil || !strings.Contains(show, "confirmed   yes") {
		t.Errorf("a confirmed declaration shows: %v\n%s", err, show)
	}

	for _, printed := range []string{ls, audit, show} {
		if strings.Contains(printed, "set-value-0001") {
			t.Errorf("a command printed the value:\n%s", printed)
		}
	}

	for _, limit := range []string{"0", "501"} {
		if _, err := runSecrets(t, "", "audit", "--config", cfgPath, "--limit", limit); err == nil ||
			!strings.Contains(err.Error(), "--limit is 1 to 500") {
			t.Errorf("audit --limit %s: %v", limit, err)
		}
	}

	for _, bad := range []string{"not-an-id", strings.Repeat("A", 32), strings.Repeat("a", 31)} {
		if _, err := runSecrets(t, "", "show", bad, "--config", cfgPath); err == nil ||
			!strings.Contains(err.Error(), "32 lowercase hexadecimal digits") {
			t.Errorf("show %q: %v", bad, err)
		}
	}
}

// ONE TRAILING NEWLINE IS DROPPED FROM AN ENVIRONMENT VALUE, and no more; and a value
// is never read through a symbolic link at the path given.
func TestAValueFileIsReadAsGivenAndOnlyItsLastNewlineDropped(t *testing.T) {
	cfgPath := secretsHost(t)
	mintKey(t, cfgPath)

	id := declare(t, cfgPath, "--scope", "repository:7777", "--scope-name", "acme/api", "--env", "API_KEY")

	if out, err := runSecrets(t, "v\n\n", "set", id, "--config", cfgPath); err != nil {
		t.Fatalf("set: %v\n%s", err, out)
	}

	if got, _ := openSecret(t, cfgPath, id); string(got) != "v\n" {
		t.Errorf("a value ending in two newlines opened to %q, want one dropped", got)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "value")
	link := filepath.Join(dir, "link")

	if err := os.WriteFile(target, []byte("through-a-link"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if _, err := runSecrets(t, "", "set", id, "--config", cfgPath, "--from-file", link); err == nil {
		t.Error("a value read through a symbolic link was accepted")
	}

	if got, version := openSecret(t, cfgPath, id); string(got) != "v\n" || version != 1 {
		t.Errorf("a refused value left %q at version %d", got, version)
	}
}
