package node

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE THAT ATTACHES NO HOMES REFUSES ONE, UNASKED, rather than start a workspace
// without its owner's home (#513): it lists no homes backend, so the plane never places
// it a workspace with one, and a home that reaches it anyway starts nothing.
func TestAHomeANodeCannotAttachIsRefusedUnasked(t *testing.T) {
	t.Parallel()

	r, host := secretsRunner(t)

	home := nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
			MountTargets:   []string{"10.2.1.10"}, UID: 1000000001, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: nodeapi.NewCredential("home-secret-delivered"),
			SessionToken:    nodeapi.NewCredential("home-token-delivered"), ExpiresAt: time.Now().Add(time.Hour),
		},
	}}

	cmd := aLaunch()
	cmd.Repository = "acme/web"
	cmd.Deliveries = []nodeapi.WorkspaceDelivery{aDelivered(), home}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "provisions no home on that backend") || strings.Contains(res.Error, "home-secret") ||
		strings.Contains(res.Error, "home-token") {
		t.Fatalf("a home this node cannot attach = %+v (%s), want refused, quoting no credential", res.Workspace,
			res.Error)
	}

	if n := len(host.specs()); n != 0 {
		t.Errorf("a refused home asked the backend %d starts", n)
	}

	// NOT ATTEMPTED, which the plane reads to place the start elsewhere.
	if !res.Workspace.NotAttempted || res.Workspace.Stopped || res.Workspace.NothingStarted {
		t.Errorf("a home this node cannot attach answered %+v, want not attempted and nothing else", res.Workspace)
	}
}
