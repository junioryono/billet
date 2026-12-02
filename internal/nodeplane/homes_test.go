package nodeplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// HOMES COUNT ONLY AT THE WIRE THAT CARRIES THEM: a pairing below VersionHomes is taken
// to attach none, and the rest of what it said is kept.
func TestAHomesCapabilityCountsOnlyAtTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Suspends: true,
		Browsers: true, Homes: []nodeapi.HomeBackend{{Kind: config.HomesEFS}}}

	below := negotiatedWorkspaces(said, nodeapi.VersionHomes-1)
	if below.Homes != nil || !below.Runs || !below.Browsers {
		t.Errorf("a capability negotiated at %d was %+v, want it whole but for its homes", nodeapi.VersionHomes-1, below)
	}

	if at := negotiatedWorkspaces(said, nodeapi.VersionHomes); !at.ServesHome(config.HomesEFS) {
		t.Errorf("a capability negotiated at %d lost its homes: %+v", nodeapi.VersionHomes, at)
	}
}

// ON A DEPLOYMENT WHOSE WORKSPACES HAVE HOMES, A NODE THAT DOES NOT ATTACH ITS BACKEND RUNS
// NO WORKSPACE, so placement never picks it (#513); one that lists it does; and a
// deployment with no homes places as before. A browser session needs no home.
func TestANodeThatAttachesNoHomeOfTheBackendRunsNoWorkspace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, deploymentHomes string
		version               int
		homes                 []nodeapi.HomeBackend
		wantRuns              bool
	}{
		{"homes listed", config.HomesEFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: config.HomesEFS}}, true},
		{"none listed", config.HomesEFS, nodeapi.VersionHomes, nil, false},
		{"another listed", config.HomesEFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: config.HomesCephFS}},
			false},
		{"listed below the wire", config.HomesEFS, nodeapi.VersionHomes - 1,
			[]nodeapi.HomeBackend{{Kind: config.HomesEFS}}, false},
		{"a deployment without homes", "", nodeapi.VersionHomes, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg),
				WithHomes(tc.deploymentHomes))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
				Browsers: true, Homes: tc.homes}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got := reg.last
			reg.mu.Unlock()

			if got.RunsWorkspaces != tc.wantRuns {
				t.Errorf("RunsWorkspaces = %v, want %v", got.RunsWorkspaces, tc.wantRuns)
			}

			if !got.RunsBrowsers || !got.BuildsGoldens {
				t.Errorf("a node's homes changed what else it does: %+v", got)
			}
		})
	}
}
