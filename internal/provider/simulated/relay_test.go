package simulated

import (
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// aWorkspace is a running workspace VMM on host, restored from a golden its own provider
// captured, permitting the preview ports named.
func aWorkspace(t *testing.T, p *Provider, workspaceID string, ports ...uint16) string {
	t.Helper()

	builder := provider.InstanceName(strings.Repeat("b", 32))
	if _, err := p.Launch(t.Context(), provider.Spec{Name: builder, Image: "golden-image", VCPU: 1, Memory: 1 << 30,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild}); err != nil {
		t.Fatalf("launch the golden build: %v", err)
	}

	evidence, err := p.Capture(t.Context(), builder, "golden-1", "acme/app")
	if err != nil {
		t.Fatalf("capture the golden: %v", err)
	}

	name := provider.InstanceName(strings.Repeat("c", 32))
	if _, err := p.LaunchWorkspace(t.Context(), provider.Spec{Name: name, Image: "golden-image", VCPU: 1,
		Memory: 1 << 30, Trust: provider.TrustTrusted, Workload: provider.WorkloadWorkspace,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: workspaceID, Volume: "workspace-" + workspaceID,
			PreviewPorts: ports}}, "golden-1", evidence); err != nil {
		t.Fatalf("launch the workspace: %v", err)
	}

	return name
}

func echoServe(conn net.Conn) { _, _ = io.Copy(conn, conn) } //nolint:errcheck // the dialler's reads are what is checked

// A WORKSPACE IS REACHED ONLY ON A PORT ITS SPEC PERMITS, as its namespace's rules would
// have it, and each refusal is the provider's sentinel for it.
func TestAWorkspaceIsReachedOnlyOnAPermittedPort(t *testing.T) {
	t.Parallel()

	host := NewHost()
	p, err := New("deployment-a", OnHost(host))
	if err != nil {
		t.Fatal(err)
	}

	instance := aWorkspace(t, p, "ws-1", 3000, 8080)
	host.ServeGuest("ws-1", 3000, echoServe)
	host.ServeGuest("ws-1", 22, echoServe)

	conn, err := p.DialWorkspace(t.Context(), instance, 3000)
	if err != nil {
		t.Fatalf("a permitted port: %v", err)
	}

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	back := make([]byte, 4)
	if _, err := io.ReadFull(conn, back); err != nil || string(back) != "ping" {
		t.Fatalf("the workspace answered %q, %v", back, err)
	}

	_ = conn.Close()

	if _, err := p.DialWorkspace(t.Context(), instance, 22); !errors.Is(err, provider.ErrPortNotPermitted) {
		t.Errorf("a port the spec does not permit, served or not: %v", err)
	}

	if _, err := p.DialWorkspace(t.Context(), instance, 8080); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("a permitted port nothing serves: %v", err)
	}

	other, err := New("deployment-b", OnHost(host))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.DialWorkspace(t.Context(), instance, 3000); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Errorf("another deployment reached this one's workspace: %v", err)
	}

	if _, err := p.DialWorkspace(t.Context(), provider.InstanceName(strings.Repeat("b", 32)), 3000); !errors.Is(err,
		provider.ErrNotWorkspace) {
		t.Errorf("a golden build was reached as a workspace: %v", err)
	}
}

// A GUEST'S TERMINAL IS WHAT ITS GUEST SERVES, and nothing served is ErrNoGuestListener.
func TestAGuestServesWhatItRegistered(t *testing.T) {
	t.Parallel()

	host := NewHost()
	p, err := New("deployment-a", OnHost(host))
	if err != nil {
		t.Fatal(err)
	}

	instance := aWorkspace(t, p, "ws-1")

	if _, err := p.DialGuest(t.Context(), instance, 5151); !errors.Is(err, provider.ErrNoGuestListener) {
		t.Fatalf("a guest serving nothing: %v", err)
	}

	host.ServeGuest("ws-1", 5151, echoServe)

	conn, err := p.DialGuest(t.Context(), instance, 5151)
	if err != nil {
		t.Fatalf("a guest serving a terminal: %v", err)
	}

	_ = conn.Close()

	if _, err := p.DialGuest(t.Context(), provider.InstanceName(strings.Repeat("d", 32)), 5151); err == nil ||
		errors.Is(err, provider.ErrNoGuestListener) {
		t.Errorf("an instance that does not exist: %v", err)
	}
}
