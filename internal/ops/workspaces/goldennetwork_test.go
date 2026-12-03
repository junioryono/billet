package workspaces

import (
	"bytes"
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
}
