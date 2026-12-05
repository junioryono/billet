package workspacectl

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// WHY A HOME PERSISTS NOTHING, AND WHETHER IT IS WRITTEN (#1339): a resume says nothing new;
// nor does a start asked again, either way, since the VMM its answer names may be one an
// earlier send restored at another wire; a first start records what it proves.
func TestAHomePersistReasonIsRecordedOnlyWhereAStartProvesIt(t *testing.T) {
	t.Parallel()

	unsupported := &nodeapi.WorkspaceResult{HomePersistUnsupported: true}
	launch, fork, resume := nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork, nodeapi.CommandWorkspaceResume

	for _, tc := range []struct {
		name                           string
		kind                           nodeapi.CommandKind
		home, carried, first, configed bool
		wire                           int
		res                            *nodeapi.WorkspaceResult
		want                           workspace.HomePersistRefusal
		write                          bool
	}{
		{"a first launch its guest reads", launch, true, true, true, true, nodeapi.VersionHomePersist, nil, "", true},
		{"a first fork its guest reads", fork, true, true, true, true, nodeapi.VersionHomePersist, nil, "", true},
		{"a first launch to an older node", launch, true, false, true, true, nodeapi.VersionHomePersist - 1, nil,
			workspace.HomePersistNodePredates, true},
		{"a first launch carrying nothing at the wire", launch, true, false, true, true, nodeapi.VersionHomePersist, nil,
			workspace.HomePersistNodePredates, true},
		{"a first launch of an older golden", launch, true, true, true, true, nodeapi.VersionHomePersist, unsupported,
			workspace.HomePersistGoldenPredates, true},
		{"a launch asked again its guest reads", launch, true, true, false, true, nodeapi.VersionHomePersist, nil, "",
			false},
		{"a launch asked again of an older golden", launch, true, true, false, true, nodeapi.VersionHomePersist,
			unsupported, workspace.HomePersistGoldenPredates, false},
		{"a launch asked again of an older node", launch, true, false, false, true, nodeapi.VersionHomePersist - 1,
			nil, workspace.HomePersistNodePredates, false},
		{"a resume", resume, true, false, true, true, nodeapi.VersionHomePersist, unsupported, "", false},
		{"no home", launch, false, false, true, true, nodeapi.VersionHomePersist, nil, "", true},
		{"nothing configured", launch, true, false, true, false, nodeapi.VersionHomePersist - 1, unsupported, "", true},
	} {
		why, write := homePersistReason(tc.kind, tc.home, tc.carried, tc.wire, tc.first, tc.configed, tc.res)
		if why != tc.want || write != tc.write {
			t.Errorf("%s: %q, write %t; want %q, write %t", tc.name, why, write, tc.want, tc.write)
		}
	}
}

// THE LIST RIDES A LAUNCH'S OR A FORK'S HOME AT THE WIRE ALONE, as a copy: never a resume's,
// never below the wire, never without a home or a list, and the home it was given is unchanged.
func TestTheListRidesOnlyALaunchOrAForkAtTheWire(t *testing.T) {
	t.Parallel()

	c := &Controller{Requests: &Requests{cfg: &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesEFS,
		Persist: []string{".aws/sso"}}}}}
	home := &nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 1, User: 2}}}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork} {
		got, carried := c.withHomePersist(home, kind, nodeapi.VersionHomePersist)
		if !carried || got == home || len(got.Home.Persist) != 1 || got.Home.Persist[0] != ".aws/sso" {
			t.Errorf("a %s at the wire carries %+v (%t), want the list on a copy", kind, got.Home, carried)
		}
	}

	if len(home.Home.Persist) != 0 {
		t.Error("the home the controller sends again was changed")
	}

	for name, call := range map[string]func() (*nodeapi.WorkspaceDelivery, bool){
		"a resume": func() (*nodeapi.WorkspaceDelivery, bool) {
			return c.withHomePersist(home, nodeapi.CommandWorkspaceResume, nodeapi.Version)
		},
		"below wire": func() (*nodeapi.WorkspaceDelivery, bool) {
			return c.withHomePersist(home, nodeapi.CommandWorkspaceLaunch, nodeapi.VersionHomePersist-1)
		},
		"no list": func() (*nodeapi.WorkspaceDelivery, bool) {
			return (&Controller{Requests: &Requests{}}).withHomePersist(home, nodeapi.CommandWorkspaceLaunch, nodeapi.Version)
		},
	} {
		if got, carried := call(); carried || got != home {
			t.Errorf("%s carries the list (%t, %+v)", name, carried, got)
		}
	}

	if got, carried := c.withHomePersist(nil, nodeapi.CommandWorkspaceLaunch, nodeapi.Version); carried || got != nil {
		t.Errorf("a start with no home carries %+v (%t)", got, carried)
	}
}
