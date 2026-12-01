package firecracker

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/provider"
)

var _ provider.BrowserHost = (*Provider)(nil)

// A BROWSER SESSION IS A RESTORE OF A BROWSER GOLDEN IN A NETWORK NAMESPACE OF ITS OWN
// (#1022), made by the same restore a workspace's fork is: the namespace and its rules
// recorded before anything is made and held until the fork is proved unique and released
// (#938, #1070), every port but the hold's unreachable until then (reachable), and the
// destroy's proof the same (#1094). It never has a checkout, so nothing in it is anyone's
// data, and a fork that cannot be finished is ended and restored afresh.

// BrowserReady is nil when this node can start a browser session now: everything
// WorkspaceReady asks for its network and its goldens, and nothing of a checkout's.
func (p *Provider) BrowserReady(ctx context.Context) error {
	if !p.pool.IsValid() {
		return fmt.Errorf("%w: this node has no node.firecracker.workspace_network to give a browser session's "+
			"veth an address in", provider.ErrWorkspaceNotReady)
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return fmt.Errorf("%w: the host's rules around browser sessions are not in force: %w",
			provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.goldens(); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	return nil
}

// LaunchBrowser restores the golden want names as spec's VMM, in a network namespace of
// its own, and answers only once the fork is recorded proved unique and released and
// its namespace is open.
//
// ASKED AGAIN, IT FINISHES: a launch whose answer was lost finds its fork by name and
// opens its namespace again as its record says. A fork found that was never released,
// never proved, or not executing is ended and restored afresh, once in this call.
func (p *Provider) LaunchBrowser(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	if err := provider.CheckBrowser(spec); err != nil {
		return nil, fmt.Errorf("firecracker: %w", err)
	}

	inst, err := p.launchBrowserOnce(ctx, spec, snapshot, want)
	if errors.Is(err, errEndedAfresh) && ctx.Err() == nil {
		p.log.Info("a browser session's fork was ended before it was finished; restoring it afresh",
			"runner", spec.Name, "reason", err)

		inst, err = p.launchBrowserOnce(ctx, spec, snapshot, want)
		if errors.Is(err, errEndedAfresh) {
			return nil, fmt.Errorf("firecracker: %s was restored afresh and ended again: %w", spec.Name, err)
		}
	}

	return inst, err
}

// launchBrowserOnce is one attempt of LaunchBrowser, answering errEndedAfresh for a
// fork it ended because it could not be finished.
func (p *Provider) launchBrowserOnce(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	inst, found, err := p.Find(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	// A RESTORE RELEASES ONLY A FORK PROVED UNIQUE, and opens its namespace only then
	// (startAndRestore).
	if !found {
		return p.Restore(ctx, spec, snapshot, want)
	}

	if !inst.Running {
		// ENDED ONLY ON WHAT ITS VMM ANSWERS under the teardown's own hold of the lease's
		// lock (destroyNotExecuting): one running by then is finished like any other.
		err := p.destroyNotExecuting(context.WithoutCancel(ctx), spec.Name)

		switch {
		case errors.Is(err, errExecutingNow):
			inst = &Instance{ID: spec.Name, Name: spec.Name, Running: true}
		case err != nil:
			return nil, fmt.Errorf("firecracker: %s exists and is not running, and could not be torn down: %w",
				spec.Name, err)
		default:
			return nil, fmt.Errorf("firecracker: %s was not executing, and was torn down: %w", spec.Name,
				errEndedAfresh)
		}
	}

	if err := p.finishBrowser(ctx, spec.Name); err != nil {
		if !errors.Is(err, errNeverReleased) && !errors.Is(err, errNeverProved) {
			return nil, err
		}

		// A FORK NEVER RELEASED OR NEVER PROVED holds its golden's identity, and may wait
		// at its hold for ever: ended, on its record read again under the teardown's hold
		// of the lease's lock, and restored afresh.
		if derr := p.destroyUnproved(context.WithoutCancel(ctx), spec.Name); derr != nil {
			if errors.Is(derr, errProvedSince) {
				if err := p.finishBrowser(ctx, spec.Name); err != nil {
					return nil, err
				}

				return inst, nil
			}

			return nil, errors.Join(err, fmt.Errorf("firecracker: %s could not be ended: %w", spec.Name, derr))
		}

		return nil, fmt.Errorf("firecracker: %s was ended: %w: %w", spec.Name, err, errEndedAfresh)
	}

	return inst, nil
}

// finishBrowser opens a running browser fork's namespace as its record says, under the
// lease's lock, only once the fork is recorded proved unique and released: a launch whose
// open failed after the release left it held, and one asked again finds it so.
func (p *Provider) finishBrowser(ctx context.Context, name string) error {
	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	res, err := resourcesOf(p.jailFor(name))
	if err != nil {
		return fmt.Errorf("firecracker: read what %s was allocated: %w", name, err)
	}

	switch {
	case res.Workspace == nil:
		return fmt.Errorf("firecracker: %s runs in no namespace of its own, so it is no browser session", name)
	case res.Checkout != "":
		return fmt.Errorf("firecracker: %s holds a checkout, so it is a workspace's, not a browser session's", name)
	case !res.Released:
		return errNeverReleased
	case !res.Unique.proved():
		return errNeverProved
	}

	return p.openWorkspaceNetwork(ctx, name)
}

// destroyUnproved ends a browser fork only while its record, read under the same hold of
// the lease's lock as the teardown, still lacks its proof: a launch beside this one may
// have ended that fork and restored a proved, released one under the same name since.
func (p *Provider) destroyUnproved(ctx context.Context, name string) error {
	return p.destroyGuarded(ctx, name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if res.Released && res.Unique.proved() {
			return errProvedSince
		}

		return nil
	})
}
