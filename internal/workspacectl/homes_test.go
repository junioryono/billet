package workspacectl

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A WORKSPACE'S HOME IS NAMED BY ITS OWNER'S GITHUB IDS OR NOT AT ALL (#513): none where
// homes are not configured, and none for an owner whose ids were never recorded, whose
// workspace the controller then never starts.
func TestAHomeIsNamedByTheOwnersIDsOrNotAtAll(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{OwnerID: 7, OrganisationID: 42}

	got := homeDelivery(nodeapi.HomeBackendCephFS, ws)
	if got == nil || got.Backend != nodeapi.HomeBackendCephFS || got.Owner != (nodeapi.HomeOwner{Org: 42, User: 7}) {
		t.Errorf("the home is %+v, want cephfs for org 42 user 7", got)
	}

	if err := got.Check(); err != nil {
		t.Errorf("the home a start carries is refused by the wire: %v", err)
	}

	for name, c := range map[string]struct {
		backend string
		ws      workspace.Workspace
	}{
		"no homes configured": {"", ws},
		"no owner id":         {nodeapi.HomeBackendCephFS, workspace.Workspace{OrganisationID: 42}},
		"no organisation id":  {nodeapi.HomeBackendCephFS, workspace.Workspace{OwnerID: 7}},
	} {
		if got := homeDelivery(c.backend, c.ws); got != nil {
			t.Errorf("%s: a home %+v", name, got)
		}
	}
}
