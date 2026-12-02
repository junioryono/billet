package app

import (
	"encoding/json"
	"go/ast"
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
// another the node would hold them as another's. With no record any name is checked
// clear, the plane holding the host to its microVMs' name; with one, a rename over a
// base holding one of the deployment's jails is refused naming the old name, another
// deployment's jail holds it to nothing, a rename over an empty base is clear, and a
// record that cannot be read refuses. A check writes nothing.
func TestAFirecrackerNodeIsRenamedOnlyOnceNothingIsLeftUnderItsBase(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	plantOwnedJail(t, base)

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err != nil {
		t.Fatalf("a start with no record: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "" {
		t.Fatalf("a check recorded %q", got)
	}

	if err := recordJailName(stateDir, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Errorf("a start under the recorded name: %v", err)
	}

	err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed")
	if err == nil || !strings.Contains(err.Error(), "1 of this deployment's microVMs are still under") ||
		!strings.Contains(err.Error(), `set node.name back to "epyc-1"`) {
		t.Fatalf("a rename over a base holding a jail = %v, want a refusal naming the old name", err)
	}

	// ANOTHER DEPLOYMENT'S JAIL IS NOT THIS NODE'S, under any name.
	if err := checkJailName(stateDir, base, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "epyc-renamed"); err != nil {
		t.Errorf("a rename over another deployment's jail: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(base, "firecracker-v1.16")); err != nil {
		t.Fatal(err)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-2"); err != nil {
		t.Fatalf("a rename over an empty base: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "epyc-1" {
		t.Errorf("the checks left the record naming %q, want epyc-1", got)
	}

	if err := os.WriteFile(filepath.Join(stateDir, jailNameFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-2"); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a record that is not one = %v, want a refusal saying it cannot tell", err)
	}
}

// A RENAME THE PLANE REFUSED CAN BE TAKEN BACK. A host first starting this version
// under a new name over its old name's microVMs has no record to hold it, and the plane
// refuses it; the name it ran as is then recorded only once the plane accepts what the
// host lists under it (the node's Ready), so setting the name back is not refused here
// for the name the plane turned away, and the name accepted is what later holds it.
func TestARenameThePlaneRefusedCanBeTakenBack(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	plantOwnedJail(t, base)

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err != nil {
		t.Fatalf("the renamed start: %v", err)
	}

	// THE PLANE REFUSES IT, so no Ready runs, and the name is set back.
	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Fatalf("the start set back to the old name was refused: %v", err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: stateDir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: base},
	}}

	ready := false
	jailNameReady(cfg, func() { ready = true })()

	if got := recordedJailName(t, stateDir); got != "epyc-1" || !ready {
		t.Fatalf("the accepted start recorded %q (ready %v), want epyc-1", got, ready)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err == nil {
		t.Fatal("a rename after the accepted name was recorded was not refused")
	}
}

// ONLY A FIRECRACKER NODE RECORDS ITS NAME, and every node's Ready runs.
func TestOnlyAFirecrackerNodesReadyRecordsItsName(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	cfg := &config.Config{Node: &config.NodeConfig{Name: "docker-1", Provider: config.ProviderDocker, StateDir: stateDir}}

	ready := false
	jailNameReady(cfg, func() { ready = true })()

	if got := recordedJailName(t, stateDir); got != "" || !ready {
		t.Fatalf("a Docker node's Ready recorded %q (ready %v), want nothing recorded and ready", got, ready)
	}
}

// THE NODE'S READY IS THE ONE THAT RECORDS ITS NAME: a loop given serveCache alone would
// leave the record unwritten and every rename unheld by it.
func TestTheNodesReadyRecordsItsName(t *testing.T) {
	t.Parallel()

	var found bool

	ast.Inspect(nodeFunc(t, "node.go", "Run").Body, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}

		if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Ready" {
			return true
		}

		if call, ok := kv.Value.(*ast.CallExpr); ok {
			if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "jailNameReady" {
				found = true
			}
		}

		return true
	})

	if !found {
		t.Fatal("Node.Run's loop options do not take Ready from jailNameReady")
	}
}

// A JAIL WHOSE OWNER CANNOT BE READ REFUSES A RENAME: could not tell is never none.
func TestARenameOverAnUnreadableJailIsRefused(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	if err := recordJailName(stateDir, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(base, "firecracker-v1.16",
		provider.InstanceName("22222222222222222222222222222222")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a rename over a jail whose owner cannot be read = %v, want a refusal", err)
	}
}

// THE NODE'S PROVIDER IS BUILT ONLY OVER THE NAME'S CHECK, which comes first: a renamed
// Firecracker node over a jail of its deployment is refused before anything of its
// provider is built and before its chroot base is recorded, so the start it came from
// still opens.
func TestTheNodesProviderIsBuiltOnlyOverItsName(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	if err := recordJailName(stateDir, "epyc-1"); err != nil {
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

	if got := recordedJailRoot(t, stateDir); got != "" {
		t.Errorf("a refused rename recorded the chroot base %q", got)
	}
}
