package workspaces

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

// goldenHost writes a control-plane config that runs workspaces over a fresh state
// directory no ledger has been opened in, and answers its path and the directory.
func goldenHost(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "server")

	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "billet.yaml")
	body := fmt.Sprintf(`server:
  listen: 127.0.0.1:7717
  state_dir: %s
  max_vcpu: 8
  max_memory: 32GiB
  workspaces:
    golden_images: [ubuntu-2404-x64@verified]
    max_vcpu: 4
    max_memory: 8GiB
    network:
      egress:
        allow: [registry.npmjs.org]
      preview_ports: [3000]
github:
  org: acme
  app_id: 7
  installation_id: 42
  private_key_path: %s
tiers:
  - label: billet-4vcpu
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ghcr.io/actions/actions-runner:latest
    trust: untrusted
`, stateDir, filepath.Join(dir, "no-key.pem"))

	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	return cfgPath, stateDir
}

func listing(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	slices.Sort(names)

	return names
}

// A REFUSED GOLDEN BUILD OPENS NO LEDGER (#1013): an image, a shape or a default network the
// configuration does not allow is refused before the ledger is opened, so a stopped control
// plane's directory is left as it was, and nothing is created or migrated for a command that
// records nothing.
func TestARefusedGoldenBuildOpensNoLedger(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"an image not named": {
			[]string{"--image", "other@verified", "--vcpu", "2", "--memory", "4GiB"}, "golden_images",
		},
		"a shape past the bound": {
			[]string{"--image", "ubuntu-2404-x64@verified", "--vcpu", "8", "--memory", "4GiB"}, "max_vcpu",
		},
		"a port not named": {
			[]string{"--image", "ubuntu-2404-x64@verified", "--vcpu", "2", "--memory", "4GiB", "--preview-port", "8080"},
			"preview port 8080",
		},
		"a scope GitHub could not name": {
			[]string{"--scope", "acme/web?", "--image", "ubuntu-2404-x64@verified", "--vcpu", "2", "--memory", "4GiB"},
			"scope",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfgPath, stateDir := goldenHost(t)
			before := listing(t, stateDir)

			args := append([]string{"--config", cfgPath}, tc.args...)
			if !slices.Contains(args, "--scope") {
				args = append(args, "--scope", "acme/web")
			}

			var out bytes.Buffer

			err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildGolden = %v, want a refusal naming %q", err, tc.want)
			}

			if after := listing(t, stateDir); !slices.Equal(after, before) {
				t.Errorf("a refused build left the state directory %v, from %v", after, before)
			}
		})
	}
}

// GOLDENS SHOW ONLY READS: over a state directory no ledger was opened in it creates none, and
// says it could not open one.
func TestShowingAGoldenCreatesNoLedger(t *testing.T) {
	t.Parallel()

	cfgPath, stateDir := goldenHost(t)
	before := listing(t, stateDir)

	var out bytes.Buffer

	err := showGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
		[]string{"--config", cfgPath, "0123456789abcdef0123456789abcdef"})
	if err == nil {
		t.Fatalf("goldens show over no ledger answered\n%s", out.String())
	}

	if after := listing(t, stateDir); !slices.Equal(after, before) {
		t.Errorf("goldens show left the state directory %v, from %v", after, before)
	}
}

// --EMPTY-NETWORK IS A NETWORK OF NOTHING, and is refused beside a flag that names something.
func TestTheEmptyNetworkIsAskedAlone(t *testing.T) {
	t.Parallel()

	cfgPath, _ := goldenHost(t)

	var out bytes.Buffer

	err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{
		"--config", cfgPath, "--scope", "acme/web", "--image", "ubuntu-2404-x64@verified", "--vcpu", "2",
		"--memory", "4GiB", "--empty-network", "--preview-port", "3000",
	})
	if err == nil || !strings.Contains(err.Error(), "network of nothing") {
		t.Errorf("--empty-network with --preview-port = %v, want it refused", err)
	}
}
