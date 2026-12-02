package app

import (
	"runtime"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

// nodeUpgradeRoot is the upgrade root a node reads its host's claim under: the
// one billet host-upgrade claims on this platform, named once so the node's
// wiring and its test name the same root.
var nodeUpgradeRoot = upgradeclaim.RootFor(runtime.GOOS)

// UpgradeClaimReport is a claim as the node wire carries it (#1256).
func UpgradeClaimReport(c upgradeclaim.Claim) nodeapi.UpgradeClaimRequest {
	return nodeapi.UpgradeClaimRequest{
		State: string(c.State), Kind: string(c.Kind), Dir: c.Dir, Step: c.Step, Failure: c.Failure,
		RolloutID: c.RolloutID, FromVersion: c.FromVersion, ToVersion: c.ToVersion, Reason: c.Reason,
	}
}
