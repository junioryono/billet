package simulated

import (
	"context"
	"errors"

	"github.com/junioryono/billet/internal/provider"
)

// A workspace's owner's home, settled by its guest before its VMM is stopped (#1316): the
// simulated guest settles, syncs and starts its agent again as a host's script says, and
// the host records each act, by the workspace it was asked of.

var _ provider.HomeSettler = (*Provider)(nil)

// ScriptHomeUnsettled makes every later settle and sync answer unsettled for why, as a guest
// whose agent did not end or whose home could not be written back would; "" settles again.
func (h *Host) ScriptHomeUnsettled(why string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.homeUnsettled = why
}

// ScriptAgentNotRestarted makes every later start of an agent again fail.
func (h *Host) ScriptAgentNotRestarted(failed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.agentNotRestarted = failed
}

// HomeActs is every settle, sync and start of an agent again asked of a guest, each
// "<act> <workspace>", oldest first.
func (h *Host) HomeActs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.homeActs...)
}

// SettleHome settles instance's home as the host's script says.
func (p *Provider) SettleHome(_ context.Context, instance string) error {
	return p.homeAct(instance, "settle", func(h *Host) error {
		if h.homeUnsettled != "" {
			return &provider.HomeUnsettled{Why: h.homeUnsettled}
		}

		return nil
	})
}

// SyncHome syncs instance's home as the host's script says.
func (p *Provider) SyncHome(_ context.Context, instance string) error {
	return p.homeAct(instance, "sync", func(h *Host) error {
		if h.homeUnsettled != "" {
			return &provider.HomeUnsettled{Why: h.homeUnsettled}
		}

		return nil
	})
}

// ResumeAgent starts instance's agent again as the host's script says.
func (p *Provider) ResumeAgent(_ context.Context, instance string) error {
	return p.homeAct(instance, "resume-agent", func(h *Host) error {
		if h.agentNotRestarted {
			return &provider.HomeUnsettled{Why: provider.UnsettledAgent}
		}

		return nil
	})
}

// homeAct records act of instance's workspace and answers what answer says; an instance
// that is not a workspace's VMM this deployment runs could not be asked.
func (p *Provider) homeAct(instance, act string, answer func(*Host) error) error {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace {
		return &provider.HomeUnsettled{Why: provider.UnsettledUnanswered,
			Err: errors.New("simulated: no workspace's VMM to ask")}
	}

	p.host.homeActs = append(p.host.homeActs, act+" "+r.workspace)

	return answer(p.host)
}
