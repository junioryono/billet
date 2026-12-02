package simulated

import (
	"context"
	"fmt"
	"io"

	"github.com/junioryono/billet/internal/provider"
)

// A browser session (#1022), modelled as a workspace is: nothing runs, so its guest's
// engine is what the harness registers on the host (ServeBrowsers), reached only through
// the session its restore recorded. The contract is the one a real backend keeps: a
// launch is checked as provider.CheckBrowser checks it, restores only a golden this
// host holds, and a dial reaches only the session the instance was started for.

var _ provider.BrowserHost = (*Provider)(nil)

// ServeBrowsers has every browser session's guest answer a connection to port with what
// engine answers for that session. A nil engine stops serving.
func (h *Host) ServeBrowsers(engine func(session string, port int) Serve) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.browsers = engine
}

// BrowserReady is WorkspaceReady's answer: a session runs where a workspace's namespace
// can be made.
func (p *Provider) BrowserReady(context.Context) error { return p.ready() }

// LaunchBrowser restores a golden into a browser session's VMM. Asked again for the same
// session, the same instance.
func (p *Provider) LaunchBrowser(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := provider.CheckBrowser(spec); err != nil {
		return nil, err
	}

	if _, ours := provider.LeaseOf(spec.Name); !ours {
		return nil, fmt.Errorf("simulated: %s names no lease", spec.Name)
	}

	if err := p.Accepts(spec.Trust); err != nil {
		return nil, err
	}

	if err := p.ready(); err != nil {
		return nil, err
	}

	session := spec.Browser.SessionID

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if existing, ok := p.host.instances[spec.Name]; ok && existing.owner == p.owner &&
		existing.workload == provider.WorkloadBrowser && existing.workspace == session {
		return p.render(existing), nil
	}

	if _, err := p.golden(snapshot, want); err != nil {
		return nil, err
	}

	return p.recordLocked(spec, session, "")
}

// DialBrowser connects to a port of session's guest, refusing an instance that is not
// this deployment's browser session of session.
func (p *Provider) DialBrowser(ctx context.Context, instance, session string, port int) (io.ReadWriteCloser,
	error,
) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.host.mu.Lock()
	r, ok := p.host.instances[instance]

	var serve Serve
	if ok && r.owner == p.owner && p.host.browsers != nil {
		serve = p.host.browsers(session, port)
	}
	p.host.mu.Unlock()

	switch {
	case !ok || r.owner != p.owner || r.workload != provider.WorkloadBrowser || r.workspace != session:
		return nil, fmt.Errorf("simulated: %w: %s runs no such browser session", provider.ErrNotWorkspace, instance)
	case serve == nil:
		return nil, fmt.Errorf("simulated: %s, port %d: %w", instance, port, provider.ErrNoGuestListener)
	}

	return connect(serve), nil
}
