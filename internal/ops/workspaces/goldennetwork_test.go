package workspaces

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// A BROWSER GOLDEN NAMES NO WORKSPACE'S NETWORK (#1013): --egress and --preview-port are
// refused with --browser before any configuration is read.
func TestABrowserGoldenNamesNoNetwork(t *testing.T) {
	t.Parallel()

	for _, flag := range [][]string{{"--egress", "registry.npmjs.org"}, {"--preview-port", "3000"}} {
		var out bytes.Buffer

		err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, append([]string{
			"--browser", "--image", "chrome@verified", "--vcpu", "2", "--memory", "4GiB",
			"--config", "/nonexistent/billet.yaml",
		}, flag...))
		if err == nil || !strings.Contains(err.Error(), "browser golden's sessions take none") {
			t.Errorf("--browser with %v = %v, want it refused as naming a workspace's network", flag, err)
		}
	}
}

// THE FLAGS SAY WHETHER THEY WERE GIVEN AT ALL, and each repeats: a network is recorded
// only when one was named, and a port that is no port is refused.
func TestTheNetworkFlagsRepeatAndSayWhetherTheyWereGiven(t *testing.T) {
	t.Parallel()

	var egress egressFlag

	var ports portsFlag

	if egress.set || ports.set {
		t.Fatal("a flag never given says it was")
	}

	for _, v := range []string{"registry.npmjs.org", "*.example.com"} {
		if err := egress.Set(v); err != nil {
			t.Fatalf("--egress %s: %v", v, err)
		}
	}

	for _, v := range []string{"3000", "3001"} {
		if err := ports.Set(v); err != nil {
			t.Fatalf("--preview-port %s: %v", v, err)
		}
	}

	if !egress.set || strings.Join(egress.values, ",") != "registry.npmjs.org,*.example.com" {
		t.Errorf("--egress twice reads %v (set %t)", egress.values, egress.set)
	}

	if !ports.set || len(ports.values) != 2 || ports.values[0] != 3000 || ports.values[1] != 3001 {
		t.Errorf("--preview-port twice reads %v (set %t)", ports.values, ports.set)
	}

	for _, bad := range []string{"0", "65536", "http", "-1"} {
		if err := (&portsFlag{}).Set(bad); err == nil {
			t.Errorf("--preview-port %s was taken", bad)
		}
	}
}

// THE BUILD'S NETWORK IS WHAT ITS FLAGS NAME: none when neither was given, and either
// alone the other half empty, never dropped.
func TestTheBuildsNetworkIsWhatItsFlagsName(t *testing.T) {
	t.Parallel()

	if got := buildNetwork(egressFlag{}, portsFlag{}, false, levelShape{}); got != nil {
		t.Errorf("no flags name network %+v, want none", got)
	}

	// A NETWORK OF NOTHING IS ONE, recorded with both its halves empty, never none.
	if got := buildNetwork(egressFlag{}, portsFlag{}, true, levelShape{}); got == nil || len(got.Allow) != 0 ||
		len(got.PreviewPorts) != 0 {
		t.Errorf("--empty-network names network %+v, want an empty one", got)
	}

	egressOnly := buildNetwork(egressFlag{values: []string{"registry.npmjs.org"}, set: true}, portsFlag{}, false, levelShape{})
	if egressOnly == nil || len(egressOnly.Allow) != 1 || len(egressOnly.PreviewPorts) != 0 {
		t.Errorf("--egress alone names network %+v, want its egress and no ports", egressOnly)
	}

	portsOnly := buildNetwork(egressFlag{}, portsFlag{values: []uint16{3000}, set: true}, false, levelShape{})
	if portsOnly == nil || len(portsOnly.Allow) != 0 || len(portsOnly.PreviewPorts) != 1 {
		t.Errorf("--preview-port alone names network %+v, want its port and no egress", portsOnly)
	}
}

// A COMMAND TAKING ONE ID TAKES IT WHICHEVER SIDE OF ITS FLAGS IT IS WRITTEN ON.
func TestOneIDIsTakenEitherSideOfTheFlags(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef"

	for _, args := range [][]string{
		{id, "--config", "/etc/billet/billet.yaml"},
		{"--config", "/etc/billet/billet.yaml", id},
		{"--config", "/etc/billet/billet.yaml", "--", id},
	} {
		fs := cli.NewFlagSet("test", &bytes.Buffer{})
		cfg := cli.AddConfigFlag(fs)

		got, err := oneID(fs, args, "test <id>")
		if err != nil || got != id || *cfg != "/etc/billet/billet.yaml" {
			t.Errorf("oneID(%v) = %q, config %q, %v; want %q and the config", args, got, *cfg, err, id)
		}
	}

	// AFTER "--" NOTHING IS A FLAG: a --config there is an argument too many, never a config.
	for _, args := range [][]string{{}, {"not-an-id"}, {id, "another"}, {"--", id, "--config", "/elsewhere.yaml"}} {
		fs := cli.NewFlagSet("test", &bytes.Buffer{})
		cli.AddConfigFlag(fs)

		if _, err := oneID(fs, args, "test <id>"); err == nil {
			t.Errorf("oneID(%v) was taken", args)
		}
	}
}

// A GOLDEN IS SHOWN WITH ITS DEFAULT NETWORK, or with what its workspaces take when it
// declares none, and a browser golden with neither.
func TestAGoldenIsShownWithItsDefaultNetwork(t *testing.T) {
	t.Parallel()

	declared, err := workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000, 3001}}.Encode()
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		golden workspace.Golden
		want   string
		absent string
	}{
		"declared": {
			golden: workspace.Golden{ID: "g1", Network: declared},
			want:   "network:      egress registry.npmjs.org; preview ports 3000,3001 (the default of its workspaces",
		},
		"none declared": {
			golden: workspace.Golden{ID: "g1"},
			want:   "network:      none declared; its workspaces take server.workspaces.network",
		},
		"a browser golden": {
			golden: workspace.Golden{ID: "g1", Kind: workspace.GoldenBrowser},
			absent: "network:",
		},
	} {
		var out bytes.Buffer

		printGolden(&out, tc.golden)

		if tc.want != "" && !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: shown as\n%s\nwant a line %q", name, out.String(), tc.want)
		}

		if tc.absent != "" && strings.Contains(out.String(), tc.absent) {
			t.Errorf("%s: shown as\n%s\nwith %q, which it has none of", name, out.String(), tc.absent)
		}
	}

	if got := goldenPreviews(declared); got != "3000,3001" {
		t.Errorf("a listing shows its previews as %q, want 3000,3001", got)
	}

	if got := goldenPreviews(""); got != "-" {
		t.Errorf("a listing shows a golden declaring none as %q, want -", got)
	}

	// AND A WORKSPACE WITH THE NETWORK IT WAS RECORDED WITH.
	var out bytes.Buffer

	printWorkspace(&out, workspace.Workspace{ID: "w1", Network: declared}, nil, nil)

	if !strings.Contains(out.String(), "network:     egress registry.npmjs.org; preview ports 3000,3001") {
		t.Errorf("a workspace is shown as\n%s\nwithout its network", out.String())
	}
}

// A BUILD'S LEVEL FLAGS ARE REFUSED WHERE THEY MEAN NOTHING (#1320), before any configuration is
// read: a level that is none of the three, beside --browser, or beside --empty-network.
func TestABuildsLevelFlagsAreRefusedWhereTheyMeanNothing(t *testing.T) {
	t.Parallel()

	golden := []string{"--image", "ubuntu-2404-x64@verified", "--vcpu", "2", "--memory", "4GiB",
		"--config", "/nonexistent/billet.yaml"}

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no such level": {[]string{"--scope", "acme/web", "--egress-level", "open"},
			`--egress-level is "open", and is none, limited or full`},
		"a browser golden": {[]string{"--browser", "--egress-level", "full"}, "browser golden's sessions take none"},
		"packages on a browser golden": {[]string{"--browser", "--package-managers", "true"},
			"browser golden's sessions take none"},
		"an empty network": {[]string{"--scope", "acme/web", "--empty-network", "--egress-level", "full"},
			"--egress-level or --package-managers names how far it reaches"},
	} {
		var out bytes.Buffer

		err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, append(slices.Clone(golden), c.args...))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: answered %v, want refused saying %q", name, err, c.want)
		}
	}
}
