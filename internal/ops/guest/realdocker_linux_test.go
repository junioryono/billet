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
  given:
    image: nginx:alpine
    pull_policy: never
    privileged: true
    security_opt: [systempaths=unconfined]
    pid: host
    ipc: host
    uts: host
    cap_add: [SYS_PTRACE]
    device_cgroup_rules: ["c 1:3 r"]
    volumes: [bound:/data]
    tmpfs: [/scratch]
  unmasked:
    image: nginx:alpine
    pull_policy: never
    security_opt: [systempaths=unconfined]
volumes:
  data: {}
  bound:
    driver: local
    driver_opts: {type: none, o: bind, device: /tmp}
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

	// THE DAEMON THE ADAPTER REACHES, asked and torn down through it: its environment is built
	// from nothing, so a DOCKER_HOST or a context of the caller's names no other daemon.
	if _, err := d.run(t.Context(), "image", "inspect", "nginx:alpine"); err != nil {
		t.Skip("no dockerd here answering with nginx:alpine")
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		if _, err := d.run(ctx, d.composeArgs("down", "--volumes", "--remove-orphans")...); err != nil {
			t.Errorf("the test's own project was not torn down: %v", err)
		}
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

	if !slices.Equal(services, []string{"db", "given", "once", "unmasked"}) {
		t.Fatalf("compose names %q, want db, given, once and unmasked", services)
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
		if seen["db"].Health == "healthy" && seen["once"].State == "exited" && seen["given"].State == "running" &&
			seen["unmasked"].State == "running" {
			break
		}

		if ctx.Err() != nil {
			t.Fatalf("the project never came up healthy: %+v", seen)
		}

		time.Sleep(500 * time.Millisecond)
	}

	db, once := seen["db"], seen["once"]

	if len(db.ID) != 64 || db.State != "running" || db.Privileged || db.HostNetwork || db.HostPID ||
		len(db.CapAdd) != 0 || db.Devices != 0 || db.Unconfined ||
		!slices.Equal(db.Mounts, []guestgolden.Mount{{Type: "volume", Driver: "local"}}) {
		t.Errorf("the warm service reads %+v, want running, healthy, given nothing, on one plain volume", db)
	}

	// WHAT A REAL DOCKERD SAYS OF ONE GIVEN THE GUEST, read field by field: each must reach
	// the judgement, never a zero value.
	given := seen["given"]
	if !given.Privileged || !given.HostPID || !given.HostIPC || !given.HostUTS ||
		!slices.Contains(given.CapAdd, "SYS_PTRACE") && !slices.Contains(given.CapAdd, "CAP_SYS_PTRACE") ||
		given.Devices == 0 || !given.Unconfined {
		t.Errorf("the container given the guest reads %+v, want every grant read", given)
	}

	bound := slices.IndexFunc(given.Mounts, func(m guestgolden.Mount) bool { return m.Type == "volume" })
	if bound < 0 || given.Mounts[bound].Driver != "local" || given.Mounts[bound].Options == 0 {
		t.Errorf("the volume binding a path reads %+v, want the local driver with its options", given.Mounts)
	}

	// /proc's AND /sys's MASKS TURNED OFF, and nothing else: compose writes systempaths=unconfined
	// as empty masked and read-only paths, not as a security option.
	if !seen["unmasked"].Unconfined || seen["unmasked"].Privileged {
		t.Errorf("a container whose system paths are unmasked reads %+v, want it unconfined", seen["unmasked"])
	}

	// A SERVICE'S tmpfs, which compose writes into HostConfig and not always its mounts.
	if !slices.ContainsFunc(given.Mounts, func(m guestgolden.Mount) bool { return m.Type == "tmpfs" }) {
		t.Errorf("the container's tmpfs was not read: %+v", given.Mounts)
	}

	// AND THE WARM SERVICE'S OWN PROBE, timed: a healthy service names when its last probe began.
	if db.HealthAt.IsZero() || time.Since(db.HealthAt) > time.Minute {
		t.Errorf("the warm service's last probe began at %v, want a moment ago", db.HealthAt)
	}

	if once.ExitCode != 0 {
		t.Errorf("the one-shot exited %d, want 0", once.ExitCode)
	}

	if err := d.Remove(ctx, []string{"once"}); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if after := own(); len(after) != 3 || after["db"].ID != db.ID || after["once"].ID != "" {
		t.Errorf("after the one-shot's removal the project holds %+v, want db, given and unmasked", after)
	}
}
