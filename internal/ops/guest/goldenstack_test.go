package guest

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

// DOCKERD KEEPS ITS CONTAINERS ACROSS ITS RESTART, AND KEEPS WHAT THE IMAGE CONFIGURED (#518):
// live-restore is merged into the configuration, every other key kept, and one that cannot be
// read is refused, never replaced.
func TestLiveRestoreIsMergedIntoDockerdsConfiguration(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "daemon.json")
	if err := os.WriteFile(path, []byte(`{"storage-driver":"overlay2","dns":["172.17.0.1"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := liveRestore(path); err != nil {
		t.Fatalf("liveRestore: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	if got["live-restore"] != true || got["storage-driver"] != "overlay2" || got["dns"] == nil {
		t.Errorf("dockerd's configuration is %v, want live-restore beside every key it had", got)
	}

	absent := filepath.Join(t.TempDir(), "daemon.json")
	if err := liveRestore(absent); err != nil {
		t.Errorf("no configuration: liveRestore = %v, want one written", err)
	}

	broken := filepath.Join(t.TempDir(), "daemon.json")
	if err := os.WriteFile(broken, []byte(`{"storage-driver":`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := liveRestore(broken); err == nil {
		t.Error("a configuration that cannot be read was replaced")
	}

	if raw, _ := os.ReadFile(broken); string(raw) != `{"storage-driver":` {
		t.Errorf("a configuration that cannot be read now reads %q, want it untouched", raw)
	}
}

// A HEALTH CHECK REACHES THE GUEST'S LOOPBACK ALONE (#518): an http check is asked of
// 127.0.0.1 at its port and path, whatever host it named, passes on 2xx or 3xx, follows no
// redirect, and fails on anything else; a tcp check passes on a connection accepted.
func TestAHealthCheckReachesTheGuestsLoopbackAlone(t *testing.T) {
	t.Parallel()

	var redirected bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusNoContent)
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/elsewhere":
			redirected = true
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for url, want := range map[string]bool{
		"http://localhost:" + port + "/ok":    true,
		"http://127.0.0.1:" + port + "/moved": true,
		"http://127.0.0.1:" + port + "/fails": false,
		"http://127.0.0.1:1/ok":               false,
	} {
		if got := probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthHTTP, URL: url}); got != want {
			t.Errorf("probe of %s = %t, want %t", url, got, want)
		}
	}

	if redirected {
		t.Error("a redirect was followed")
	}

	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}

	if !probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthTCP, Port: uint16(n)}) {
		t.Error("a tcp check on a listening port failed")
	}

	if probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthTCP, Port: 1}) {
		t.Error("a tcp check on a closed port passed")
	}

	for raw, want := range map[string][2]string{
		"http://localhost/healthz":      {"80", "/healthz"},
		"http://127.0.0.1:3000":         {"3000", "/"},
		"http://127.0.0.1:3000/a/b%20c": {"3000", "/a/b%20c"},
		"https://127.0.0.1/":            {"", ""},
	} {
		if port, path := loopbackTarget(raw); port != want[0] || path != want[1] {
			t.Errorf("loopbackTarget(%q) = %q %q, want %q %q", raw, port, path, want[0], want[1])
		}
	}
}

// A COMMAND THE STACK RUNS ENDS AT ITS BOUND, WHATEVER IT DOES (#518): one that ignores
// SIGTERM, with a child holding its standard output open, is killed with its whole group,
// and the build goes on within seconds of its bound.
func TestACommandTheStackRunsEndsAtItsBound(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	dir := t.TempDir()
	started := time.Now()

	_, err := runBounded(ctx, dir, nil, nil, "/bin/sh", "-c",
		`trap "" TERM; sleep 300 & echo $! >grandchild; wait`)
	if err == nil {
		t.Fatal("a command past its bound answered no error")
	}

	// AT ONCE, NOT AFTER THE WAIT'S OWN DELAY, which would end it without its group.
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("a command past its bound held the build %s", took)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "grandchild"))
	if err != nil {
		t.Fatal(err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}

	// AND ITS GROUP WITH IT: the child it started is gone too.
	gone := false

	for range 20 {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			gone = true

			break
		}

		time.Sleep(100 * time.Millisecond) //nolint:forbidigo // the kernel reaps the group on its own clock
	}

	if !gone {
		_ = syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // the test's own leftover

		t.Error("a command past its bound left the child it started running")
	}

	if out, err := runBounded(t.Context(), t.TempDir(), nil, nil, "/bin/sh", "-c", "printf answered"); err != nil ||
		string(out) != "answered" {
		t.Errorf("a command within its bound answered %q, %v", out, err)
	}

	if _, err := runBounded(t.Context(), t.TempDir(), nil, []string{"SECRET=x"}, "/bin/sh", "-c",
		`printf '%s' "$HOME" >&2; exit 3`); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("a command that failed answered %v, want an error quoting nothing it wrote", err)
	}
}
