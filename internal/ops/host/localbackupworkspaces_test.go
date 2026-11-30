package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/deployarchive"
)

// A BACKUP SAYS IT DOES NOT CARRY A WORKSPACES APP'S KEY (#991), and does not: a
// restore leaves it missing, which refuses workspaces alone, and the operator hears
// that now rather than after a restore.
func TestALocalBackupSaysItCarriesNoWorkspacesKey(t *testing.T) {
	f := newBackupFixture(t, true)

	wsKey := filepath.Join(filepath.Dir(f.keyPath), "app-private-key-workspaces.pem")
	if err := os.WriteFile(wsKey, []byte("WORKSPACES-KEY-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "tiers:\n", "  workspaces_app:\n    app_id: 777\n"+
		"    installation_id: 888\n    private_key_path: "+wsKey+"\ntiers:\n", 1)
	if err := os.WriteFile(f.configPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	var runErr error

	out := capture(t, func() {
		runErr = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload"})
	})
	if runErr != nil {
		t.Fatalf("billet local backup: %v\n%s", runErr, out)
	}

	if !strings.Contains(out, "target default's workspaces App key ("+wsKey+") is NOT in this backup") {
		t.Errorf("the backup does not say the workspaces key is not in it:\n%s", out)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}

	for _, file := range a.Manifest.Files {
		got, ok := a.Entry(file.Path)
		if ok && bytes.Contains(got, []byte("WORKSPACES-KEY-BYTES")) {
			t.Errorf("the archive carries the workspaces key in %s", file.Path)
		}
	}
}
