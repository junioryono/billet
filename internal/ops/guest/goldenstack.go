package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestgolden"
)

// stackPath is the PATH every command the stack runs is given, from nothing.
const stackPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// maxStackOutput bounds what a command the stack runs may answer on its standard output.
const maxStackOutput = 16 << 20

// dockerDaemonJSON is dockerd's configuration in the guest image.
const dockerDaemonJSON = "/etc/docker/daemon.json"

// stackSteps are the steps that bring an application's stack up in its guest (#518):
// guestclone's offline checkout and empty, the guest's dockerd and the docker CLI, the
// warm-up as the workspace account, and probes on the guest's loopback.
func stackSteps(repository, commit string) guestgolden.StackSteps {
	return guestgolden.StackSteps{
		Checkout: func(ctx context.Context, checkout, commit string) error {
			return guestclone.CheckoutCommit(ctx, checkout, commit, guestclone.Options{})
		},
		Docker: func(compose goldenspec.Compose, checkout string) guestgolden.Docker {
			return &dockerCLI{bin: "/usr/bin/docker", compose: compose, checkout: checkout,
				daemonJSON: dockerDaemonJSON, startUnit: true}
		},
		Probe: probeLoopback,
		WarmUp: func(ctx context.Context, argv []string, checkout string) error {
			return warmUp(ctx, argv, checkout, defaultSecretsUser, []string{
				"BILLET_GOLDEN_BUILD=1", "BILLET_CHECKOUT=" + checkout, "BILLET_REPOSITORY=" + repository,
				"BILLET_GOLDEN_COMMIT=" + commit,
			})
		},
		Empty:  guestclone.EmptyCheckout,
		Record: func(r guestgolden.StackRecord) error { return guestgolden.WriteStack(guestgolden.StackPath, r) },
	}
}

// runBounded runs name with args in dir, as cred when it is given and root otherwise, in an
// environment of env alone, in a process group of its own that ctx's end kills whole, and
// answers its standard output (to maxStackOutput). Its standard error is read by nothing:
// what the repository's stack writes is never quoted.
func runBounded(ctx context.Context, dir string, cred *syscall.Credential, env []string, name string,
	args ...string,
) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: a path this package names, with arguments it composes
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + stackPath, "LC_ALL=C"}, env...)
	cmd.Stdin = nil
	cmd.Stderr = io.Discard

	var stdout limitedBuffer

	cmd.Stdout = &stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}

		// THE WHOLE GROUP: compose, buildx and a warm-up's children are processes of their own.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// A GRANDCHILD HOLDING A PIPE never keeps Wait past this.
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %s: %w", filepath.Base(name), firstWord(args), err)
	}

	if stdout.over {
		return nil, fmt.Errorf("%s %s answered past its bound", filepath.Base(name), firstWord(args))
	}

	return stdout.b.Bytes(), nil
}

func firstWord(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}

	return ""
}

// limitedBuffer keeps at most maxStackOutput bytes and says whether more came.
type limitedBuffer struct {
	b    bytes.Buffer
	over bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	room := maxStackOutput - w.b.Len()
	if room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}

	if len(p) > max(room, 0) {
		w.over = true
	}

	return len(p), nil
}

// dockerCLI is guestgolden.Docker through the guest's docker CLI and its compose plugin, as
// root.
type dockerCLI struct {
	bin        string
	compose    goldenspec.Compose
	checkout   string
	daemonJSON string
	// startUnit starts docker.service; a test's dockerd is already running and is never
	// configured.
	startUnit bool
}

func (d *dockerCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	// THIS PROCESS'S OWN HOME: the docker CLI loads no plugin, compose among them, from a
	// configuration it cannot read (measured on the shared host, docker 29.9, 2026-12-04).
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find this process's home for docker: %w", err)
	}

	return runBounded(ctx, d.checkout, nil, []string{"HOME=" + home}, d.bin, args...)
}

// composeArgs is `docker compose` for the declared project: its files and env file beneath
// the checkout, its profiles, the checkout its directory.
func (d *dockerCLI) composeArgs(args ...string) []string {
	out := []string{"compose", "--project-directory", d.checkout, "--project-name", d.compose.Project}

	for _, f := range d.compose.Files {
		out = append(out, "--file", filepath.Join(d.checkout, f))
	}

	if d.compose.EnvFile != "" {
		out = append(out, "--env-file", filepath.Join(d.checkout, d.compose.EnvFile))
	}

	for _, p := range d.compose.Profiles {
		out = append(out, "--profile", p)
	}

	return append(out, args...)
}

// Start configures dockerd to keep its containers across its own restart (live-restore),
// merged into what the image configures, and starts it; it answers once dockerd answers.
func (d *dockerCLI) Start(ctx context.Context) error {
	if d.startUnit {
		if err := liveRestore(d.daemonJSON); err != nil {
			return err
		}

		if _, err := runBounded(ctx, "/", nil, nil, "/usr/bin/systemctl", "start", "docker.service"); err != nil {
			return err
		}
	}

	for {
		if _, err := d.run(ctx, "info", "--format", "{{.ServerVersion}}"); err == nil {
			return nil
		}

		pause := time.NewTimer(time.Second)

		select {
		case <-ctx.Done():
			pause.Stop()

			return ctx.Err()
		case <-pause.C:
		}
	}
}

// liveRestore sets live-restore in the daemon configuration at path, keeping every other key
// the image set; a configuration that is there and cannot be read is refused, never replaced.
func liveRestore(path string) error {
	config := map[string]any{}

	raw, err := os.ReadFile(path)

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read dockerd's configuration: %w", err)
	case len(bytes.TrimSpace(raw)) > 0:
		if err := json.Unmarshal(raw, &config); err != nil {
			return errors.New("dockerd's configuration is not one JSON object, so it is not changed")
		}
	}

	config["live-restore"] = true

	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(filepath.Dir(path), filepath.Base(path), 0o644, func(w io.Writer) error {
		_, err := w.Write(append(out, '\n'))

		return err
	})

	return err
}

// Services is every service the compose project names.
func (d *dockerCLI) Services(ctx context.Context) ([]string, error) {
	out, err := d.run(ctx, d.composeArgs("config", "--services")...)
	if err != nil {
		return nil, err
	}

	var services []string

	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			services = append(services, line)
		}
	}

	return services, nil
}

// Up builds, pulls and starts every service.
func (d *dockerCLI) Up(ctx context.Context) error {
	_, err := d.run(ctx, d.composeArgs("up", "--detach", "--build", "--quiet-pull")...)

	return err
}

// Remove stops and removes the services' containers and their anonymous volumes.
func (d *dockerCLI) Remove(ctx context.Context, services []string) error {
	_, err := d.run(ctx, d.composeArgs(append([]string{"rm", "--stop", "--force", "--volumes"}, services...)...)...)

	return err
}

// inspected is what Containers reads of `docker inspect`.
type inspected struct {
	ID    string `json:"Id"`
	State struct {
		Status   string `json:"Status"`
		ExitCode int    `json:"ExitCode"`
		Health   *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Privileged  bool              `json:"Privileged"`
		PidMode     string            `json:"PidMode"`
		IpcMode     string            `json:"IpcMode"`
		NetworkMode string            `json:"NetworkMode"`
		CapAdd      []string          `json:"CapAdd"`
		Devices     []json.RawMessage `json:"Devices"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type string `json:"Type"`
	} `json:"Mounts"`
}

// Containers is every container dockerd holds, whoever made it.
func (d *dockerCLI) Containers(ctx context.Context) ([]guestgolden.Container, error) {
	out, err := d.run(ctx, "ps", "--all", "--quiet", "--no-trunc")
	if err != nil {
		return nil, err
	}

	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}

	raw, err := d.run(ctx, append([]string{"inspect", "--type", "container"}, ids...)...)
	if err != nil {
		return nil, err
	}

	var all []inspected
	if err := json.Unmarshal(raw, &all); err != nil || len(all) != len(ids) {
		return nil, errors.New("docker inspect answered no container for every one dockerd listed")
	}

	containers := make([]guestgolden.Container, 0, len(all))

	for _, c := range all {
		out := guestgolden.Container{
			ID: c.ID, Project: c.Config.Labels["com.docker.compose.project"],
			Service: c.Config.Labels["com.docker.compose.service"], State: c.State.Status,
			ExitCode: c.State.ExitCode, Privileged: c.HostConfig.Privileged,
			HostPID: c.HostConfig.PidMode == "host", HostIPC: c.HostConfig.IpcMode == "host",
			HostNetwork: c.HostConfig.NetworkMode == "host", CapAdd: c.HostConfig.CapAdd,
			Devices: len(c.HostConfig.Devices),
		}

		if c.State.Health != nil {
			out.Health = c.State.Health.Status
		}

		for _, m := range c.Mounts {
			out.Mounts = append(out.Mounts, m.Type)
		}

		containers = append(containers, out)
	}

	return containers, nil
}

// warmUp runs argv in checkout as account, with its own groups (docker's among them), its
// home, and env, within ctx.
func warmUp(ctx context.Context, argv []string, checkout, account string, env []string) error {
	u, err := user.Lookup(account)
	if err != nil {
		return fmt.Errorf("find the workspace's account: %w", err)
	}

	uid, uerr := strconv.ParseUint(u.Uid, 10, 32)
	gid, gerr := strconv.ParseUint(u.Gid, 10, 32)

	if uerr != nil || gerr != nil || uid == 0 {
		return errors.New("the workspace's account is not one a warm-up may run as")
	}

	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}

	if os.Geteuid() != 0 {
		// A PROCESS THAT IS NOT ROOT may not set its groups: a test runs the warm-up as itself.
		cred.NoSetGroups = true
	} else {
		groups, err := u.GroupIds()
		if err != nil {
			return fmt.Errorf("read the workspace account's groups: %w", err)
		}

		for _, g := range groups {
			if n, err := strconv.ParseUint(g, 10, 32); err == nil {
				cred.Groups = append(cred.Groups, uint32(n))
			}
		}
	}

	// THE ACCOUNT'S PATH RESOLVES THE WARM-UP'S FIRST WORD, never billet's.
	_, err = runBounded(ctx, checkout, cred, append([]string{"HOME=" + u.HomeDir, "USER=" + u.Username,
		"LOGNAME=" + u.Username}, env...), "/usr/bin/env", append([]string{"--"}, argv...)...)

	return err
}

// probeLoopback judges one http or tcp health check once, on 127.0.0.1 whatever host the
// declaration wrote: an http check's request is built from its port and path, follows no
// redirect, and passes on 2xx or 3xx; a tcp check passes on a connection accepted.
func probeLoopback(ctx context.Context, h goldenspec.Health) bool {
	switch h.Kind {
	case goldenspec.HealthTCP:
		dialer := net.Dialer{Timeout: 2 * time.Second}

		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(h.Port))))
		if err != nil {
			return false
		}

		_ = conn.Close() //nolint:errcheck // the connection was accepted, which is the check

		return true
	case goldenspec.HealthHTTP:
		port, path := loopbackTarget(h.URL)
		if port == "" {
			return false
		}

		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(probe, http.MethodGet, "http://127.0.0.1:"+port+path, nil)
		if err != nil {
			return false
		}

		client := &http.Client{
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}

		resp, err := client.Do(req)
		if err != nil {
			return false
		}

		_ = resp.Body.Close() //nolint:errcheck // only the status is read

		return resp.StatusCode >= 200 && resp.StatusCode < 400
	}

	return false
}

// loopbackTarget is the port and path of a loopback URL goldenspec admitted: the port it
// names, else 80, and its path, else /.
func loopbackTarget(raw string) (string, string) {
	rest, ok := strings.CutPrefix(raw, "http://")
	if !ok {
		return "", ""
	}

	hostport, path, found := strings.Cut(rest, "/")
	path = "/" + path

	if !found {
		path = "/"
	}

	port := "80"
	if _, p, ok := strings.Cut(hostport, ":"); ok {
		port = p
	}

	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", ""
	}

	return port, path
}
