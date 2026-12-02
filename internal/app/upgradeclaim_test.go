package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"runtime"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

// A CLAIM CROSSES THE WIRE WHOLE (#1256): every field the node read is one the
// report carries, by name.
func TestAnUpgradeClaimIsReportedWhole(t *testing.T) {
	t.Parallel()

	claim := upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindHostUpgrade, Dir: "d",
		Step: "rolled_back", Failure: "f", RolloutID: "r", FromVersion: "v1", ToVersion: "v2", Reason: "why"}

	want := nodeapi.UpgradeClaimRequest{State: "held", Kind: "host-upgrade", Dir: "d", Step: "rolled_back",
		Failure: "f", RolloutID: "r", FromVersion: "v1", ToVersion: "v2", Reason: "why"}

	if got := UpgradeClaimReport(claim); got != want {
		t.Fatalf("reported %+v, want %+v", got, want)
	}

	// EVERY FIELD OF THE CLAIM HAS ITS FIELD ON THE WIRE, so one added to either
	// is noticed here.
	if a, b := reflect.TypeFor[upgradeclaim.Claim]().NumField(), reflect.TypeFor[nodeapi.UpgradeClaimRequest]().NumField(); a != b {
		t.Fatalf("the claim has %d fields and the report %d", a, b)
	}

	if nodeUpgradeRoot != upgradeclaim.RootFor(runtime.GOOS) {
		t.Fatalf("a node reads its claim under %s, and billet host-upgrade claims %s", nodeUpgradeRoot,
			upgradeclaim.RootFor(runtime.GOOS))
	}
}

// THE NODE REPORTS ITS HOST'S CLAIM: the loop the node runs is handed a reader
// of the claim under the upgrade root billet host-upgrade claims, at the wire's
// interval. Read from node.go's syntax, so a field left unset or in a comment
// does not count.
func TestTheNodeLoopIsHandedItsHostsUpgradeClaim(t *testing.T) {
	t.Parallel()

	f, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	var reader, every bool

	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}

		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return true
		}

		switch key.Name {
		case "ReadUpgradeClaim":
			ast.Inspect(kv.Value, func(m ast.Node) bool {
				call, ok := m.(*ast.CallExpr)
				if !ok {
					return true
				}

				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ReadClaim" && len(call.Args) == 1 {
					if arg, ok := call.Args[0].(*ast.Ident); ok && arg.Name == "nodeUpgradeRoot" {
						reader = true
					}
				}

				return true
			})
		case "UpgradeClaimEvery":
			if sel, ok := kv.Value.(*ast.SelectorExpr); ok && sel.Sel.Name == "UpgradeClaimEvery" {
				every = true
			}
		}

		return true
	})

	if !reader || !every {
		t.Fatalf("the node's loop is not handed hostupgrade.ReadClaim(nodeUpgradeRoot) (%v) at "+
			"nodeapi.UpgradeClaimEvery (%v)", reader, every)
	}
}
