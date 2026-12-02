package app

import (
	"reflect"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE SAYS IT PROVISIONS HOMES ONLY WHERE IT BUILT THEIR BACKEND, AND ONLY WHERE IT RUNS
// WORKSPACES (#513): a registration naming cephfs is one whose node.ceph.homes built.
func TestANodeSaysWhichHomesItProvisions(t *testing.T) {
	t.Parallel()

	homes := map[string]node.HomeAttacher{nodeapi.HomeBackendCephFS: cephHomes{}}

	runs := &nodeapi.WorkspaceCapability{Runs: true, Store: "ceph:fsid/pool"}
	if got := WorkspaceCapabilityWithHomes(runs, homes); !reflect.DeepEqual(got.Homes, []nodeapi.HomeBackend{{Kind: "cephfs"}}) ||
		got.Store != runs.Store || runs.Homes != nil {
		t.Errorf("a node running workspaces with cephfs homes says %+v (and its own %+v)", got, runs)
	}

	if got := WorkspaceCapabilityWithHomes(runs, nil); got.Homes != nil {
		t.Errorf("a node with no homes says %+v", got.Homes)
	}

	builds := &nodeapi.WorkspaceCapability{Builds: true}
	if got := WorkspaceCapabilityWithHomes(builds, homes); got.Homes != nil {
		t.Errorf("a node that runs no workspace says it provisions homes: %+v", got.Homes)
	}

	if WorkspaceCapabilityWithHomes(nil, homes) != nil {
		t.Error("a node with no workspace capability was given one")
	}
}

// A NODE WITHOUT node.ceph.homes PROVISIONS NONE, AND ONE WHOSE BLOCK CANNOT BE BUILT DOES
// NOT START, rather than say it runs workspaces it can give no home.
func TestANodesHomesAreItsCephHomesBlock(t *testing.T) {
	t.Parallel()

	for _, cfg := range []*config.Config{{}, {Node: &config.NodeConfig{}},
		{Node: &config.NodeConfig{Ceph: &config.CephConfig{}}}} {
		if homes, err := NodeHomes(cfg, "0123456789abcdef0123456789abcdef"); err != nil || len(homes) != 0 {
			t.Errorf("a node with no homes block provisions %v, %v", homes, err)
		}
	}

	broken := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{User: "billet",
		Homes: &config.CephHomesConfig{FS: "homes"}}}}

	if _, err := NodeHomes(broken, "0123456789abcdef0123456789abcdef"); err == nil ||
		!strings.Contains(err.Error(), "node.ceph.homes") {
		t.Errorf("a homes block that cannot be built answered %v", err)
	}
}
