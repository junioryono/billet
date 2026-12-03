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
// HOLDS NO RECORD OF (#1197), changing nothing. It fails, where a tier has a list, when this
// node would not own the tables: another node owns them, another node's running guest still
// holds rules there while nobody does, or either could not be told, which never reads as
// free.
func TestTheCheckSaysWhoOwnsTheEgressTables(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: "/var/lib/billet/node"}}
	own := app.EgressStateDir(cfg)
	listed := []config.Tier{{Label: "locked", Network: &config.TierNetwork{Egress: &config.TierEgress{}}}}
	mine := egress.ExclusionState{Held: true, Holder: egress.Holder{PID: 7, StateDir: own}}
	theirs := egress.ExclusionState{Held: true, Holder: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}}
	running := egress.ForeignRule{Key: "billet-0123456789abcdef", Interface: "bt-7", Present: true}

	for name, tc := range map[string]struct {
		owned    egressOwnership
		tiers    []config.Tier
		wantIs   error
		wantErr  bool
		wantSaid []string
	}{
		"this node": {
			owned: egressOwnership{state: mine}, tiers: listed,
			wantSaid: []string{"this node owns this network namespace's egress tables", "pid 7"},
		},
		"nobody": {
			tiers:    listed,
			wantSaid: []string{"no node owns this network namespace's egress tables now"},
		},
		"another node, with a list": {
			owned: egressOwnership{state: theirs}, tiers: listed, wantErr: true, wantIs: egress.ErrExclusionHeld,
			wantSaid: []string{"another node owns", "pid 9", "/srv/other/egress"},
		},
		"another node, no list": {
			owned:    egressOwnership{state: theirs},
			wantSaid: []string{"another node owns"},
		},
		"could not tell, with a list": {
			owned: egressOwnership{stateErr: errors.New("permission denied")}, tiers: listed, wantErr: true,
			wantSaid: []string{"could not be told", "permission denied"},
		},
		"another's guest running while nobody owns them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{running}}, tiers: listed, wantErr: true,
			wantIs:   egress.ErrTablesInUse,
			wantSaid: []string{"bt-7 carries the rules of billet-0123456789abcdef", own, "a device holds it"},
		},
		"another's guest running while nobody owns them, this node last": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 7, StateDir: own}},
				foreign: []egress.ForeignRule{running}}, tiers: listed,
			wantSaid: []string{"this one owned them last", "a launch given that name is refused while it runs"},
		},
		"the last owner's guest still a device after a flush": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}},
				lastGuests: []egress.ForeignRule{running}}, tiers: listed, wantErr: true, wantIs: egress.ErrTablesInUse,
			wantSaid: []string{"bt-7 is still a device of billet-0123456789abcdef", "/srv/other/egress"},
		},
		"the last owner's records that could not be read": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}},
				lastErr: errors.New("permission denied")}, tiers: listed, wantErr: true,
			wantSaid: []string{"the last owner, /srv/other/egress, holds a record of could not be told"},
		},
		"another's guest running while this node owns them": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{running}}, tiers: listed,
			wantSaid: []string{"a launch given that name is refused while it runs"},
		},
		"rules on a name no device holds": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7"}}},
			tiers: listed, wantSaid: []string{"no device holds it", "takes them off"},
		},
		"a device that could not be told, by the owner": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", PresentErr: errors.New("netlink: permission denied")}}},
			tiers: listed, wantSaid: []string{"netlink: permission denied"},
		},
		"a device that could not be told, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", PresentErr: errors.New("netlink: permission denied")}}},
			tiers: listed, wantErr: true, wantSaid: []string{"netlink: permission denied"},
		},
		"rules that could not be read": {
			owned: egressOwnership{state: mine, foreignErr: errors.New("nft: permission denied")}, tiers: listed,
			wantErr: true, wantSaid: []string{"holds no record of could not be told", "nft: permission denied"},
		},
		// ONE RECORD THAT COULD NOT BE READ IS ITS OWN RULE'S COULD-NOT-TELL (#1297): a node that
		// would take the tables judges it by its device; the owner refuses only its name.
		"a record that could not be read, its device there, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7",
				Present: true, RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantErr: true, wantIs: egress.ErrTablesInUse,
			wantSaid: []string{"whose record here could not be read", "unexpected end of JSON input"},
		},
		"a record that could not be read, its device gone, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7",
				RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantSaid: []string{"whose record here could not be read"},
		},
		"a record that could not be read, by the owner": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", Present: true, RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantSaid: []string{"a launch given that name is refused"},
		},
		// THE BOUND A NODE'S START APPLIES TO ITS RECORD (#1297).
		"a state directory the record cannot name": {
			owned: egressOwnership{state: mine, recordErr: errors.New("too long to name in the exclusion's record")},
			tiers: listed, wantErr: true, wantSaid: []string{"could not take the egress tables", "too long"},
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

			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("the failure %v is not %v", err, tc.wantIs)
			}

			for _, want := range tc.wantSaid {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the check said %q, want %q in it", out.String(), want)
				}
			}
		})
	}
}
