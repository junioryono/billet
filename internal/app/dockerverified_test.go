package app

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/provider"
)

// THE DOCKER PROVIDER THE NODE RUNS RESOLVES `@verified` THROUGH THIS NODE'S RECORD
// (ADR-035), under node.state_dir and scoped to the deployment it was built for:
// a record that cannot be read refuses the launch, and another deployment's image is
// never this one's. Every case refuses before docker is run, so nothing here execs.
func TestTheNodesDockerProviderResolvesVerifiedThroughItsRecord(t *testing.T) {
	t.Parallel()

	const deployment = "0123456789abcdef0123456789abcdef"

	img := containerimage.Image{
		Name: "ubuntu-2404-x64", Generation: "g20261130060000", ID: "sha256:" + strings.Repeat("a", 64),
		Tag: "billet.invalid/x/ubuntu-2404-x64:g20261130060000", Machine: "x86_64",
		BuiltAt: time.Now(), VerifiedAt: time.Now(), RunnerVersion: "2.330.0", GuestContract: "10",
	}

	for name, tc := range map[string]struct {
		prepare func(t *testing.T, dir string)
		says    string
	}{
		"no record": {prepare: func(*testing.T, string) {}, says: "has made no container of ubuntu-2404-x64"},
		"a record that cannot be read": {
			prepare: func(t *testing.T, dir string) {
				t.Helper()

				if err := os.WriteFile(containerimage.Path(dir), []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			says: "could not be read",
		},
		"another deployment's record": {
			prepare: func(t *testing.T, dir string) {
				t.Helper()

				if err := containerimage.Add(dir, "fedcba9876543210", img); err != nil {
					t.Fatal(err)
				}
			},
			says: "has made no container of ubuntu-2404-x64",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			tc.prepare(t, dir)

			cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker, StateDir: dir}}

			prov, err := NewProvider(cfg, deployment)
			if err != nil {
				t.Fatal(err)
			}

			_, err = prov.Launch(t.Context(), provider.Spec{
				Name: "billet-runner-1", Image: "ubuntu-2404-x64@verified", Trust: provider.TrustTrusted,
				JITConfig: "jit", Command: []string{"./run.sh"},
			})
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Launch answered %v, want a refusal saying %q", err, tc.says)
			}
		})
	}
}
