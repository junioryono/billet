package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay"
)

// The operator's way to a terminal in a job's VM. The peer has been checked by the socket
// (peerListener), the lease by the ledger, and the tier by this config, before a node is asked.
const (
	operatorAttachPath     = "/v1/attach"
	operatorAttachExitPath = "/v1/attach/exited"
	operatorAttachProtocol = "billet-attach"
	// operatorHoldEndWait bounds writing that a hold ended, after its session did.
	operatorHoldEndWait = 5 * time.Second
)

// attach joins an operator's connection to a terminal in a job's VM. Everything that can be
// refused is refused before the upgrade, so it arrives as a status.
func (s *operatorServer) attach(ctx context.Context, cfg *config.Config, w http.ResponseWriter, r *http.Request) {
	leaseID := r.URL.Query().Get("lease")

	openCtx, cancel := context.WithTimeout(ctx, operatorWait)
	defer cancel()

	lease, err := s.jobs.Lease(openCtx, leaseID)

	switch {
	// A LEASE THAT HAS ENDED READS AS NOT FOUND, so this is what a finished job gets too.
	case errors.Is(err, alloc.ErrLeaseNotFound):
		http.Error(w, "no job with this lease is running: it has finished, or never ran here", http.StatusNotFound)

		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	tier, known := cfg.TierByLabel(lease.Tier)
	if !known || !tier.Attachable() {
		http.Error(w, fmt.Sprintf("tier %s does not set debug.attach", lease.Tier), http.StatusForbidden)

		return
	}

	if lease.Node == "" || !mayHoldVM(lease.Phase) {
		http.Error(w, fmt.Sprintf("this job's VM is not running: its lease is %s", lease.Phase), http.StatusConflict)

		return
	}

	// COUNTED BEFORE THE GUEST IS REACHED, so a hold cannot end between the guest opening
	// and the count, which would destroy the VM under a terminal just opened; one that is
	// not reached is counted out again, ending nothing.
	s.book.Began(leaseID)

	guest, err := s.plane.OpenGuestStream(openCtx, lease.Node, leaseID)
	if err != nil {
		s.book.Ended(ctx, leaseID, false)
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	operator, err := nodeplane.UpgradeStream(w, operatorAttachProtocol)
	if err != nil {
		_ = guest.Close()
		s.book.Ended(ctx, leaseID, false)
		s.log.Warn("could not take a terminal's connection on the operator socket", "error", err)

		return
	}

	s.log.Info("an operator attached to a job's VM", "lease", leaseID, "node", lease.Node, "tier", lease.Tier)

	defer s.sessionEnded(ctx, leaseID)

	relay.Bridge(ctx, operator, guest)
}

// mayHoldVM says a lease in this phase may have a VM to reach. Whether it really does is the node's
// to say, which it does when it reaches for one, so this refuses only what certainly has none.
//
// LAUNCHING IS WHERE A RUNNING JOB'S LEASE STAYS: nothing in production advances one to online or
// busy. CUSTODY is what a node that restarted adopts what survived into, and QUARANTINE what a lease
// nobody renewed for a while becomes, a held VM among them in either.
func mayHoldVM(phase alloc.Phase) bool {
	switch phase {
	case alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy, alloc.PhaseCustody, alloc.PhaseQuarantine:
		return true
	default:
		return false
	}
}

func (s *operatorServer) sessionBegan(leaseID string) { s.book.Began(leaseID) }

func (s *operatorServer) sessionEnded(ctx context.Context, leaseID string) {
	s.log.Info("an operator's session in a job's VM ended", "lease", leaseID)
	s.book.Ended(ctx, leaseID, false)
}

// shellExited notes that a session's shell ended, which its command says, since neither this process
// nor the node reads the frames that carry it.
func (s *operatorServer) shellExited(w http.ResponseWriter, r *http.Request) {
	if err := s.book.ShellExited(r.Context(), r.URL.Query().Get("lease")); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// holdEnder is what the session book ends a hold through.
type holdEnder interface {
	EndLeaseHold(ctx context.Context, leaseID, by string) (bool, error)
}

// attachSessions is the terminals open to each lease's VM, an operator's through the
// operator socket and a triggering user's through the SSH gateway alike, and whether one's
// shell has exited: which is what may end a hold on a failed job's VM. ONE BOOK FOR BOTH,
// under one mutex, or the last of one kind closing would end a hold while a terminal of
// the other kind was still open in it.
type attachSessions struct {
	jobs holdEnder
	log  *slog.Logger

	// mu guards sessions, the terminals open to each lease.
	mu       sync.Mutex
	sessions map[string]int
	// exited are the leases one of whose sessions' shells has ended.
	exited map[string]bool
}

func newAttachSessions(jobs holdEnder, log *slog.Logger) *attachSessions {
	return &attachSessions{jobs: jobs, log: log, sessions: map[string]int{}, exited: map[string]bool{}}
}

// Began counts a terminal in.
func (b *attachSessions) Began(leaseID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.sessions[leaseID]++
}

// ShellExited notes that a session's shell ended. THE OPERATOR COMMAND'S WORD USUALLY
// ARRIVES AFTER THE SESSION HAS GONE: the guest closes behind its exit frame, and that close
// beats the command's new connection here. So with no session left this ends the hold
// itself, since this was the last and its shell exited.
func (b *attachSessions) ShellExited(ctx context.Context, leaseID string) error {
	// UNDER THE LOCK A SESSION IS COUNTED UNDER, across the write: a session opening between the look
	// and the end would otherwise have its VM destroyed under it.
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.sessions[leaseID] > 0 {
		b.exited[leaseID] = true

		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, operatorHoldEndWait)
	defer cancel()

	_, err := b.jobs.EndLeaseHold(ctx, leaseID, alloc.HoldEndedBySession)

	return err
}

// Ended counts a terminal out, noting first whether its shell exited, which the SSH gateway
// knows itself since it reads the frames. THE LAST ONE CLOSING ENDS A HOLD ONLY IF A SHELL
// EXITED: whoever was looking has finished, so the capacity need not wait out the bound. A
// connection that merely went says nothing of that, whether it was a dropped link, a node
// restarting or this process stopping, and the VM they were looking at must not go with it;
// the bound still ends it.
func (b *attachSessions) Ended(ctx context.Context, leaseID string, shellExited bool) {
	// UNDER THE LOCK A SESSION IS COUNTED UNDER, across the write: a session opening between the look
	// and the end would otherwise have its VM destroyed under it.
	b.mu.Lock()
	defer b.mu.Unlock()

	if shellExited {
		b.exited[leaseID] = true
	}

	b.sessions[leaseID]--
	last := b.sessions[leaseID] <= 0
	exited := b.exited[leaseID]

	if last {
		delete(b.sessions, leaseID)
		delete(b.exited, leaseID)
	}

	if !last || !exited || ctx.Err() != nil {
		return
	}

	endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), operatorHoldEndWait)
	defer cancel()

	if _, err := b.jobs.EndLeaseHold(endCtx, leaseID, alloc.HoldEndedBySession); err != nil {
		b.log.Warn("could not end a held job's hold after its session closed; its bound still ends it",
			"lease", leaseID, "error", err)
	}
}

// AttachedShellExited tells the control plane that a session's shell ended, while the session is still
// connected. ErrNoController says nothing answered, which costs a hold its early end and nothing else.
func AttachedShellExited(ctx context.Context, cfg *config.Config, leaseID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://operator"+operatorAttachExitPath+"?lease="+url.QueryEscape(leaseID), http.NoBody)
	if err != nil {
		return err
	}

	resp, err := operatorClient(cfg).Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoController, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the control plane answered %s", resp.Status)
	}

	return nil
}

// AttachJob opens a terminal in a job's VM through the control plane running on this host, and
// answers the stream the guest's frames arrive on. ErrNoController says nothing answered; any
// other error is what it said.
func AttachJob(ctx context.Context, cfg *config.Config, leaseID string) (io.ReadWriteCloser, error) {
	if cfg.Server == nil {
		return nil, errors.New("this command runs on the control plane, and this config has no server section")
	}

	path := operatorSocketPath(cfg)

	// NO CLIENT TIMEOUT: it would wrap the body and cut the session. ctx bounds the wait for the
	// answer, and an upgraded connection is its caller's after that.
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer

			return d.DialContext(ctx, "unix", path)
		},
	}}

	openCtx, cancel := context.WithTimeout(ctx, operatorWait+5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(openCtx, http.MethodPost,
		"http://operator"+operatorAttachPath+"?lease="+url.QueryEscape(leaseID), http.NoBody)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", operatorAttachProtocol)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoController, err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()

		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10)) //nolint:errcheck // the status is the answer

		return nil, fmt.Errorf("the control plane answered %s: %s", resp.Status, strings.TrimSpace(string(text)))
	}

	stream, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()

		return nil, errors.New("the control plane's connection cannot be written to")
	}

	return stream, nil
}
