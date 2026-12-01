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
	"strconv"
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

// The SSH gateway (#744, ADR-038): the user who triggered a job on a tier that sets
// debug.ssh reaches its VM with a key listed on their GitHub account. internal/sshattach
// proves the key; this decides whose keys a lease admits, from the ledger and GitHub's
// record of the run, and reaches the guest through the node plane as the operator's
// attach does.
const (
	// sshHostKeyName is the host key made under identity_dir when the config names none.
	sshHostKeyName = "ssh_host_ed25519_key"
	// maxSSHHostKey bounds reading one.
	maxSSHHostKey = 64 << 10
	// attemptFor is how long what a run attempt says is kept: for the lease's life in
	// practice, since the attempt a job ran in never changes. admissionFor is how long an
	// account's keys and a user's permission are kept, a refusal included, and
	// couldNotTellFor how long an answer that could not tell is, which a moment may change;
	// an attempt that could not tell is kept for admissionFor instead, since a stranger can
	// ask for it and each ask may be several REST reads.
	// The ledger's own answers are read afresh every time and never kept: they cost nothing
	// billet spends elsewhere, and kept they would let names nobody holds push out the
	// answers that read GitHub.
	attemptFor      = time.Hour
	admissionFor    = time.Minute
	couldNotTellFor = 10 * time.Second
	// maxAdmissions bounds the keys pages and permissions kept. maxAttempts bounds the
	// attempts kept, of which there is one for each running lease named in the past hour,
	// and is far past the leases a deployment runs at once: an attempt pushed out while it
	// holds is read again, and a stranger naming more running leases than the bound in
	// turn would read every one of them each time round, an unbounded cost the attempt is
	// kept for the lease's life to prevent.
	maxAdmissions = 512
	maxAttempts   = 1 << 16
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
//
// WHAT A STRANGER CAN MAKE IT READ IS BOUNDED. Admit is asked before a client proves it holds
// any key, so a stranger who names a running lease from a public job's log can make it ask
// as often as they like: it reads the ledger, which costs nothing billet spends elsewhere,
// the run attempt once for the lease's life, since the attempt a job ran in never changes,
// and the account's keys page, which is GitHub's web host and draws nothing from the
// installation's budget. The permission, a REST read every minute, is Authorize's, which is
// asked only of a client that has proved it holds one of those keys.
type gatewayAuthority struct {
	// stop ends the reads in flight: they live as long as the gateway, never as one
	// caller does.
	stop    <-chan struct{}
	cfg     *config.Config
	jobs    gatewayLedger
	targets map[string]server.Target
	keys    accountKeys
	now     func() time.Time

	flight   singleflight.Group
	inflight sync.WaitGroup

	mu sync.Mutex
	// stopped says wait has begun, after which no read starts: one starting then would not
	// be joined.
	stopped  bool
	attempts map[string]kept[attemptAnswer]
	keysOf   map[string]kept[[]string]
	permits  map[string]kept[struct{}]
}

// kept is one answer a read gave and until when it holds.
type kept[T any] struct {
	value T
	err   error
	until time.Time
}

// attemptAnswer is what the run attempt a lease's job ran in says of it, and the App client
// of the target it was read through.
type attemptAnswer struct {
	owner, repository string
	actor             billetgithub.Actor
	records           attachRecords
}

func newGatewayAuthority(stop <-chan struct{}, cfg *config.Config, jobs gatewayLedger, targets []server.Target,
	keys accountKeys,
) *gatewayAuthority {
	byName := make(map[string]server.Target, len(targets))
	for i := range targets {
		byName[targets[i].Config.Name] = targets[i]
	}

	return &gatewayAuthority{stop: stop, cfg: cfg, jobs: jobs, targets: byName, keys: keys, now: time.Now,
		attempts: map[string]kept[attemptAnswer]{}, keysOf: map[string]kept[[]string]{},
		permits: map[string]kept[struct{}]{}}
}

// errGatewayStopped is the answer to a read asked for once the gateway has stopped.
var errGatewayStopped = errors.New("the SSH gateway has stopped")

// wait returns once every read in flight has, which a gateway that has stopped asks; no
// read starts after it is asked.
func (g *gatewayAuthority) wait() {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()

	g.inflight.Wait()
}

// begin counts a read in, false once the gateway has stopped.
func (g *gatewayAuthority) begin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.stopped {
		return false
	}

	g.inflight.Add(1)

	return true
}

// keptRead answers from m[key] while it holds, and otherwise from one read in flight per
// key, which looks again first, so two callers missing at once read once. What the read
// answers is kept for keepFor of it, and not kept when that is zero. The read runs under
// the gateway's bound, never one caller's: a caller that gives up must not fail the others
// waiting on it, and a gateway that stops ends it.
func keptRead[T any](ctx context.Context, g *gatewayAuthority, m map[string]kept[T], key string, bound int,
	keepFor func(error) time.Duration, read func(context.Context) (T, error),
) (T, error) {
	if k, ok := lookupKept(g, m, key); ok {
		return k.value, k.err
	}

	result := g.flight.DoChan(key, func() (any, error) {
		// COUNTED IN UNDER THE LOCK wait takes, since this runs on a goroutine of its own
		// that may first be scheduled after wait has begun.
		if !g.begin() {
			var zero T

			return zero, errGatewayStopped
		}
		defer g.inflight.Done()

		if k, ok := lookupKept(g, m, key); ok {
			return k.value, k.err
		}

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

		value, err := read(readCtx)
		if d := keepFor(err); d > 0 {
			keep(g, m, key, bound, kept[T]{value: value, err: err, until: g.now().Add(d)})
		}

		return value, err
	})

	var zero T

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case r := <-result:
		v, _ := r.Val.(T) //nolint:errcheck // the flight returns only T

		return v, r.Err
	}
}

// lookupKept is m[key] while it holds.
func lookupKept[T any](g *gatewayAuthority, m map[string]kept[T], key string) (kept[T], bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	k, ok := m[key]

	return k, ok && g.now().Before(k.until)
}

// keep holds an answer, dropping what has expired when m holds bound and then the one that
// would expire first.
func keep[T any](g *gatewayAuthority, m map[string]kept[T], key string, bound int, k kept[T]) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if _, present := m[key]; !present && len(m) >= bound {
		now := g.now()

		for id, a := range m {
			if !now.Before(a.until) {
				delete(m, id)
			}
		}

		if len(m) >= bound {
			oldest := ""
			for id, a := range m {
				if oldest == "" || a.until.Before(m[oldest].until) {
					oldest = id
				}
			}

			delete(m, oldest)
		}
	}

	m[key] = k
}

// keepFor is how long an answer is kept: a definite one for definite, could-not-tell for
// couldNotTell.
func keepFor(definite, couldNotTell time.Duration) func(error) time.Duration {
	return func(err error) time.Duration {
		if err != nil && !errors.Is(err, sshattach.ErrRefused) {
			return couldNotTell
		}

		return definite
	}
}

// refused is a definite no, in words for the gateway's log.
func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", sshattach.ErrRefused, fmt.Sprintf(format, args...))
}

// Admit answers whose keys may open a terminal in the lease's VM.
func (g *gatewayAuthority) Admit(ctx context.Context, leaseID string) (sshattach.Admission, error) {
	lease, attempt, err := g.attempt(ctx, leaseID)
	if err != nil {
		return sshattach.Admission{}, err
	}

	login := attempt.actor.Login

	keys, err := keptRead(ctx, g, g.keysOf, "keys/"+login, maxAdmissions, keepFor(admissionFor, couldNotTellFor),
		func(ctx context.Context) ([]string, error) {
			keys, err := g.keys.Keys(ctx, login)

			switch {
			case errors.Is(err, billetgithub.ErrNoSuchUser):
				return nil, refused("GitHub knows no account %s", login)
			case err != nil:
				return nil, fmt.Errorf("read %s's SSH keys: %w", login, err)
			case len(keys) == 0:
				return nil, refused("%s lists no SSH keys on GitHub", login)
			}

			return keys, nil
		})
	if err != nil {
		return sshattach.Admission{}, err
	}

	return sshattach.Admission{Login: login, UserID: attempt.actor.ID, Keys: keys, Node: lease.Node,
		Tier: lease.Tier}, nil
}

// Authorize answers whether the user a client has proved to be may attach now: the lease's
// triggering user still, with write access to the repository now.
func (g *gatewayAuthority) Authorize(ctx context.Context, leaseID string, admission sshattach.Admission) error {
	_, attempt, err := g.attempt(ctx, leaseID)
	if err != nil {
		return err
	}

	if attempt.actor.Login != admission.Login || attempt.actor.ID != admission.UserID {
		return refused("%s is not who triggered this job's run attempt", admission.Login)
	}

	owner, repository, login, records := attempt.owner, attempt.repository, attempt.actor.Login, attempt.records

	// WRITE ACCESS NOW, whatever started the run: pull_request_target, issue_comment and
	// workflow_run run the base repository's code for whoever triggered them, and an
	// outside contributor typing into a trusted tier's VM is what attach refuses.
	_, err = keptRead(ctx, g, g.permits, "permit/"+leaseID+"/"+login, maxAdmissions,
		keepFor(admissionFor, couldNotTellFor),
		func(ctx context.Context) (struct{}, error) {
			if server.InReserve(records, g.now()) {
				return struct{}{}, errReserve
			}

			permission, err := records.RepositoryPermission(ctx, owner, repository, login)
			if err != nil {
				return struct{}{}, fmt.Errorf("read %s's permission on %s/%s: %w", login, owner, repository, err)
			}

			if permission != billetgithub.PermissionAdmin && permission != billetgithub.PermissionWrite {
				return struct{}{}, refused("%s, who triggered this job's run attempt, has %s access to %s/%s, "+
					"not write", login, permission, owner, repository)
			}

			return struct{}{}, nil
		})

	return err
}

// errReserve says the installation's budget is down to what scheduling needs: a runner that
// cannot start costs more than a terminal a minute later.
var errReserve = errors.New("the target's GitHub budget is down to the reserve scheduling needs")

// attempt reads the lease from the ledger, afresh, and what the run attempt its job ran in
// says of it, kept for the lease's life once it is a definite answer.
func (g *gatewayAuthority) attempt(ctx context.Context, leaseID string) (*alloc.Lease, attemptAnswer, error) {
	lease, tier, err := attachableLease(ctx, g.cfg, g.jobs, leaseID)
	if err != nil {
		return nil, attemptAnswer{}, err
	}

	job, err := g.jobs.Job(ctx, leaseID)
	if err != nil {
		return nil, attemptAnswer{}, fmt.Errorf("read the job's record: %w", err)
	}

	// THE RUN OF THE JOB THAT STARTED on this runner, never the run whose assignment
	// bought the lease: a pooled runner may be given another run's job.
	runID := job.GitHubRunID
	if runID <= 0 {
		return nil, attemptAnswer{}, errors.New("no job has started on this runner yet")
	}

	owner, repository, ok := config.SplitRepository(job.Repo)
	if !ok {
		return nil, attemptAnswer{}, errors.New("the job's record names no repository")
	}

	records, err := g.records(tier)
	if err != nil {
		return nil, attemptAnswer{}, err
	}

	answer, err := keptRead(ctx, g, g.attempts, "attempt/"+leaseID, maxAttempts, keepFor(attemptFor, admissionFor),
		func(ctx context.Context) (attemptAnswer, error) {
			if server.InReserve(records, g.now()) {
				return attemptAnswer{}, errReserve
			}

			return readAttempt(ctx, records, job, owner, repository, runID, leaseID)
		})
	if err != nil {
		return nil, attemptAnswer{}, err
	}

	// THE CLIENT IS THIS CALL'S, not the kept answer's: a target's client can be rebuilt.
	answer.records = records

	return lease, answer, nil
}

// records is the App client of the target a tier belongs to.
func (g *gatewayAuthority) records(tier *config.Tier) (attachRecords, error) {
	target, ok := g.cfg.TierTarget(tier)
	if !ok {
		return nil, refused("tier %s names no target this control plane serves", tier.Label)
	}

	records, ok := g.targets[target.Name].Provisioner.(attachRecords)
	if !ok {
		return nil, fmt.Errorf("target %s cannot read GitHub's record of a run", target.Name)
	}

	return records, nil
}

// readAttempt reads the run attempt the job on this lease's runner ran in and refuses what
// it shows may never attach: another repository's run, a fork's, or an App's account's.
func readAttempt(ctx context.Context, records attachRecords, job alloc.JobRecord, owner, repository string,
	runID int64, leaseID string,
) (attemptAnswer, error) {
	attempt, err := runnerAttempt(ctx, records, job, owner, repository, runID, leaseID)
	if err != nil {
		return attemptAnswer{}, err
	}

	record, err := records.RunAttempt(ctx, owner, repository, runID, attempt)
	if err != nil {
		return attemptAnswer{}, fmt.Errorf("read the run attempt: %w", err)
	}

	if !strings.EqualFold(record.Repository, owner+"/"+repository) {
		return attemptAnswer{}, refused("GitHub records run %d as %s's, not %s/%s", runID, record.Repository, owner,
			repository)
	}

	// A FORK'S PULL REQUEST IS NEVER ADMITTED: its code and its author are outside work.
	if !strings.EqualFold(record.HeadRepository, record.Repository) {
		return attemptAnswer{}, refused("run %d is a fork's (%s)", runID, record.HeadRepository)
	}

	if record.TriggeringActor.Type != "User" {
		return attemptAnswer{}, refused("attempt %d of run %d was triggered by a %s account, not a person", attempt,
			runID, record.TriggeringActor.Type)
	}

	return attemptAnswer{owner: owner, repository: repository, actor: record.TriggeringActor}, nil
}

// runnerAttempt is the attempt of the run the job on this lease's runner ran in: the one the
// ledger recorded, or, while it has none, GitHub's record of the job itself, one read
// whatever the size of its run, which settles a job a re-run carried forward to the attempt
// it really ran in. A job whose record names another run or another runner is not this
// lease's.
func runnerAttempt(ctx context.Context, records attachRecords, job alloc.JobRecord, owner, repository string,
	runID int64, leaseID string,
) (int64, error) {
	if job.Job.RunAttempt > 0 {
		return job.Job.RunAttempt, nil
	}

	jobID, err := strconv.ParseInt(job.Job.JobID, 10, 64)
	if err != nil || jobID <= 0 {
		return 0, errors.New("the ledger records no GitHub job for this lease yet")
	}

	ran, err := records.WorkflowJob(ctx, owner, repository, jobID)

	switch {
	case err != nil:
		return 0, fmt.Errorf("read job %d: %w", jobID, err)
	case ran.RunID != runID:
		return 0, refused("GitHub records job %d in run %d, not run %d", jobID, ran.RunID, runID)
	case ran.RunnerName == "":
		return 0, fmt.Errorf("GitHub records no runner for job %d yet", jobID)
	case ran.RunnerName != provider.InstanceName(leaseID):
		return 0, refused("GitHub records job %d on another runner", jobID)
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
	// THE AUTHORITY LIVES AS LONG AS THIS SERVES, whatever ends it, and its reads in flight
	// are joined before this returns.
	ctx, cancel := context.WithCancel(ctx)
	authority := newGatewayAuthority(ctx.Done(), cfg, jobs, targets, billetgithub.NewUserKeys(""))

	defer func() {
		cancel()
		authority.wait()
	}()

	srv, err := sshattach.New(sshattach.Config{
		HostKey:     key,
		Authority:   authority,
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
