package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
)

// ONE APP, ONE KEY IN THE BACKUP, however many repositories it serves: a target
// sharing another's App is not a further target of the archive, and the restore
// target built from the same config names the holder's key path and none of the
// sharer's own.
func TestABackupOfASharedAppCarriesOneKey(t *testing.T) {
	f := newBackupFixture(t, true)

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("read the config: %v", err)
	}

	shared := strings.Replace(string(body), "  org: acme\n", "  repository: acme/widgets\n", 1)
	shared = strings.Replace(shared, "  - label: billet-2vcpu\n", "  - label: billet-2vcpu\n    target: gadgets\n", 1)
	shared += "targets:\n  - name: gadgets\n    repository: acme/gadgets\n    app: default\n"

	if !strings.Contains(shared, "target: gadgets") || !strings.Contains(shared, "repository: acme/widgets") {
		t.Fatal("the fixture's config has changed, so this case patches nothing")
	}

	if err := os.WriteFile(f.configPath, []byte(shared), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("the archive it wrote does not open: %v", err)
	}

	if len(a.Manifest.Targets) != 0 {
		t.Errorf("the archive lists further targets %+v, want none: the sharer has no key of its own",
			a.Manifest.Targets)
	}

	var keys []string

	for _, record := range a.Manifest.Files {
		if strings.HasSuffix(record.Path, ".pem") {
			keys = append(keys, record.Path)
		}
	}

	if len(keys) != 1 || keys[0] != deployarchive.EntryAppKey {
		t.Errorf("the archive carries keys %v, want only %s", keys, deployarchive.EntryAppKey)
	}

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	var target deployarchive.Target

	archiveTargets(cfg, &target)

	if target.AppKeyPath != f.keyPath || len(target.Targets) != 1 ||
		target.Targets[0].SharesAppOf != config.DefaultTargetName || target.Targets[0].AppKeyPath != "" {
		t.Errorf("the restore target is %+v, want the holder's key path and a sharer with none", target)
	}
}
