package node

import (
	"fmt"
	"slices"
	"strings"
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
// MaxHoldRefused, the answer then saying it is a lower bound. A held build names none; a
// record that could not be read names none and says it is a lower bound where a refused name
// could explain the failure (its build's, or past its timeout), and nothing otherwise.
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
			[]egress.Refused{{Name: "a.example", Count: 1}}, false, false, nil, true,
		},
		"unfit past its timeout, its record unread": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedTimedOut},
			nil, false, false, nil, true,
		},
		"unfit for its warm stack, its record unread": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedWarm},
			nil, false, false, nil, false,
		},
		"unfit for its warm stack, its record read": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedWarm},
			[]egress.Refused{{Name: "a.example", Count: 1}}, false, true, []string{"a.example"}, false,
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

// A BUILD'S NODE REACHES THE REGISTRIES' HOSTS ITS PLANE CHECKED, never its own billet's
// (#1513): the policy its launch is given is its list and the hosts its command carries, a
// host this node's table names and the command does not is not reached, and a declaration
// naming registries that arrives without their hosts is refused rather than built on its list.
func TestABuildsPolicyReachesTheRegistriesHostsItsPlaneChecked(t *testing.T) {
	t.Parallel()

	declaration := func(t *testing.T, registries string) string {
		t.Helper()

		spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
			"build:\n  egress: [registry.npmjs.org]" + registries + "\nservices:\n  db: {class: warm, health: compose}\n"))
		if err != nil {
			t.Fatal(err)
		}

		enc, err := spec.Encode()
		if err != nil {
			t.Fatal(err)
		}

		return string(enc)
	}

	named := declaration(t, "\n  registries: [docker-hub]")

	// THE PLANE'S WHOLE LIST, its declaration's own first, which leaves out a host this billet's
	// table names and adds one it does not.
	checked := []string{"registry.npmjs.org", "registry-1.docker.io", "auth.docker.io", "mirror.example"}

	policy, timeout, err := buildOf(provider.GoldenApplication{Declaration: named}, checked)
	if err != nil || timeout != goldenspec.DefaultBuildTimeout || !policy.Listed() {
		t.Fatalf("buildOf = %v, %v", timeout, err)
	}

	for host, want := range map[string]bool{
		"registry.npmjs.org": true, "registry-1.docker.io": true, "auth.docker.io": true, "mirror.example": true,
		"production.cloudfront.docker.com": false, "ghcr.io": false,
	} {
		if got := policy.AllowsName(host); got != want {
			t.Errorf("AllowsName(%s) = %v, want %v", host, got, want)
		}
	}

	if _, _, err := buildOf(provider.GoldenApplication{Declaration: named}, nil); err == nil ||
		!strings.Contains(err.Error(), "sent none of their hosts it checked") {
		t.Errorf("registries named and no hosts sent: buildOf = %v, want it refused", err)
	}

	plain, _, err := buildOf(provider.GoldenApplication{Declaration: declaration(t, "")}, nil)
	if err != nil || !plain.AllowsName("registry.npmjs.org") || plain.AllowsName("registry-1.docker.io") {
		t.Errorf("no registries: buildOf = %v, reaching Docker Hub %v", err, plain != nil && plain.AllowsName("registry-1.docker.io"))
	}
}

// A GOLDEN_BUILD NAMING REGISTRIES IS LAUNCHED ON THE REACH ITS COMMAND CARRIES (#1513), through
// the runner as its loop calls it: the policy its backend is handed reaches the plane's hosts,
// a host this node's own table names and the command does not is not reached, and a build
// carrying none is refused with nothing started.
func TestAGoldenBuildIsLaunchedOnTheReachItsCommandCarries(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
		"build:\n  egress: [registry.npmjs.org]\n  registries: [docker-hub]\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	cmd := aBuild()
	cmd.Application = anApplication(t)
	cmd.Application.Declaration = string(enc)
	cmd.Application.BuildHosts = []string{"registry.npmjs.org", "registry-1.docker.io", "mirror.example"}

	r, host := buildRunner(t)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)
	if !res.OK {
		t.Fatalf("a build carrying its reach = %+v (%s)", res.Workspace, res.Error)
	}

	specs := host.fakeProvider.launched
	if len(specs) != 1 || !specs[0].Egress.Listed() {
		t.Fatalf("the backend was given %+v", specs)
	}

	for name, want := range map[string]bool{
		"registry.npmjs.org": true, "registry-1.docker.io": true, "mirror.example": true,
		"production.cloudfront.docker.com": false, "auth.docker.io": false,
	} {
		if got := specs[0].Egress.AllowsName(name); got != want {
			t.Errorf("the build's policy: AllowsName(%s) = %v, want %v", name, got, want)
		}
	}

	none := aBuild()
	none.Application = anApplication(t)
	none.Application.Declaration = string(enc)

	r, host = buildRunner(t)

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, none, false)
	if res.OK || res.Workspace == nil || !res.Workspace.NothingStarted || len(host.fakeProvider.launched) != 0 ||
		!strings.Contains(res.Error, "sent none of their hosts it checked") {
		t.Errorf("a build carrying no reach = %+v (%s), %d starts", res.Workspace, res.Error,
			len(host.fakeProvider.launched))
	}
}
