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

const jailRootDeployment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// plantOwnedJail makes one of deployment's jails under base, as the jailer and the
// provider leave one.
func plantOwnedJail(t *testing.T, base string) {
	t.Helper()

	dir := filepath.Join(base, "firecracker-v1.16", provider.InstanceName("11111111111111111111111111111111"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "billet-owner"), []byte(jailRootDeployment+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// recordedJailRoot reads the base the record names, or "" with none.
func recordedJailRoot(t *testing.T, stateDir string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(stateDir, jailRootFile))
	if os.IsNotExist(err) {
		return ""
	} else if err != nil {
		t.Fatal(err)
	}

	var rec jailRootRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}

	return rec.ChrootBase
}

// A NODE'S CHROOT BASE MOVES ONLY ONCE NOTHING OF ITS DEPLOYMENT IS LEFT UNDER THE OLD
// ONE (#1085): the provider looks under its configured base alone, so a VMM left under
// the other would be answered gone while it runs. The first start records the base; a
// move over a base still holding a jail is refused and keeps the old record; a move
// over an empty one is recorded; a record that cannot be read refuses.
func TestAChrootBaseMovesOnlyOnceNothingIsLeftUnderTheOldOne(t *testing.T) {
	t.Parallel()

	stateDir, old, moved := t.TempDir(), t.TempDir(), t.TempDir()

	if err := holdJailRoot(stateDir, old, jailRootDeployment); err != nil {
		t.Fatalf("the first start: %v", err)
	}

	if got := recordedJailRoot(t, stateDir); got != filepath.Clean(old) {
		t.Fatalf("the first start recorded %q, want %q", got, old)
	}

	plantOwnedJail(t, old)

	if err := holdJailRoot(stateDir, old, jailRootDeployment); err != nil {
		t.Errorf("a start under the same base: %v", err)
	}

	err := holdJailRoot(stateDir, moved, jailRootDeployment)
	if err == nil || !strings.Contains(err.Error(), "1 of this deployment's microVMs are still under") {
		t.Fatalf("a move over a base still holding a jail = %v, want a refusal counting it", err)
	}

	if got := recordedJailRoot(t, stateDir); got != filepath.Clean(old) {
		t.Errorf("a refused move recorded %q, want the old %q kept", got, old)
	}

	if err := os.RemoveAll(filepath.Join(old, "firecracker-v1.16")); err != nil {
		t.Fatal(err)
	}

	if err := holdJailRoot(stateDir, moved, jailRootDeployment); err != nil {
		t.Fatalf("a move over an empty base: %v", err)
	}

	if got := recordedJailRoot(t, stateDir); got != filepath.Clean(moved) {
		t.Errorf("a move over an empty base recorded %q, want %q", got, moved)
	}

	if err := os.WriteFile(filepath.Join(stateDir, jailRootFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := holdJailRoot(stateDir, moved, jailRootDeployment); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a record that is not one = %v, want a refusal saying it cannot tell", err)
	}
}

// A JAIL WHOSE OWNER CANNOT BE READ UNDER THE OLD BASE REFUSES THE MOVE: could not tell
// is never none.
func TestAMoveOverAnUnreadableBaseIsRefused(t *testing.T) {
	t.Parallel()

	stateDir, old, moved := t.TempDir(), t.TempDir(), t.TempDir()

	if err := holdJailRoot(stateDir, old, jailRootDeployment); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(old, "firecracker-v1.16",
		provider.InstanceName("22222222222222222222222222222222")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := holdJailRoot(stateDir, moved, jailRootDeployment); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a move over a jail whose owner cannot be read = %v, want a refusal", err)
	}
}

// THE NODE'S PROVIDER IS BUILT ONLY OVER THE CHECK: a Firecracker node whose base moved
// over a jail is refused before anything of its provider is built.
func TestTheNodesProviderIsBuiltOnlyOverItsJailRoot(t *testing.T) {
	t.Parallel()

	stateDir, old, moved := t.TempDir(), t.TempDir(), t.TempDir()

	if err := holdJailRoot(stateDir, old, jailRootDeployment); err != nil {
		t.Fatal(err)
	}

	plantOwnedJail(t, old)

	cfg := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: stateDir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: moved},
	}}

	if _, err := nodeProvider(t.Context(), cfg, jailRootDeployment); err == nil ||
		!strings.Contains(err.Error(), "chroot_base moved") {
		t.Errorf("nodeProvider over a moved base = %v, want its refusal", err)
	}
}
