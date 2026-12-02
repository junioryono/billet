package app

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE SAYS IT PROVISIONS HOMES ONLY WHERE IT BUILT THEIR BACKEND, AND ONLY WHERE IT RUNS
// WORKSPACES (#513): a registration naming cephfs is one whose node.ceph.homes built.
func TestANodeSaysWhichHomesItProvisions(t *testing.T) {
	t.Parallel()

	homes := map[string]node.HomeAttacher{config.HomesCephFS: cephHomes{}}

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

// A NODE WITHOUT node.ceph.homes CARRIES NONE, AND ONE WHOSE BLOCK CANNOT BE BUILT DOES
// NOT START, rather than say it runs workspaces it can give no home.
func TestANodesHomesAreItsCephHomesBlock(t *testing.T) {
	t.Parallel()

	for _, cfg := range []*config.Config{{}, {Node: &config.NodeConfig{}},
		{Node: &config.NodeConfig{Ceph: &config.CephConfig{}}}} {
		if homes, err := NodeHomes(cfg); err != nil || len(homes) != 0 {
			t.Errorf("a node with no homes block provisions %v, %v", homes, err)
		}
	}

	broken := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{User: "billet",
		Homes: &config.CephHomesConfig{PublicNetwork: []string{"10.20.0.5/24"}}}}}

	if _, err := NodeHomes(broken); err == nil ||
		!strings.Contains(err.Error(), "node.ceph.homes") {
		t.Errorf("a homes block that cannot be built answered %v", err)
	}
}

// A NODE HANDS ITS GUEST THE KEY THE CONTROL PLANE AUTHORIZED FOR THE COMPUTE AND HOLDS
// NOTHING ELSE (#1157): a start carrying no key, one whose key names another compute, or
// one naming a monitor its guest could not reach is refused; and its release asks nothing,
// since the control plane revokes the key.
func TestANodesCephHomeIsTheKeyItWasHanded(t *testing.T) {
	t.Parallel()

	homes, err := NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{User: "billet",
		Homes: &config.CephHomesConfig{PublicNetwork: []string{"10.20.0.0/24"}}}}})
	if err != nil {
		t.Fatalf("NodeHomes: %v", err)
	}

	attacher := homes[config.HomesCephFS]
	if attacher == nil {
		t.Fatal("a node with node.ceph.homes carries no cephfs home")
	}

	key := func() *agentauth.Home {
		return &agentauth.Home{FSID: cephTestFSID, Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
			FS: "homes", Path: "/volumes/billet/h1/x", Entity: "billet-home-homes-billet-h1-" + cephCompute,
			Key: agentauth.Secret(cephTestKey)}
	}

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}, Ceph: key()}

	att, err := attacher.Attach(t.Context(), cephCompute, req)
	if err != nil || att.Guest.Ceph == nil || att.Guest.Ceph.Key.Reveal() != cephTestKey ||
		len(att.Storage) != 1 || att.Storage[0].String() != "10.20.0.0/24" || att.Where != cephHomesWhere {
		t.Fatalf("Attach = %+v, %v, want the key handed on with the public network", att, err)
	}

	for name, change := range map[string]func(*agentauth.HomeRequest){
		"no key":        func(r *agentauth.HomeRequest) { r.Ceph = nil },
		"another's key": func(r *agentauth.HomeRequest) { r.Ceph.Entity = "billet-home-homes-billet-h1-ffff" },
		"a monitor outside": func(r *agentauth.HomeRequest) {
			r.Ceph.Monitors[0] = netip.MustParseAddrPort("10.30.0.5:3300")
		},
	} {
		r := req
		r.Ceph = key()
		change(&r)

		if _, err := attacher.Attach(t.Context(), cephCompute, r); err == nil {
			t.Errorf("%s was attached", name)
		} else if strings.Contains(err.Error(), cephTestKey) {
			t.Errorf("%s: the refusal quotes the key: %v", name, err)
		}
	}

	if where, err := attacher.Where(t.Context()); err != nil || where != cephHomesWhere {
		t.Errorf("Where = %q, %v", where, err)
	}

	if err := attacher.Detach(t.Context(), cephCompute, agentauth.HomeRequest{Backend: config.HomesCephFS,
		Owner: agentauth.Owner{Org: 42, User: 7}}); err != nil {
		t.Errorf("a release asked something of a node that holds nothing: %v", err)
	}
}
