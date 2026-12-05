package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// WHAT A REGISTRATION SAYS OF ITS OWN ADDRESS IS RECORDED ONLY AT THE WIRE THAT SAYS IT, FROM A
// NODE THAT RUNS WORKSPACES OR BROWSER SESSIONS OR BUILDS GOLDENS (#1511), AND ONLY AS ONE OF ITS
// THREE WORDS (#1437); anything else is unknown.
func TestARegistrationsOwnAddressIsRecordedOnlyWhereItIsSaid(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		reg    NodeRegistration
		wanted string
	}{
		{"yes at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, "yes"},
		{"no at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "no"}, "no"},
		{"could-not-tell at the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion,
			OwnAddress: "could-not-tell"}, "could-not-tell"},
		{"yes below the wire", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion - 1,
			OwnAddress: "yes"}, ""},
		{"yes from a node that runs none", NodeRegistration{WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, ""},
		// A NODE THE PLANE REGISTERS AS RUNNING NO WORKSPACE, for want of a home, still runs sessions.
		{"yes from a node that runs browser sessions alone", NodeRegistration{RunsBrowsers: true,
			WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, "yes"},
		{"yes from a node that builds goldens alone", NodeRegistration{BuildsGoldens: true,
			WireVersion: OwnAddressWireVersion, OwnAddress: "yes"}, "yes"},
		{"yes below the wire from a node that runs browser sessions alone", NodeRegistration{RunsBrowsers: true,
			WireVersion: OwnAddressWireVersion - 1, OwnAddress: "yes"}, ""},
		{"another word", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion, OwnAddress: "maybe"}, ""},
		{"nothing", NodeRegistration{RunsWorkspaces: true, WireVersion: OwnAddressWireVersion}, ""},
	} {
		if got := recordedOwnAddress(tc.reg); got != tc.wanted {
			t.Errorf("%s: recorded %q, want %q", tc.name, got, tc.wanted)
		}
	}
}

// UNDER require_own_address A WORKSPACE IS CREATED AND RESUMED ONLY ON A HOST THAT SAID IT
// REFUSES ITS OWN ADDRESS (#1437): one that said no, could not tell, or is below the wire that
// says it is placed none, and is placed as before once nothing is required.
func TestAWorkspaceIsPlacedOnlyWhereItsOwnAddressIsRefusedWhenThatIsRequired(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	a.requireOwnAddress = true

	at := func(version int, own string) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = version, version
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces, reg.OwnAddress = true, own

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode at %d saying %q: %v", version, own, err)
		}

		if err := a.RecordNodeFingerprint(ctx, wsHost, e, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}
	}

	req := CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "own", GoldenID: g.ID, CreatedBy: "test",
		Network: workspace.Network{Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressFull},
	}

	for _, refused := range []struct {
		version int
		own     string
	}{
		{OwnAddressWireVersion, OwnAddressNo},
		{OwnAddressWireVersion, OwnAddressCouldNotTell},
		{OwnAddressWireVersion, ""},
		{OwnAddressWireVersion - 1, OwnAddressYes},
	} {
		at(refused.version, refused.own)

		if _, c, err := a.CreateWorkspace(ctx, req); !errors.Is(err, ErrNoCapacity) ||
			!strings.Contains(err.Error(), "require_own_address") {
			t.Fatalf("a workspace on a host at %d saying %q answered %v (placed on %q), want no capacity naming "+
				"the requirement", refused.version, refused.own, err, c.Node)
		}
	}

	// NOTHING REQUIRED, A HOST THAT SAID NO IS PLACED ONE, and the refusal names nothing.
	a.requireOwnAddress = false

	at(OwnAddressWireVersion, OwnAddressNo)

	other := req
	other.Name = "unrequired"

	if _, _, err := a.CreateWorkspace(ctx, other); err != nil {
		t.Fatalf("with nothing required a host that said no answered %v", err)
	}

	// NOTHING REQUIRED, A HOST STILL LEARNING ITS ADDRESS IS PLACED NONE (#1511): it would refuse it.
	at(OwnAddressWireVersion, OwnAddressCouldNotTell)

	learning := req
	learning.Name = "learning"

	if _, c, err := a.CreateWorkspace(ctx, learning); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "still learning its own public address") {
		t.Fatalf("with nothing required a host still learning its address answered %v (placed on %q), want no "+
			"capacity saying why", err, c.Node)
	}

	a.requireOwnAddress = true

	at(OwnAddressWireVersion, OwnAddressYes)

	ws, c, err := a.CreateWorkspace(ctx, req)
	if err != nil {
		t.Fatalf("a workspace on a host that refuses its own address: %v", err)
	}

	e, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.MarkComputeRunning(ctx, c.ID, e); err != nil {
		t.Fatal(err)
	}

	ws = wsOf(t, a, ws.ID)
	if err := a.FinishStart(ctx, ws.ID, ws.Epoch, c.ID); err != nil {
		t.Fatal(err)
	}

	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	ws = wsOf(t, a, ws.ID)

	gen, err := a.BeginSuspend(ctx, ws.ID, ws.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	if err := a.CompleteGeneration(ctx, gen.ID, workspace.GenerationEvidence{
		Workspace: ws.ID, Generation: gen.ID, Source: c.ID, Fingerprint: wsFingerprint, Record: "r", State: "s",
		Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace resume: %v", err)
	}

	// ITS RESUME, ON ITS HOST STILL LEARNING WITH NOTHING REQUIRED: refused, saying why (#1511).
	at(OwnAddressWireVersion, OwnAddressCouldNotTell)

	a.requireOwnAddress = false

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "still learning its own public address") {
		t.Fatalf("a resume on a host still learning with nothing required answered %v, want no capacity saying why",
			err)
	}

	a.requireOwnAddress = true

	// ITS RESUME, ON ITS HOST SAYING IT COULD NOT TELL: refused, its generation left eligible.

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "require_own_address") {
		t.Fatalf("a resume on a host that could not tell answered %v, want no capacity naming the requirement", err)
	}

	if got := genOf(t, a, gen.ID); got.State != workspace.GenerationEligible {
		t.Fatalf("a refused resume left the generation %s, want eligible", got.State)
	}

	at(OwnAddressWireVersion, OwnAddressYes)

	ws = wsOf(t, a, ws.ID)
	if _, _, err := a.BeginResume(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("a resume on a host that refuses its own address: %v", err)
	}
}

// UNDER require_own_address A BROWSER SESSION AND A GOLDEN BUILD ARE PLACED ONLY ON A HOST THAT SAID
// IT REFUSES ITS OWN ADDRESS (#1511), as a workspace is: one that said no or could not tell, or
// said nothing, is placed neither, and the refusal names the requirement; with nothing required
// it is placed both, but for a session on a host still learning its address, which would refuse
// it (#1511). The host runs sessions and builds and, as the plane registers one that attaches no
// home of the deployment's backend, no workspace.
func TestASessionAndABuildArePlacedOnlyWhereTheOwnAddressIsRefusedWhenThatIsRequired(t *testing.T) {
	t.Parallel()

	const requirement, learning = "require_own_address", "still learning its own public address"

	for name, c := range map[string]struct {
		required bool
		own      string
		// session and build are the words each refusal names, "" for one placed.
		session, build string
	}{
		"required, yes":                {true, OwnAddressYes, "", ""},
		"required, no":                 {true, OwnAddressNo, requirement, requirement},
		"required, could not tell":     {true, OwnAddressCouldNotTell, requirement, requirement},
		"required, nothing said":       {true, "", requirement, requirement},
		"not required, no":             {false, OwnAddressNo, "", ""},
		"not required, nothing said":   {false, "", "", ""},
		"not required, could not tell": {false, OwnAddressCouldNotTell, learning, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
				[]config.Tier{tier("small", 2, 4*config.GiB)})

			wire := max(BrowserWireVersion, BrowserPublicWireVersion, OwnAddressWireVersion)
			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory = 8, 16*config.GiB
			reg.WireMax, reg.WireVersion = wire, wire
			reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, wsStore, true

			// ITS GOLDEN BUILT BEFORE ANYTHING IS REQUIRED, and the host registering again saying
			// what the case says, nothing charged to it by then.
			epoch, err := a.RegisterNode(ctx, reg)
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			g := publishedBrowserGolden(t, a, epoch)
			app := newApp(t, a)

			a.requireOwnAddress = c.required
			reg.OwnAddress = c.own

			if epoch, err = a.RegisterNode(ctx, reg); err == nil {
				err = a.RecordNodeFingerprint(ctx, wsHost, epoch, browserImage, wsFingerprint)
			}

			if err != nil {
				t.Fatalf("register saying %q: %v", c.own, err)
			}

			// AND `billet status` NAMES IT with what it said, though it runs no workspace.
			if hosts, err := a.WorkspaceHostOwnAddresses(ctx); err != nil || hosts[wsHost] != c.own || len(hosts) != 1 {
				t.Fatalf("the hosts status reads are %v, %v; want %s saying %q", hosts, err, wsHost, c.own)
			}

			_, _, sessionErr := a.CreateBrowserSession(ctx, aSessionRequest(app, g))
			_, _, buildErr := a.RequestGoldenBuild(ctx, GoldenBuildRequest{Kind: workspace.GoldenBrowser,
				Image: browserImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator"})
			_, _, repoBuildErr := a.RequestGoldenBuild(ctx, GoldenBuildRequest{Scope: "acme/test", RepositoryID: 7777,
				Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator"})

			// NOTHING REQUIRED, A REFUSAL FOR ROOM NAMES NO REQUIREMENT.
			if !c.required {
				_, _, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{Scope: "acme/test", RepositoryID: 7777,
					Image: wsImage, VCPU: 64, Memory: 4 * config.GiB, RequestedBy: "operator"})
				if !errors.Is(err, ErrNoCapacity) || strings.Contains(err.Error(), requirement) {
					t.Errorf("a build too large with nothing required = %v, want no capacity naming no requirement", err)
				}
			}

			for what, got := range map[string]struct {
				err   error
				words string
			}{
				"a session": {sessionErr, c.session}, "a browser golden's build": {buildErr, c.build},
				"a repository golden's build": {repoBuildErr, c.build},
			} {
				switch {
				case got.words == "" && got.err != nil:
					t.Errorf("%s on a host saying %q = %v, want it placed", what, c.own, got.err)
				case got.words != "" && (!errors.Is(got.err, ErrNoCapacity) || !strings.Contains(got.err.Error(), got.words)):
					t.Errorf("%s on a host saying %q = %v, want no capacity naming %q", what, c.own, got.err, got.words)
				}
			}
		})
	}
}

// WHAT `billet status` READS NAMES EVERY HOST THE REQUIREMENT HOLDS (#1511): one that runs
// sessions alone and one that builds goldens alone, each by its own word, and not a host that
// runs none of them.
func TestTheStatusReaderNamesEveryHostTheRequirementHolds(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	for name, set := range map[string]func(*NodeRegistration){
		"sessions": func(r *NodeRegistration) { r.RunsBrowsers, r.OwnAddress = true, OwnAddressYes },
		"builds": func(r *NodeRegistration) {
			r.BuildsGoldens, r.GoldenStore, r.OwnAddress = true, wsStore, OwnAddressCouldNotTell
		},
		"jobs": func(r *NodeRegistration) { r.OwnAddress = OwnAddressYes },
	} {
		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = OwnAddressWireVersion, OwnAddressWireVersion
		set(&reg)

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}
	}

	hosts, err := a.WorkspaceHostOwnAddresses(t.Context())
	if err != nil || len(hosts) != 2 || hosts["sessions"] != OwnAddressYes || hosts["builds"] != OwnAddressCouldNotTell {
		t.Errorf("the hosts status reads are %v, %v; want sessions saying yes and builds could not tell", hosts, err)
	}
}
