package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// freeLoopbackPort is a port nothing on loopback holds as the test starts.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	return port
}

// THE CONTROLLER SERVES THE EDGE BY THE TIME IT IS READY: with server.edge set,
// the edge answers by the time the service manager is told the plane is serving,
// and refuses an unauthenticated API request. A runServer that stopped calling
// ServeEdge fails here; where in the order it is called is not held by this test.
//
// THE PORT IS CHOSEN, RELEASED AND THEN BOUND by the real runServer, which takes
// no listener from a test, so another process can take it in between; an attempt
// where nothing answered at all is made again on another port, and one where the
// edge answered wrongly is never retried.
func TestTheControllerServesTheEdgeByTheTimeItIsReady(t *testing.T) {
	t.Parallel()

	var health, api int
	for range 3 {
		health, api = serveEdgeOnce(t)
		if health != 0 {
			break
		}
	}
	if health != http.StatusOK || api != http.StatusUnauthorized {
		t.Errorf("when the plane said it was serving, the edge answered /healthz %d and an unauthenticated "+
			"API request %d; want 200 and 401 (0 is nothing answering)", health, api)
	}
}

// serveEdgeOnce runs the control plane with an edge on a free port, and answers
// what /healthz and an unauthenticated API request got once it said it was
// serving: 0 for a request nothing answered.
func serveEdgeOnce(t *testing.T) (int, int) {
	t.Helper()

	port := freeLoopbackPort(t)
	addr := "127.0.0.1:" + strconv.Itoa(port)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-client-secret\n"), 0o600); err != nil {
		t.Fatalf("write the secret: %v", err)
	}

	cfg := stopTestConfig(t)
	cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: "http://" + addr,
		GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liTest", ClientSecretFile: secret}}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	client := &http.Client{Timeout: 5 * time.Second}
	var health, api int

	run := stopTestRun(t, ctx, cfg, stopHooks{ready: func() error {
		defer stop()

		if resp, err := client.Get("http://" + addr + "/healthz"); err == nil {
			health = resp.StatusCode
			_ = resp.Body.Close()
		}
		if resp, err := client.Get("http://" + addr + "/api/v1/jobs"); err == nil {
			api = resp.StatusCode
			_ = resp.Body.Close()
		}

		return nil
	}})

	if run.exit != nil {
		t.Fatalf("the control plane exited with %v", run.exit)
	}

	return health, api
}
