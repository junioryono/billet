package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// A BROWSER GOLDEN IS ASKED ONLY AS ONE (#1022): no repository, an image server.browsers
// names, at a shape within it; each refused before the ledger is opened.
func TestABrowserGoldenIsAskedOnlyAsOne(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
		GoldenImages: []string{"chrome@verified"}, MaxVCPU: 4,
	}}}

	for name, tc := range map[string]struct {
		cfg   *config.Config
		image string
		vcpu  int
		want  string
	}{
		"an image not named":     {cfg, "other@verified", 2, "not in server.browsers.golden_images"},
		"a shape past the bound": {cfg, "chrome@verified", 8, "server.browsers.max_vcpu"},
		"no browsers block":      {&config.Config{}, "chrome@verified", 2, "not in server.browsers.golden_images"},
	} {
		var out bytes.Buffer

		err := buildBrowserGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, tc.cfg, tc.image, tc.vcpu,
			4*config.GiB, "operator")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: buildBrowserGolden = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

// THE COMMAND TAKES --browser AS A BROWSER GOLDEN'S BUILD, and refuses one naming a
// repository before it reads any configuration.
func TestTheBuildCommandTakesABrowserGolden(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{
		"--browser", "--scope", "acme/web", "--image", "chrome@verified", "--vcpu", "2", "--memory", "4GiB",
		"--config", "/nonexistent/billet.yaml",
	})
	if err == nil || !strings.Contains(err.Error(), "no repository's") {
		t.Errorf("--browser with --scope = %v, want it refused as no repository's", err)
	}
}

// --ref NAMES WHERE A REPOSITORY DECLARES ITS GOLDEN (#518), and a browser golden is no
// repository's: refused before any configuration is read.
func TestABrowserGoldenTakesNoRef(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{
		"--browser", "--ref", "main", "--image", "chrome@verified", "--vcpu", "2", "--memory", "4GiB",
		"--config", "/nonexistent/billet.yaml",
	})
	if err == nil || !strings.Contains(err.Error(), "--ref names where a repository declares") {
		t.Errorf("--browser with --ref = %v, want it refused", err)
	}
}
