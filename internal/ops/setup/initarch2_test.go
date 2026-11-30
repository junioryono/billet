package setup

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// --arch IS FOR ANOTHER MACHINE'S DOCKER OR FIRECRACKER BLOCK ONLY: on a
// generation for this machine, whose node registers its own, a stated one would
// make tiers that place nowhere, so it is refused; and the re-emit an emission
// prints states it again (TestAnotherMachinesArchitectureIsStatedNotGuessed).
func TestArchIsOnlyForAnotherMachineAndTravelsWithTheReEmit(t *testing.T) {
	onAReferenceMac(t)

	local := []string{"--config", filepath.Join(t.TempDir(), "billet.yaml"), "--org", "acme",
		"--runner-group", testTrialGroup, "--workflow", testTrialWorkflow, "--arch", "x64"}

	var err error
	_ = captureStderr(t, func() { _ = capture(t, func() { err = Init(t.Context(), processEnv(), local) }) })
	if err == nil || !strings.Contains(err.Error(), "another machine") {
		t.Errorf("--arch on a generation for this machine was not refused: %v", err)
	}

	// AN EMPTY ONE IS STILL STATED, as an unset variable in a script would state
	// it, and is refused the same way rather than read as absent.
	empty := slices.Clone(local)
	empty[len(empty)-1] = ""
	_ = captureStderr(t, func() { _ = capture(t, func() { err = Init(t.Context(), processEnv(), empty) }) })
	if err == nil || !strings.Contains(err.Error(), "another machine") {
		t.Errorf("an empty --arch on a generation for this machine was not refused: %v", err)
	}

	// ON THE BLOCK IT IS FOR, an empty one is refused as a value it cannot use,
	// not read as absent and answered with this machine's or a request for one.
	declared := append(emitAnsibleArgs(filepath.Join(t.TempDir(), "billet.yaml")),
		"--max-vcpu", "8", "--max-memory", "32GiB", "--arch", "")
	_ = captureStderr(t, func() { _ = capture(t, func() { err = Init(t.Context(), processEnv(), declared) }) })
	if err == nil || !strings.Contains(err.Error(), `--arch is ""`) {
		t.Errorf("an empty --arch on another machine's block was not refused as a value: %v", err)
	}
}
