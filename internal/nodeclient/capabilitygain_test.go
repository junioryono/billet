package nodeclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
)

// A NODE THAT CAN DO MORE WITH WORKSPACES THAN IT REGISTERED SAYS SO (#1302): a node whose
// egress host became ready after its start, its sweep finding it, registers again, and that
// registration reaches the plane carrying what it gained, beside what it had.
func TestAGainedWorkspaceCapabilityReachesThePlane(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []*nodeapi.WorkspaceCapability
	)

	_, c := harnessBehind(t, 5*time.Second, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/register" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read a registration: %v", err)
				}

				var req nodeapi.RegisterRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Errorf("decode a registration: %v", err)
				}

				mu.Lock()
				seen = append(seen, req.Workspaces)
				mu.Unlock()

				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			next.ServeHTTP(w, r)
		})
	})

	var ready atomic.Bool

	compute := &fakeCompute{}
	swept := func() int {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				if !ready.Load() {
					return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}
				}

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	registered := func() []*nodeapi.WorkspaceCapability {
		mu.Lock()
		defer mu.Unlock()

		return append([]*nodeapi.WorkspaceCapability(nil), seen...)
	}

	waitUntil(t, "the first registration", func() bool { return len(registered()) > 0 })

	if first := registered()[0]; first == nil || first.Runs || !first.Builds {
		t.Fatalf("the first registration said %+v, want what the node could do at its start", first)
	}

	ready.Store(true)

	waitUntil(t, "a registration carrying the gain", func() bool {
		for _, w := range registered() {
			if w != nil && w.Runs && w.Builds {
				return true
			}
		}

		return false
	})

	// ONCE PER GAIN: sweeps that find nothing more register nothing more.
	after, sweeps := len(registered()), swept()

	waitUntil(t, "three more sweeps", func() bool { return swept() >= sweeps+3 })

	if got := len(registered()); got != after {
		t.Fatalf("the node registered %d more times with nothing more gained", got-after)
	}
}

// waitUntil waits, within a bound, for cond.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// ONCE RUNNING WORKSPACES AND BROWSER SESSIONS ARE BOTH PUBLISHED, NOTHING IS ASKED AGAIN
// (#1302): asking can change the host's rules, and gains nothing a host's readiness gates.
// Published with one of them, the node asks, gains the other, and asks no more.
func TestACapabilityIsNotAskedForOnceEverythingItGatesIsPublished(t *testing.T) {
	t.Parallel()

	_, c := harness(t)

	compute := &fakeCompute{}

	var asked atomic.Int32

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				asked.Add(1)

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	swept := func() int {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept
	}

	waitUntil(t, "the capability asked for", func() bool { return asked.Load() > 0 })

	sweeps := swept()
	waitUntil(t, "five more sweeps", func() bool { return swept() >= sweeps+5 })

	if n := asked.Load(); n != 1 {
		t.Fatalf("the capability was asked for %d times, want once: published with one flag, it gains the other", n)
	}
}
