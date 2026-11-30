package app

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// AND IT RUNS WHAT THE RECORD NAMES, BY ID, READ AT EACH LAUNCH: the node's provider
// hands docker this deployment's newest recorded image and never pulls it, and a
// newer image recorded while the node runs is what the next launch runs. A stub
// docker on PATH stands in, so nothing real is run. Not parallel: it sets PATH.
func TestTheNodesDockerProviderRunsTheRecordedImageByID(t *testing.T) {
	const deployment = "0123456789abcdef0123456789abcdef"

	bin := t.TempDir()
	argv := filepath.Join(bin, "argv")

	// UNDER THE FORK LOCK, so no fork elsewhere in the process inherits the file still
	// open for writing and makes the exec fail with ETXTBSY (golang.org/issue/22315).
	syscall.ForkLock.Lock()
	err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+argv+
		"\necho 0123456789abcdef\n"), 0o700)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	dir := t.TempDir()
	add := func(generation, digit string) string {
		t.Helper()

		id := "sha256:" + strings.Repeat(digit, 64)
		if err := containerimage.Add(dir, deployment, containerimage.Image{
			Name: "ubuntu-2404-x64", Generation: generation, ID: id,
			Tag: "billet.invalid/x/ubuntu-2404-x64:" + generation, Machine: "x86_64",
			BuiltAt: time.Now(), VerifiedAt: time.Now(), RunnerVersion: "2.330.0", GuestContract: "10",
		}); err != nil {
			t.Fatal(err)
		}

		return id
	}

	first := add("g20261123060000", "a")

	prov, err := NewProvider(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker,
		StateDir: dir}}, deployment)
	if err != nil {
		t.Fatal(err)
	}

	launch := func(name string) string {
		t.Helper()

		if err := os.Remove(argv); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		if _, err := prov.Launch(t.Context(), provider.Spec{
			Name: name, Image: "ubuntu-2404-x64@verified", Trust: provider.TrustTrusted,
			JITConfig: "jit", Command: []string{"./run.sh"},
		}); err != nil {
			t.Fatalf("Launch: %v", err)
		}

		body, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}

		return string(body)
	}

	if got := launch("billet-runner-1"); !strings.Contains(got, "--pull\nnever\n"+first+"\n./run.sh") {
		t.Fatalf("the launch ran\n%s\nwant %s by id, never pulled", got, first)
	}

	second := add("g20261130060000", "b")

	if got := launch("billet-runner-2"); !strings.Contains(got, "\n"+second+"\n./run.sh") {
		t.Fatalf("the launch after a newer record ran\n%s\nwant %s", got, second)
	}
}
