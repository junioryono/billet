package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// buildRunnerWithEgress is buildRunner with eh as its host's record of its guests' networks.
func buildRunnerWithEgress(t *testing.T, eh *fakeEgressHost) (*Runner, *buildHost) {
	t.Helper()

	host := &buildHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil, WithEgress(eh, false)), host
}

// A BUILD UNFIT AT ITS HOLD SAYS WHAT ITS RESOLVER REFUSED IT (#1513), read from this node's
// own record of the build's guest by its instance's name: a registry's host first, then the
// rest most asked first, a name no resolver keeps as itself left out, and at most
// MaxHoldRefused, the answer then saying it is a lower bound. A held build names none, and a
// record that could not be read names none.
func TestABuildUnfitAtItsHoldNamesWhatItsResolverRefused(t *testing.T) {
	t.Parallel()

	many := make([]egress.Refused, 0, 12)
	for i := range 12 {
		many = append(many, egress.Refused{Name: fmt.Sprintf("noise%d.example", i), Count: int64(100 - i)})
	}

	for name, c := range map[string]struct {
		hold           provider.GoldenHold
		refused        []egress.Refused
		incomplete, ok bool
		want           []string
		wantIncomplete bool
	}{
		"unfit, a registry's host behind more-asked noise": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild},
			[]egress.Refused{{Name: "telemetry.example", Count: 9}, {Name: "production.cloudfront.docker.com", Count: 3}},
			false, true, []string{"production.cloudfront.docker.com", "telemetry.example"}, false,
		},
		"unfit, past the bound": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedTimedOut},
			append(slices.Clone(many), egress.Refused{Name: "d5l0dvt14r5h8.cloudfront.net", Count: 1}), false, true,
			[]string{"d5l0dvt14r5h8.cloudfront.net", "noise0.example", "noise1.example", "noise2.example",
				"noise3.example", "noise4.example", "noise5.example", "noise6.example"}, true,
		},
		"unfit, a name no resolver keeps": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild},
			[]egress.Refused{{Name: "UPPER.example", Count: 4}, {Name: "a.example", Count: 1}},
			false, true, []string{"a.example"}, true,
		},
		"unfit, its record a lower bound": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild},
			[]egress.Refused{{Name: "a.example", Count: 1}}, true, true, []string{"a.example"}, true,
		},
		"unfit, its record unread": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild},
			[]egress.Refused{{Name: "a.example", Count: 1}}, false, false, nil, false,
		},
		"held": {
			provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit, Digest: buildDigest},
			[]egress.Refused{{Name: "a.example", Count: 1}}, false, true, nil, false,
		},
		"not yet": {
			provider.GoldenHold{State: provider.HoldNotYet},
			[]egress.Refused{{Name: "a.example", Count: 1}}, false, true, nil, false,
		},
	} {
		eh := &fakeEgressHost{refused: c.refused, refusedIncomplete: c.incomplete, refusedOK: c.ok}
		r, host := buildRunnerWithEgress(t, eh)
		host.hold = c.hold

		cmd := aBuild()
		cmd.Application = anApplication(t)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace.Hold == nil {
			t.Fatalf("%s: answered %+v (%s)", name, res.Workspace, res.Error)
		}

		got := res.Workspace.Hold
		if !slices.Equal(got.Refused, c.want) || got.RefusedIncomplete != c.wantIncomplete {
			t.Errorf("%s: named %q (incomplete %v), want %q (incomplete %v)", name, got.Refused,
				got.RefusedIncomplete, c.want, c.wantIncomplete)
		}

		if err := got.Check(); err != nil {
			t.Errorf("%s: the answer does not pass its own check: %v", name, err)
		}

		if c.hold.State == provider.HoldUnfit {
			eh.mu.Lock()
			asked := slices.Clone(eh.refusedAsked)
			eh.mu.Unlock()

			if want := []string{provider.InstanceName(cmd.Compute)}; !slices.Equal(asked, want) {
				t.Errorf("%s: the record was read for %q, want the build's instance %q", name, asked, want)
			}
		}
	}
}

// A BUILD'S NODE REACHES ITS REGISTRIES' HOSTS BESIDE ITS LIST (#1513): the policy its
// launch is given is compiled from the declaration's whole reach, and a declaration naming
// none reaches its list alone.
func TestABuildsPolicyReachesItsRegistriesHosts(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		registries string
		reaches    bool
	}{
		"docker hub named": {"\n  registries: [docker-hub]", true},
		"none named":       {"", false},
	} {
		spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
			"build:\n  egress: [registry.npmjs.org]" + c.registries + "\nservices:\n  db: {class: warm, health: compose}\n"))
		if err != nil {
			t.Fatal(err)
		}

		enc, err := spec.Encode()
		if err != nil {
			t.Fatal(err)
		}

		policy, timeout, err := buildOf(provider.GoldenApplication{Declaration: string(enc)})
		if err != nil || timeout != goldenspec.DefaultBuildTimeout {
			t.Fatalf("%s: buildOf = %v, %v", name, timeout, err)
		}

		if !policy.Listed() || !policy.AllowsName("registry.npmjs.org") {
			t.Fatalf("%s: the policy is not the build's list", name)
		}

		for _, host := range []string{"production.cloudfront.docker.com", "auth.docker.io", "registry-1.docker.io"} {
			if got := policy.AllowsName(host); got != c.reaches {
				t.Errorf("%s: AllowsName(%s) = %v, want %v", name, host, got, c.reaches)
			}
		}

		if policy.AllowsName("ghcr.io") {
			t.Errorf("%s: the policy reaches a registry not named", name)
		}
	}
}
