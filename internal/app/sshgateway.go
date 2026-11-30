package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/server"
	"github.com/junioryono/billet/internal/sshattach"
)

// The SSH gateway (#744, ADR-035): the user who triggered a job on a tier that sets
// debug.ssh reaches its VM with a key listed on their GitHub account. internal/sshattach
// proves the key; this decides whose keys a lease admits, from the ledger and GitHub's
// record of the run, and reaches the guest through the node plane as the operator's
// attach does.
const (
	// sshHostKeyName is the host key made under identity_dir when the config names none.
	sshHostKeyName = "ssh_host_ed25519_key"
	// maxSSHHostKey bounds reading one.
	maxSSHHostKey = 64 << 10
	// admissionFor is how long an answer that read GitHub is kept, a refusal included, so
	// a client retrying or a stranger naming a running lease costs a few reads a minute at
	// most; and couldNotTellFor how long one that could not tell is, which a moment may
	// change. An answer the ledger alone gave is not kept: it cost no read of GitHub, and
	// kept it would let names nobody holds push out the answers that did.
	admissionFor    = time.Minute
	couldNotTellFor = 10 * time.Second
	// maxAdmissions bounds the answers kept.
	maxAdmissions = 512
	// admitWait bounds one admission's reads, whoever is waiting on it.
	admitWait = 20 * time.Second
)

// gatewayLedger is what the gateway reads of the ledger.
type gatewayLedger interface {
	Lease(ctx context.Context, leaseID string) (*alloc.Lease, error)
	Job(ctx context.Context, leaseID string) (alloc.JobRecord, error)
}

// attachRecords is what the gateway reads of GitHub through a tier's target's App client.
type attachRecords interface {
	billetgithub.AttachRecords
	server.QueueTimes
	server.RESTHeadroom
}

var _ attachRecords = Provisioner{}

// accountKeys reads the SSH keys a GitHub account lists.
type accountKeys interface {
	Keys(ctx context.Context, login string) ([]string, error)
}

// gatewayAuthority decides who may open a terminal in a lease's VM: the GitHub user who
// triggered the run attempt the job ran in, with write access to its repository now, on a
// trusted tier that sets debug.ssh. EVERY STEP THAT CANNOT TELL REFUSES.
type gatewayAuthority struct {
	// stop ends the reads in flight: they live as long as the gateway, never as one
	// caller does.
	stop    <-chan struct{}
	cfg     *config.Config
	jobs    gatewayLedger
	targets map[string]server.Target
	keys    accountKeys
	now     func() time.Time

	flight singleflight.Group

	mu      sync.Mutex
	answers map[string]admissionAnswer
}

// admissionAnswer is one kept answer and until when it holds.
type admissionAnswer struct {
	admission sshattach.Admission
	err       error
	until     time.Time
}

func newGatewayAuthority(stop <-chan struct{}, cfg *config.Config, jobs gatewayLedger, targets []server.Target,
	keys accountKeys,
) *gatewayAuthority {
	byName := make(map[string]server.Target, len(targets))
	for _, t := range targets {
		byName[t.Config.Name] = t
	}

	return &gatewayAuthority{stop: stop, cfg: cfg, jobs: jobs, targets: byName, keys: keys, now: time.Now,
		answers: map[string]admissionAnswer{}}
}

// Admit answers whose keys may open a terminal in the lease's VM, from a kept answer while
// it holds, and otherwise from one read in flight per lease.
func (g *gatewayAuthority) Admit(ctx context.Context, leaseID string) (sshattach.Admission, error) {
	g.mu.Lock()
	kept, ok := g.answers[leaseID]
	g.mu.Unlock()

	if ok && g.now().Before(kept.until) {
		return kept.admission, kept.err
	}

	result := g.flight.DoChan(leaseID, func() (any, error) {
		// THE GATEWAY'S BOUND, NOT THE FIRST CALLER'S: a caller that gives up must not
		// fail every other caller waiting on the same read, and a gateway that stops ends
		// the read.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), admitWait)
		defer cancel()

		stopped := make(chan struct{})
		defer close(stopped)

		go func() {
			select {
			case <-g.stop:
				cancel()
			case <-stopped:
			}
		}()

		admission, readGitHub, err := g.admit(readCtx, leaseID)
		if readGitHub {
			g.keep(leaseID, admission, err)
		}

		return admission, err
	})

	select {
	case <-ctx.Done():
		return sshattach.Admission{}, ctx.Err()
	case r := <-result:
		admission, _ := r.Val.(sshattach.Admission) //nolint:errcheck // the flight returns only this type

		return admission, r.Err
	}
}

// keep holds an answer, a refusal for as long as an admission and could-not-tell briefly,
// dropping the oldest when full.
func (g *gatewayAuthority) keep(leaseID string, admission sshattach.Admission, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	until := now.Add(admissionFor)

	if err != nil && !errors.Is(err, sshattach.ErrRefused) {
		until = now.Add(couldNotTellFor)
	}

	if _, present := g.answers[leaseID]; !present && len(g.answers) >= maxAdmissions {
		for id, a := range g.answers {
			if !now.Before(a.until) {
				delete(g.answers, id)
			}
		}

		if len(g.answers) >= maxAdmissions {
			oldest := ""
			for id, a := range g.answers {
				if oldest == "" || a.until.Before(g.answers[oldest].until) {
					oldest = id
				}
			}

			delete(g.answers, oldest)
		}
	}

	g.answers[leaseID] = admissionAnswer{admission: admission, err: err, until: until}
}

// refused is a definite no, in words for the gateway's log.
func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", sshattach.ErrRefused, fmt.Sprintf(format, args...))
}

// admit is the chain, read afresh. readGitHub says whether the answer got as far as
// GitHub, which is what makes it worth keeping.
func (g *gatewayAuthority) admit(ctx context.Context, leaseID string) (sshattach.Admission, bool, error) {
	lease, tier, err := attachableLease(ctx, g.cfg, g.jobs, leaseID)
	if err != nil {
		return sshattach.Admission{}, false, err
	}

	job, err := g.jobs.Job(ctx, leaseID)
	if err != nil {
		return sshattach.Admission{}, false, fmt.Errorf("read the job's record: %w", err)
	}

	// THE RUN OF THE JOB THAT STARTED on this runner, never the run whose assignment
	// bought the lease: a pooled runner may be given another run's job.
	runID := job.GitHubRunID
	if runID <= 0 {
		return sshattach.Admission{}, false, errors.New("no job has started on this runner yet")
	}

	owner, repository, ok := config.SplitRepository(job.Repo)
	if !ok {
		return sshattach.Admission{}, false, errors.New("the job's record names no repository")
	}

	target, ok := g.cfg.TierTarget(tier)
	if !ok {
		return sshattach.Admission{}, false, refused("tier %s names no target this control plane serves", tier.Label)
	}

	records, ok := g.targets[target.Name].Provisioner.(attachRecords)
	if !ok {
		return sshattach.Admission{}, false, fmt.Errorf("target %s cannot read GitHub's record of a run", target.Name)
	}

	// THE INSTALLATION'S RESERVE IS SCHEDULING'S: a runner that cannot start costs more
	// than a terminal a minute later.
	if server.InReserve(records, g.now()) {
		return sshattach.Admission{}, false, errors.New("the target's GitHub budget is down to the reserve scheduling needs")
	}

	attempt, err := runnerAttempt(ctx, records, job, owner, repository, runID, leaseID)
	if err != nil {
		return sshattach.Admission{}, true, err
	}

	record, err := records.RunAttempt(ctx, owner, repository, runID, attempt)
	if err != nil {
		return sshattach.Admission{}, true, fmt.Errorf("read the run attempt: %w", err)
	}

	if !strings.EqualFold(record.Repository, owner+"/"+repository) {
		return sshattach.Admission{}, true, refused("GitHub records run %d as %s's, not %s/%s", runID, record.Repository,
			owner, repository)
	}

	// A FORK'S PULL REQUEST IS NEVER ADMITTED: its code and its author are outside work.
	if !strings.EqualFold(record.HeadRepository, record.Repository) {
		return sshattach.Admission{}, true, refused("run %d is a fork's (%s)", runID, record.HeadRepository)
	}

	actor := record.TriggeringActor
	if actor.Type != "User" {
		return sshattach.Admission{}, true, refused("attempt %d of run %d was triggered by a %s account, not a person",
			attempt, runID, actor.Type)
	}

	// WRITE ACCESS NOW, whatever started the run: pull_request_target, issue_comment and
	// workflow_run run the base repository's code for whoever triggered them, and an
	// outside contributor typing into a trusted tier's VM is what attach refuses.
	permission, err := records.RepositoryPermission(ctx, owner, repository, actor.Login)
	if err != nil {
		return sshattach.Admission{}, true, fmt.Errorf("read %s's permission on %s/%s: %w", actor.Login, owner, repository,
			err)
	}

	if permission != billetgithub.PermissionAdmin && permission != billetgithub.PermissionWrite {
		return sshattach.Admission{}, true, refused("%s, who triggered attempt %d of run %d, has %s access to %s/%s, "+
			"not write", actor.Login, attempt, runID, permission, owner, repository)
	}

	keys, err := g.keys.Keys(ctx, actor.Login)

	switch {
	case errors.Is(err, billetgithub.ErrNoSuchUser):
		return sshattach.Admission{}, true, refused("GitHub knows no account %s", actor.Login)
	case err != nil:
		return sshattach.Admission{}, true, fmt.Errorf("read %s's SSH keys: %w", actor.Login, err)
	case len(keys) == 0:
		return sshattach.Admission{}, true, refused("%s lists no SSH keys on GitHub", actor.Login)
	}

	return sshattach.Admission{Login: actor.Login, UserID: actor.ID, Keys: keys, Node: lease.Node,
		Tier: lease.Tier}, true, nil
}

// runnerAttempt is the attempt of the run the job on this lease's runner ran in: the one the
// ledger recorded, or, while it has none, GitHub's list of the run's jobs by the runner's
// name, which settles a job a re-run carried forward to the attempt it really ran in.
func runnerAttempt(ctx context.Context, records attachRecords, job alloc.JobRecord, owner, repository string,
	runID int64, leaseID string,
) (int64, error) {
	if job.Job.RunAttempt > 0 {
		return job.Job.RunAttempt, nil
	}

	jobs, err := records.RunJobs(ctx, owner, repository, runID)
	if err != nil {
		return 0, fmt.Errorf("read run %d's jobs: %w", runID, err)
	}

	ran, ok := jobs[provider.InstanceName(leaseID)]
	if !ok || ran.RunAttempt <= 0 {
		return 0, fmt.Errorf("run %d's jobs do not say which attempt ran on this runner", runID)
	}

	return ran.RunAttempt, nil
}

// attachableLease reads a lease and its tier, refusing one whose tier does not let its
// triggering user in or whose VM certainly is not there.
func attachableLease(ctx context.Context, cfg *config.Config, jobs gatewayLedger, leaseID string,
) (*alloc.Lease, *config.Tier, error) {
	lease, err := jobs.Lease(ctx, leaseID)

	switch {
	// A LEASE THAT HAS ENDED READS AS NOT FOUND, so this is what a finished job gets too.
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, nil, refused("no job with this lease is running")
	case err != nil:
		return nil, nil, fmt.Errorf("read the lease: %w", err)
	}

	tier, known := cfg.TierByLabel(lease.Tier)
	if !known || !tier.SSHAttachable() {
		return nil, nil, refused("tier %s does not set debug.ssh", lease.Tier)
	}

	if lease.Node == "" || !mayHoldVM(lease.Phase) {
		return nil, nil, refused("the job's VM is not running: its lease is %s", lease.Phase)
	}

	return lease, tier, nil
}

// gatewayTerminals opens the stream to a lease's guest through the node holding it, read
// again at the moment of opening.
type gatewayTerminals struct {
	cfg   *config.Config
	jobs  gatewayLedger
	plane *nodeplane.Plane
}

// Open reaches the lease's guest terminal server.
func (t gatewayTerminals) Open(ctx context.Context, leaseID string) (io.ReadWriteCloser, error) {
	lease, _, err := attachableLease(ctx, t.cfg, t.jobs, leaseID)
	if err != nil {
		return nil, err
	}

	return t.plane.OpenGuestStream(ctx, lease.Node, leaseID)
}

// loadSSHHostKey reads the gateway's host key: the file the config names, or the one made
// once under identity_dir, made now if there is none. A KEY OTHERS CAN READ IS REFUSED: a
// host key anybody on the host can read is one anybody can impersonate the gateway with.
func loadSSHHostKey(ctx context.Context, cfg *config.Config, access IdentityAccess) (sshattach.HostKey, error) {
	named := cfg.Server.SSHGateway.HostKey

	path := named
	if path == "" {
		path = filepath.Join(cfg.Server.IdentityDir, sshHostKeyName)
	}

	raw, err := readSSHHostKey(path)
	if errors.Is(err, fs.ErrNotExist) && named == "" {
		raw, err = makeSSHHostKey(ctx, cfg.Server.IdentityDir, access)
	}

	if err != nil {
		return sshattach.HostKey{}, err
	}

	key, err := sshattach.ParseHostKey(raw)
	if err != nil {
		return sshattach.HostKey{}, fmt.Errorf("%s: %w", path, err)
	}

	return key, nil
}

func readSSHHostKey(path string) ([]byte, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, fmt.Errorf("the SSH gateway's host key: %w", err)
	}
	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("the SSH gateway's host key %s is readable by others (%o); make it 0600", path,
			info.Mode().Perm())
	}

	return regularfile.ReadAllLimited(f, path, maxSSHHostKey)
}

// makeSSHHostKey makes the host key under the identity directory's exclusion, written once
// and never replaced: a second controller racing for it reads the one that landed.
func makeSSHHostKey(ctx context.Context, dir string, access IdentityAccess) ([]byte, error) {
	release, err := access(ctx, dir)
	if err != nil {
		return nil, err
	}

	raw, err := sshattach.NewHostKeyPEM()
	if err == nil {
		_, err = durablefile.Installer{}.InstallNew(dir, sshHostKeyName, 0o600, func(w io.Writer) error {
			_, werr := w.Write(raw)

			return werr
		})
	}

	if rerr := release(); rerr != nil {
		slog.Default().Warn("could not release the identity directory after making the SSH host key", "error", rerr)
	}

	if errors.Is(err, fs.ErrExist) {
		return readSSHHostKey(filepath.Join(dir, sshHostKeyName))
	}

	if err != nil {
		return nil, fmt.Errorf("make the SSH gateway's host key: %w", err)
	}

	slog.Default().Info("made the SSH gateway's host key", "path", filepath.Join(dir, sshHostKeyName))

	return raw, nil
}

// sshGateway is a gateway ready to serve: its listener bound and its host key read.
type sshGateway struct {
	listener net.Listener
	attach   nodeapi.SSHAttachSpec
}

// openSSHGateway reads the host key and binds the listener, so a gateway that cannot serve
// says so before the controller schedules anything. It returns nil when the config names
// no gateway.
func openSSHGateway(ctx context.Context, cfg *config.Config, access IdentityAccess) (*sshGateway, sshattach.HostKey,
	error,
) {
	if !cfg.SSHGatewayServed() {
		return nil, sshattach.HostKey{}, nil
	}

	key, err := loadSSHHostKey(ctx, cfg, access)
	if err != nil {
		return nil, sshattach.HostKey{}, err
	}

	var listen net.ListenConfig

	ln, err := listen.Listen(ctx, "tcp", cfg.Server.SSHGateway.Listen)
	if err != nil {
		return nil, sshattach.HostKey{}, fmt.Errorf("the SSH gateway cannot listen on %s: %w",
			cfg.Server.SSHGateway.Listen, err)
	}

	host, port := cfg.Server.SSHGateway.Dialed()

	return &sshGateway{listener: ln, attach: nodeapi.SSHAttachSpec{Host: host, Port: port,
		HostKey: key.Fingerprint()}}, key, nil
}

// serve runs the gateway until ctx ends.
func (g *sshGateway) serve(ctx context.Context, cfg *config.Config, key sshattach.HostKey, jobs gatewayLedger,
	targets []server.Target, plane *nodeplane.Plane, book *attachSessions,
) error {
	srv, err := sshattach.New(sshattach.Config{
		HostKey:     key,
		Authority:   newGatewayAuthority(ctx.Done(), cfg, jobs, targets, billetgithub.NewUserKeys("")),
		Terminals:   gatewayTerminals{cfg: cfg, jobs: jobs, plane: plane},
		Sessions:    book,
		Log:         slog.Default(),
		MaxSessions: cfg.Server.SSHGateway.Sessions(),
	})
	if err != nil {
		_ = g.listener.Close()

		return err
	}

	slog.Default().Info("serving the SSH gateway", "listen", g.listener.Addr().String(),
		"address", cfg.Server.SSHGateway.Address, "host_key", key.Fingerprint())

	return srv.Serve(ctx, g.listener)
}
