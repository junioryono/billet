package host

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// THE CHECK SAYS WHO OWNS THIS NETWORK NAMESPACE'S EGRESS TABLES, AND WHICH RULES THIS NODE
// HOLDS NO RECORD OF (#1197), changing nothing: another node's ownership fails it only where
// a tier has a list, and a look that could not tell says so rather than reading as free.
func TestTheCheckSaysWhoOwnsTheEgressTables(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: "/var/lib/billet/node"}}
	own := app.EgressStateDir(cfg)
	listed := config.Tier{Label: "locked", Network: &config.TierNetwork{Egress: &config.TierEgress{}}}

	for name, tc := range map[string]struct {
		owned    egressOwnership
		tiers    []config.Tier
		wantErr  bool
		wantSaid []string
	}{
		"this node": {
			owned:    egressOwnership{state: egress.ExclusionState{Held: true, Holder: egress.Holder{PID: 7, StateDir: own}}},
			tiers:    []config.Tier{listed},
			wantSaid: []string{"this node owns this network namespace's egress tables", "pid 7"},
		},
		"nobody": {
			tiers:    []config.Tier{listed},
			wantSaid: []string{"no node owns this network namespace's egress tables now"},
		},
		"another node, with a list": {
			owned: egressOwnership{state: egress.ExclusionState{Held: true,
				Holder: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}}},
			tiers: []config.Tier{listed}, wantErr: true,
			wantSaid: []string{"another node owns", "pid 9", "/srv/other/egress"},
		},
		"another node, no list": {
			owned: egressOwnership{state: egress.ExclusionState{Held: true,
				Holder: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}}},
			wantSaid: []string{"another node owns"},
		},
		"could not tell": {
			owned:    egressOwnership{stateErr: errors.New("permission denied")},
			tiers:    []config.Tier{listed},
			wantSaid: []string{"could not be told", "permission denied"},
		},
		"rules held by no record": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7"}}},
			wantSaid: []string{"bt-7 carries the rules of billet-0123456789abcdef", own,
				"refused while a device holds it"},
		},
		"rules that could not be read": {
			owned:    egressOwnership{foreignErr: errors.New("nft: permission denied")},
			wantSaid: []string{"holds no record of could not be told", "nft: permission denied"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

			c := *cfg
			c.Tiers = tc.tiers

			err := judgeEgressOwner(env, &c, tc.owned)
			if tc.wantErr != (err != nil) {
				t.Fatalf("judgeEgressOwner = %v, want an error: %v", err, tc.wantErr)
			}

			if tc.wantErr && !errors.Is(err, egress.ErrExclusionHeld) {
				t.Errorf("the failure does not say the tables are another node's: %v", err)
			}

			for _, want := range tc.wantSaid {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the check said %q, want %q in it", out.String(), want)
				}
			}
		})
	}
}
