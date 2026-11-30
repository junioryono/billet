package app

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// nodeOnStateDir is a node with no lock_dir of its own, so its deployment lock goes
// where the environment says: the case #982 is about.
func nodeOnStateDir(stateDir string) *config.Config {
	return &config.Config{Node: &config.NodeConfig{Name: "host-1", StateDir: stateDir}}
}

// setUserDirs points the per-user default lock directory somewhere of its own: HOME
// on darwin, XDG_STATE_HOME elsewhere, so both are set.
func setUserDirs(t *testing.T, root string) {
	t.Helper()

	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
}

// TWO NODES ON ONE STATE DIRECTORY COLLIDE WHATEVER THEIR ENVIRONMENT (#982). With
// node.lock_dir unset, each process's deployment lock follows its own HOME or
// XDG_STATE_HOME, so two started with different ones took a lock each and both ran,
// managing the same compute under one identity. The state directory's own lock is
// where they meet. Not parallel: it sets the process's environment.
func TestTwoNodesOnOneStateDirectoryCollideWhateverTheirEnvironment(t *testing.T) {
	stateDir := t.TempDir()

	setUserDirs(t, t.TempDir())

	_, first, err := ClaimNodeDeployment(nodeOnStateDir(stateDir), nil)
	if err != nil {
		t.Fatalf("the first node could not claim: %v", err)
	}

	t.Cleanup(func() {
		if err := first.Release(); err != nil {
			t.Errorf("release: %v", err)
		}
	})

	elsewhere := t.TempDir()
	setUserDirs(t, elsewhere)

	// THE TWO DEPLOYMENT LOCKS REALLY ARE APART, or this test would pass on the
	// deployment lock's collision and prove nothing about the state directory's.
	id, known, err := state.PeekDeploymentID(stateDir)
	if err != nil || !known {
		t.Fatalf("the first claim left no identity to read: %v", err)
	}

	secondPath, err := state.DeploymentLockPath("", id)
	if err != nil {
		t.Fatal(err)
	}

	if secondPath == first.Path() || !strings.HasPrefix(secondPath, elsewhere) {
		t.Fatalf("the second process's deployment lock would be %s beside the first's %s; the "+
			"environment did not separate them", secondPath, first.Path())
	}

	if _, _, err := ClaimNodeDeployment(nodeOnStateDir(stateDir), nil); !errors.Is(err, state.ErrNodeStateLocked) {
		t.Fatalf("a second node on the same state directory, with another HOME, was not refused by the "+
			"state directory's lock: %v", err)
	}

	if _, err := os.Stat(secondPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused node took or created its deployment lock (%s: %v); the state directory's "+
			"lock must refuse it before anything else is touched", secondPath, err)
	}
}

// A RELEASED CLAIM CAN BE TAKEN AGAIN, which is the upgrade probe's sequence: the live
// node stops, the candidate claims and releases, the new node claims.
func TestAReleasedNodeClaimCanBeTakenAgain(t *testing.T) {
	t.Parallel()

	cfg := claimConfig(t, t.TempDir(), t.TempDir())

	for i := range 3 {
		_, lock, err := ClaimNodeDeployment(cfg, nil)
		if err != nil {
			t.Fatalf("claim %d: %v", i+1, err)
		}

		if lock.StatePath() != state.NodeStateLockPath(cfg.Node.StateDir) {
			t.Fatalf("the state lock is at %q, not in the state directory", lock.StatePath())
		}

		if err := lock.Release(); err != nil {
			t.Fatalf("release %d: %v", i+1, err)
		}
	}
}

// A FAILED CLAIM GIVES BACK THE STATE DIRECTORY'S LOCK, or a node that could not take
// its deployment lock once would be refused by its own state directory ever after.
func TestAClaimRefusedAfterTheStateLockGivesItBack(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()

	if _, _, err := ClaimNodeDeployment(claimConfig(t, stateDir, blocker), nil); err == nil {
		t.Fatal("a deployment lock with nowhere to go was taken")
	}

	held, err := state.LockHeld(state.NodeStateLockPath(stateDir))
	if err != nil || held {
		t.Fatalf("after a refused claim the state directory's lock is held %v (%v)", held, err)
	}
}

// The node-state lock's second process: a helper that claims and holds, under its own
// environment.
const (
	nodeLockHelperEnv   = "BILLET_TEST_NODE_STATE_HELPER_DIR"
	nodeLockHelperReady = "HELPER-HOLDS-THE-NODE-CLAIM"
)

// TestNodeStateLockHelperProcess is not a test. It is the child: it claims the node on
// the directory it was named, announces it, and holds until its stdin closes or it is
// killed.
func TestNodeStateLockHelperProcess(t *testing.T) {
	dir := os.Getenv(nodeLockHelperEnv)
	if dir == "" {
		t.Skip("not the helper process")
	}

	_, lock, err := ClaimNodeDeployment(nodeOnStateDir(dir), nil)
	if err != nil {
		t.Fatalf("helper could not claim: %v", err)
	}

	defer func() {
		if err := lock.Release(); err != nil {
			t.Errorf("helper could not release: %v", err)
		}
	}()

	if _, err := os.Stdout.WriteString(nodeLockHelperReady + "\n"); err != nil {
		t.Fatalf("helper could not announce: %v", err)
	}

	// THE READ WAITS for the parent to close the pipe or kill this process; its end is
	// the answer, whatever error it carries.
	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
		return
	}
}

// A REAL SECOND PROCESS WITH ANOTHER HOME IS REFUSED, AND THE LOCK DIES WITH IT (#982).
// The in-process test above cannot rule out a lock that only excludes within one
// process; this one crosses the boundary the lock exists for. Not parallel: it sets the
// process's environment.
func TestANodeInAnotherProcessWithAnotherHomeIsRefused(t *testing.T) {
	stateDir := t.TempDir()

	helper := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNodeStateLockHelperProcess$", "-test.v")
	helperRoot := t.TempDir()
	helper.Env = append(os.Environ(), nodeLockHelperEnv+"="+stateDir,
		"HOME="+filepath.Join(helperRoot, "home"), "XDG_STATE_HOME="+filepath.Join(helperRoot, "state"))

	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}

	// REAPED HOWEVER THE TEST ENDS. Each step fails once the test has killed the helper
	// itself, so this reports and decides nothing: it makes sure no child outlives the run.
	t.Cleanup(func() {
		_ = stdin.Close()

		if err := helper.Process.Kill(); err != nil {
			t.Logf("kill the helper: %v", err)
		}

		if err := helper.Wait(); err != nil {
			t.Logf("reap the helper: %v", err)
		}
	})

	ready := make(chan bool, 1)

	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), nodeLockHelperReady) {
				ready <- true

				return
			}
		}

		ready <- false
	}()

	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("the helper exited without claiming, so this test proves nothing")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the helper never announced its claim")
	}

	setUserDirs(t, t.TempDir())

	if _, _, err := ClaimNodeDeployment(nodeOnStateDir(stateDir), nil); !errors.Is(err, state.ErrNodeStateLocked) {
		t.Fatalf("a node in another process, with another HOME, started on the same state directory: %v", err)
	}

	// KILLED WITH STDIN OPEN, so nothing in the helper releases on its way out: the
	// kernel frees the lock, which is what makes a crashed node restartable.
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	if err := helper.Wait(); err == nil {
		t.Fatal("the helper exited cleanly despite being killed, so it released the lock itself")
	}

	_, lock, err := ClaimNodeDeployment(nodeOnStateDir(stateDir), nil)
	if err != nil {
		t.Fatalf("the state directory stayed locked after its holder was killed: %v", err)
	}

	if err := lock.Release(); err != nil {
		t.Errorf("release: %v", err)
	}
}
