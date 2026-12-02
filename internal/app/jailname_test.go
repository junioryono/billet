package app

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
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
// refuses it; the name it runs as is recorded only once the plane accepts what the host
// lists under it (the loop's Recovered), so setting the name back is not refused here
// for the name the plane turned away, and the name accepted is what later holds it.
func TestARenameThePlaneRefusedCanBeTakenBack(t *testing.T) {
	t.Parallel()

	stateDir, base := t.TempDir(), t.TempDir()

	plantOwnedJail(t, base)

	renamed := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-renamed", Provider: config.ProviderFirecracker, StateDir: stateDir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: base},
	}}

	// THE RENAMED START BUILDS ITS PROVIDER, OR FAILS TO, and records no name either
	// way: whatever nodeProvider answers, it is not the plane's acceptance.
	_, err := nodeProvider(t.Context(), renamed, jailRootDeployment)
	if err != nil && strings.Contains(err.Error(), "now starts as") {
		t.Fatalf("the renamed start with no record was refused by the name: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "" {
		t.Fatalf("building the renamed start's provider recorded %q", got)
	}

	// THE PLANE REFUSES IT, so no recovery succeeds, and the name is set back.
	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-1"); err != nil {
		t.Fatalf("the start set back to the old name was refused: %v", err)
	}

	accepted := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: stateDir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: base},
	}}

	if err := jailNameRecorder(accepted)(); err != nil {
		t.Fatalf("record the accepted name: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "epyc-1" {
		t.Fatalf("the accepted start recorded %q, want epyc-1", got)
	}

	if err := checkJailName(stateDir, base, jailRootDeployment, "epyc-renamed"); err == nil {
		t.Fatal("a rename after the accepted name was recorded was not refused")
	}
}

// ONLY A FIRECRACKER NODE RECORDS ITS NAME.
func TestOnlyAFirecrackerNodeRecordsItsName(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	cfg := &config.Config{Node: &config.NodeConfig{Name: "docker-1", Provider: config.ProviderDocker, StateDir: stateDir}}

	if err := jailNameRecorder(cfg)(); err != nil {
		t.Fatalf("a Docker node's recorder: %v", err)
	}

	if got := recordedJailName(t, stateDir); got != "" {
		t.Fatalf("a Docker node recorded %q, want nothing", got)
	}
}

// A NAME THAT CANNOT BE RECORDED IS AN ERROR, which the loop takes as a recovery not
// finished, so the node takes no work under a name its record does not hold.
func TestANameThatCannotBeRecordedIsAnError(t *testing.T) {
	t.Parallel()

	notADir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{
		Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: notADir,
		Firecracker: &config.FirecrackerConfig{ChrootBase: t.TempDir()},
	}}

	if err := jailNameRecorder(cfg)(); err == nil {
		t.Fatal("a name recorded into a state directory that is a file answered nil")
	}
}

// A NAME ALREADY RECORDED NEEDS NO WRITE, so a state directory that can no longer be
// written (a full disk) does not keep a node its record already holds from taking work.
func TestANameAlreadyRecordedNeedsNoWrite(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()

	if err := recordJailName(stateDir, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(filepath.Join(stateDir, jailNameFile))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(stateDir, 0o700); err != nil {
			t.Errorf("give the state directory back for its removal: %v", err)
		}
	})

	if err := recordJailName(stateDir, "epyc-1"); err != nil {
		t.Fatalf("recording the name the record already holds: %v", err)
	}

	// THE SAME FILE, whoever runs this: root writes through 0500, so an error alone
	// would not show a rewrite.
	after, err := os.Stat(filepath.Join(stateDir, jailNameFile))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("recording the name the record already holds replaced the record (%v)", err)
	}

	// AND A CHANGE OF NAME STILL HAS TO BE WRITTEN, so it still fails there.
	if os.Geteuid() != 0 {
		if err := recordJailName(stateDir, "epyc-2"); err == nil {
			t.Fatal("a change of name into a directory that cannot be written answered nil")
		}
	}
}

// THE NODE'S LOOP RECORDS ITS NAME ON AN ACCEPTED RECOVERY: Node.Run gives the loop
// jailNameRecorder as Recovered, never as Ready, which a superseded process and a stop
// call with no recovery accepted (nodeclient's TestReadyWaitsForRecoveryAndADrainStillAnswers).
func TestTheNodeRecordsItsNameOnAnAcceptedRecovery(t *testing.T) {
	t.Parallel()

	keys := map[string]bool{}

	ast.Inspect(nodeFunc(t, "node.go", "Run").Body, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}

		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return true
		}

		if call, ok := kv.Value.(*ast.CallExpr); ok {
			if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "jailNameRecorder" {
				keys[key.Name] = true
			}
		}

		return true
	})

	if !keys["Recovered"] || len(keys) != 1 {
		t.Fatalf("Node.Run gives jailNameRecorder to %v, want Recovered alone", keys)
	}
}

// ONLY THE RECORDER WRITES THE NAME, so nothing a start does (a provider built, a
// check passed) records a name the plane has not accepted a list under.
func TestOnlyTheRecorderWritesTheName(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	var callers, recorders []string

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}

		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "recordJailName" {
						callers = append(callers, fn.Name.Name)
					}

					if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "jailNameRecorder" {
						recorders = append(recorders, fn.Name.Name)
					}
				}

				return true
			})
		}
	}

	if len(callers) != 1 || callers[0] != "jailNameRecorder" {
		t.Fatalf("recordJailName is called from %v, want jailNameRecorder alone", callers)
	}

	// AND THE RECORDER IS BUILT ONCE, in Node.Run, for its loop's Recovered
	// (TestTheNodeRecordsItsNameOnAnAcceptedRecovery holds which option it is).
	if len(recorders) != 1 || recorders[0] != "Run" {
		t.Fatalf("jailNameRecorder is built in %v, want Node.Run alone", recorders)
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
