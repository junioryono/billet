package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// A RUN NEEDS A POSITIVE WAIT, refused before anything starts: its compute barrier takes
// its bound from --wait, and a drain given none waits forever.
func TestARunRefusesAWaitWithNoLength(t *testing.T) {
	t.Parallel()

	for _, wait := range []string{"0s", "-1m"} {
		err := cmdAcceptanceRun(t.Context(), processEnv(), []string{
			"--workspace", filepath.Join(t.TempDir(), "never-made"), "--wait", wait,
		})
		if err == nil || !strings.Contains(err.Error(), "positive bound") {
			t.Errorf("--wait %s answered %v, want a refusal of a wait with no length", wait, err)
		}
	}
}

// STOPPED IS PROVED BY THE SERVICES' OWN LOCKS: a run's control plane or node that still
// holds its lock is live, whatever the run that started it said, and only when both
// locks can be taken has the run stopped. A node draining past `acceptance run`'s stop
// grace outlives the lock the run was handed, so that lock is not the proof.
func TestStoppedIsProvedByTheServicesOwnLocks(t *testing.T) {
	t.Parallel()

	ws := deriveForTest(t, writeAcceptanceBase(t, acceptanceBaseConfig), filepath.Join(t.TempDir(), "acc"))
	cfg, err := config.Load(ws.ConfigPath)
	if err != nil {
		t.Fatalf("load the derived config: %v", err)
	}
	if ws.DeploymentID == "" || cfg.Server == nil || cfg.Node == nil || cfg.Node.LockDir == "" {
		t.Fatalf("the derived workspace lacks what this test holds: %+v", ws)
	}

	if err := acceptanceStopped(cfg, ws.DeploymentID); err != nil {
		t.Fatalf("a run with neither service alive: %v", err)
	}
	// AND ASKING MADE NOTHING the services would later have to open.
	nodeLock, err := state.DeploymentLockPath(cfg.Node.LockDir, ws.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{state.DirectoryLockPath(cfg.Server.IdentityDir), nodeLock,
		state.NodeStateLockPath(cfg.Node.StateDir)} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("asking created %s: %v", path, err)
		}
	}

	plane, err := state.LockStateDir(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatalf("hold the control plane's lock: %v", err)
	}
	if err := acceptanceStopped(cfg, ws.DeploymentID); !errors.Is(err, errAcceptanceLive) {
		t.Errorf("a control plane holding its lock answered %v, want it live", err)
	}
	if err := plane.Release(); err != nil {
		t.Fatal(err)
	}

	node, err := state.LockDeployment(ws.DeploymentID, state.LockOptions{Dir: cfg.Node.LockDir})
	if err != nil {
		t.Fatalf("hold the node's lock: %v", err)
	}
	if err := acceptanceStopped(cfg, ws.DeploymentID); !errors.Is(err, errAcceptanceLive) {
		t.Errorf("a node holding its lock answered %v, want it live", err)
	}
	if err := node.Release(); err != nil {
		t.Fatal(err)
	}

	// THE NODE'S STATE DIRECTORY LOCK ALONE IS A LIVE NODE (#982).
	nodeState, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		t.Fatalf("hold the node's state directory lock: %v", err)
	}
	if err := acceptanceStopped(cfg, ws.DeploymentID); !errors.Is(err, errAcceptanceLive) {
		t.Errorf("a node holding its state directory's lock answered %v, want it live", err)
	}
	if err := nodeState.Release(); err != nil {
		t.Fatal(err)
	}

	if err := acceptanceStopped(cfg, ""); err == nil || errors.Is(err, errAcceptanceLive) {
		t.Errorf("a workspace with no deployment id answered %v, want could not tell", err)
	}
	if err := acceptanceStopped(cfg, ws.DeploymentID); err != nil {
		t.Errorf("once both locks are released: %v", err)
	}

	// A NODE ALLOWED TO RUN UNLOCKED is not proved stopped by free locks: an older node
	// never takes the state directory's and may hold no deployment lock. It is live while
	// it holds its state directory's.
	unlocked := *cfg.Node
	unlocked.AllowUnlockedDeployment = true
	loose := *cfg
	loose.Node = &unlocked
	if err := acceptanceStopped(&loose, ws.DeploymentID); err == nil || errors.Is(err, errAcceptanceLive) {
		t.Errorf("a node allowed to run unlocked, its locks free, answered %v, want could not tell", err)
	}
	nodeState, err = state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := nodeState.Release(); err != nil {
			t.Error(err)
		}
	}()
	if err := acceptanceStopped(&loose, ws.DeploymentID); !errors.Is(err, errAcceptanceLive) {
		t.Errorf("a node allowed to run unlocked, holding its state directory, answered %v, want it live", err)
	}
}
