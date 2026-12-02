package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// recordedJailName reads the node name the record names, or "" with none.
func recordedJailName(t *testing.T, stateDir string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(stateDir, jailNameFile))
	if os.IsNotExist(err) {
		return ""
	} else if err != nil {
		t.Fatal(err)
	}

	var rec jailNameRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}

	return rec.Node
}

// A FIRECRACKER NODE IS RENAMED ONLY ONCE NOTHING OF ITS DEPLOYMENT IS LEFT UNDER ITS
// BASE (#1081): the ledger charges each microVM there to the name it ran as, and under
// another the node would hold them as another's. The first start records the name; a
// rename over a base holding one of the deployment's jails is refused, naming the old
// name, and keeps the record; another deployment's jail holds it to nothing; a rename
// over an empty base is recorded; a record that cannot be read refuses.
func TestAFirecrackerNodeIsRenamedOnlyOnceNothingIsLeftUnderItsBase(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Fatalf("the first start: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "epyc-1" {
		t.Fatalf("the first start recorded %q, want epyc-1", got)
	}

	plantOwnedJail(t, base)

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Errorf("a start under the same name: %v", err)
	}

	err := holdJailName(stateDir, base, jailRootDeployment, "epyc-renamed")
	if err == nil || !strings.Contains(err.Error(), "1 of this deployment's microVMs are still under") ||
		!strings.Contains(err.Error(), `set node.name back to "epyc-1"`) {
		t.Fatalf("a rename over a base holding a jail = %v, want a refusal naming the old name", err)
	}

	if got := recordedJailName(t, stateDir); got != "epyc-1" {
		t.Errorf("a refused rename recorded %q, want epyc-1 kept", got)
	}

	// ANOTHER DEPLOYMENT'S JAIL IS NOT THIS NODE'S, under any name.
	if err := holdJailName(stateDir, base, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "epyc-renamed"); err != nil {
		t.Errorf("a rename over another deployment's jail: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(base, "firecracker-v1.16")); err != nil {
		t.Fatal(err)
	}

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-2"); err != nil {
		t.Fatalf("a rename over an empty base: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "epyc-2" {
		t.Errorf("a rename over an empty base recorded %q, want epyc-2", got)
	}

	if err := os.WriteFile(filepath.Join(stateDir, jailNameFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-2"); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a record that is not one = %v, want a refusal saying it cannot tell", err)
	}
}

// A JAIL WHOSE OWNER CANNOT BE READ REFUSES A RENAME: could not tell is never none.
func TestARenameOverAnUnreadableJailIsRefused(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(base, "firecracker-v1.16",
		provider.InstanceName("22222222222222222222222222222222")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a rename over a jail whose owner cannot be read = %v, want a refusal", err)
	}
}

// THE NODE'S PROVIDER IS BUILT ONLY OVER THE NAME'S CHECK: a renamed Firecracker node
// over a jail of its deployment is refused before anything of its provider is built.
func TestTheNodesProviderIsBuiltOnlyOverItsName(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	if err := holdJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	plantOwnedJail(t, base)

	cfg := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-renamed", Provider: config.ProviderFirecracker, StateDir: stateDir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: base},
	}}

	if _, err := nodeProvider(t.Context(), cfg, jailRootDeployment); err == nil ||
		!strings.Contains(err.Error(), "now starts as \"epyc-renamed\"") {
		t.Errorf("nodeProvider under a new name over a jail = %v, want its refusal", err)
	}
}
