//go:build linux

package guest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestgolden"
)

// realCompose is a project of images the shared host already holds, pulled never: a warm
// service with its own healthcheck on a named volume, and a one-shot.
const realCompose = `services:
  db:
    image: nginx:alpine
    pull_policy: never
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://127.0.0.1/"]
      interval: 1s
      timeout: 2s
      retries: 30
    volumes: [data:/data]
  once:
    image: nginx:alpine
    pull_policy: never
    entrypoint: ["true"]
volumes:
  data: {}
`

// THE DOCKER ADAPTER READS A REAL DOCKERD AS THE BUILD NEEDS IT (#518), measured against the
// shared host's: compose's own list of services, a project brought up, every container with
// its compose labels, its health, a one-shot's exit and a named volume's mount, and a
// service's containers removed. It runs where a dockerd answers and holds nginx:alpine, and
// never configures that dockerd.
func TestTheDockerAdapterReadsARealDockerd(t *testing.T) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker here")
	}

	if err := exec.CommandContext(t.Context(), bin, "image", "inspect", "nginx:alpine").Run(); err != nil {
		t.Skip("no dockerd here answering with nginx:alpine")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(realCompose), 0o600); err != nil {
		t.Fatal(err)
	}

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}

	project := "n8b2b" + hex.EncodeToString(suffix)
	d := &dockerCLI{bin: bin, compose: goldenspec.Compose{Files: []string{"compose.yaml"}, Project: project},
		checkout: dir}

	t.Cleanup(func() {
		down := exec.CommandContext(context.WithoutCancel(t.Context()), bin, "compose", "--project-name", project,
			"--project-directory", dir, "--file", filepath.Join(dir, "compose.yaml"), "down", "--volumes",
			"--remove-orphans")
		_ = down.Run() //nolint:errcheck // teardown of the test's own project
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start against a running dockerd: %v", err)
	}

	services, err := d.Services(ctx)
	if err != nil {
		t.Fatalf("Services: %v", err)
	}

	slices.Sort(services)

	if !slices.Equal(services, []string{"db", "once"}) {
		t.Fatalf("compose names %q, want db and once", services)
	}

	if err := d.Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
	}

	own := func() map[string]guestgolden.Container {
		t.Helper()

		all, err := d.Containers(ctx)
		if err != nil {
			t.Fatalf("Containers: %v", err)
		}

		out := map[string]guestgolden.Container{}

		for _, c := range all {
			if c.Project == project {
				out[c.Service] = c
			}
		}

		return out
	}

	var seen map[string]guestgolden.Container

	for {
		seen = own()
		if seen["db"].Health == "healthy" && seen["once"].State == "exited" {
			break
		}

		if ctx.Err() != nil {
			t.Fatalf("the project never came up healthy: %+v", seen)
		}

		time.Sleep(500 * time.Millisecond) //nolint:forbidigo // a real dockerd's healthcheck runs on its own clock
	}

	db, once := seen["db"], seen["once"]

	if len(db.ID) != 64 || db.State != "running" || db.Privileged || db.HostNetwork || db.HostPID ||
		len(db.CapAdd) != 0 || db.Devices != 0 || !slices.Equal(db.Mounts, []string{"volume"}) {
		t.Errorf("the warm service reads %+v, want running, healthy, given nothing, on one named volume", db)
	}

	if once.ExitCode != 0 {
		t.Errorf("the one-shot exited %d, want 0", once.ExitCode)
	}

	if err := d.Remove(ctx, []string{"once"}); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if after := own(); len(after) != 1 || after["db"].ID != db.ID {
		t.Errorf("after the one-shot's removal the project holds %+v, want db alone", after)
	}
}
