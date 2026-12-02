package config

import (
	"strings"
	"testing"
)

// A HOMES BLOCK NAMES A BACKEND BILLET KEEPS HOMES ON, AND ITS ABSENCE IS NO HOME (#513).
func TestHomesNameABackendBilletKeepsHomesOn(t *testing.T) {
	t.Parallel()

	if errs := validateHomes(&HomesConfig{Backend: HomesBackendCephFS}); len(errs) != 0 {
		t.Errorf("a cephfs block was refused: %v", errs)
	}

	if errs := validateHomes(nil); len(errs) != 0 {
		t.Errorf("no block was refused: %v", errs)
	}

	for _, backend := range []string{"", "CephFS", "efs", "nfs"} {
		errs := validateHomes(&HomesConfig{Backend: backend})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "server.workspaces.homes.backend") {
			t.Errorf("backend %q: %v", backend, errs)
		}
	}

	var none *WorkspacesConfig
	if got := none.HomesBackend(); got != "" {
		t.Errorf("no workspaces block keeps homes on %q", got)
	}

	if got := (&WorkspacesConfig{}).HomesBackend(); got != "" {
		t.Errorf("no homes block keeps homes on %q", got)
	}

	if got := (&WorkspacesConfig{Homes: &HomesConfig{Backend: HomesBackendCephFS}}).HomesBackend(); got != "cephfs" {
		t.Errorf("a cephfs block keeps homes on %q", got)
	}
}

// THE BLOCK IS READ FROM billet.yaml, under server.workspaces, and a backend that is not
// one refuses the file.
func TestHomesAreReadFromTheWorkspacesBlock(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"homes:\n  backend: cephfs\n")))
	if err != nil {
		t.Fatalf("a cephfs homes block was refused: %v", err)
	}

	if got := cfg.Server.Workspaces.HomesBackend(); got != HomesBackendCephFS {
		t.Errorf("homes are on %q", got)
	}

	if _, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"homes:\n  backend: nfs\n"))); err == nil ||
		!strings.Contains(err.Error(), `server.workspaces.homes.backend "nfs"`) {
		t.Errorf("a backend billet keeps no home on loaded: %v", err)
	}
}
