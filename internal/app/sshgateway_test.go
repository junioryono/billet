package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/server"
	"github.com/junioryono/billet/internal/sshattach"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// fakeRecords is a target's App client as the gateway reads it: one workflow job, one
// attempt's record, one permission, and the budget GitHub last stated.
type fakeRecords struct {
	server.Provisioner

	mu         sync.Mutex
	attempt    billetgithub.RunAttemptRecord
	attemptErr error
	job        billetgithub.WorkflowJobRecord
	jobErr     error
	permission string
	permErr    error
	remaining  int64
	reads      []string
	// blocked, when set, is told when the attempt's read begins, which then waits for its
	// context to end.
	blocked chan struct{}
}

func (f *fakeRecords) read(what string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reads = append(f.reads, what)
}

func (f *fakeRecords) readsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.reads...)
}

func (f *fakeRecords) RunAttempt(ctx context.Context, owner, repository string, runID, attempt int64,
) (billetgithub.RunAttemptRecord, error) {
	f.read("attempt " + owner + "/" + repository)

	if f.blocked != nil {
		close(f.blocked)
		<-ctx.Done()

		return billetgithub.RunAttemptRecord{}, ctx.Err()
	}

	if f.attemptErr != nil {
		return billetgithub.RunAttemptRecord{}, f.attemptErr
	}

	if runID != f.attempt.RunID || attempt != f.attempt.Attempt {
		return billetgithub.RunAttemptRecord{}, errors.New("no such attempt")
	}

	return f.attempt, nil
}

func (f *fakeRecords) RepositoryPermission(_ context.Context, _, _, login string) (string, error) {
	f.read("permission " + login)

	return f.permission, f.permErr
}

func (f *fakeRecords) WorkflowJob(_ context.Context, _, _ string, jobID int64,
) (billetgithub.WorkflowJobRecord, error) {
	f.read("job")

	if f.jobErr != nil {
		return billetgithub.WorkflowJobRecord{}, f.jobErr
	}

	if jobID != f.job.ID {
		return billetgithub.WorkflowJobRecord{}, errors.New("no such job")
	}

	return f.job, nil
}

func (f *fakeRecords) RESTHeadroom() (int64, int64, time.Time, bool) {
	return f.remaining, 5000, time.Now().Add(time.Hour), true
}

// fakeKeys is an account's page of keys, counting its reads.
type fakeKeys struct {
	keys  []string
	err   error
	reads atomic.Int32
}

func (f *fakeKeys) Keys(context.Context, string) ([]string, error) {
	f.reads.Add(1)

	return f.keys, f.err
}

// gatewayCase is a lease running on an SSH tier, the GitHub records of its job, and the
// gateway authority over them.
type gatewayCase struct {
	ctx     context.Context
	a       *alloc.Allocator
	lease   string
	cfg     *config.Config
	records *fakeRecords
	keys    *fakeKeys
}

func newGatewayCase(t *testing.T, attempt int64) *gatewayCase {
	t.Helper()

	return newGatewayCaseWithJob(t, attempt, "41")
}

// newGatewayCaseWithJob is newGatewayCase whose ledger records jobID as the lease's GitHub
// job.
func newGatewayCaseWithJob(t *testing.T, attempt int64, jobID string) *gatewayCase {
	t.Helper()

	a, leaseID := jobOn(t)

	lease, err := a.Lease(t.Context(), leaseID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Advance(t.Context(), leaseID, lease.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordJobIdentity(t.Context(), leaseID, alloc.HistoryJob{JobID: jobID, Owner: "acme",
		Repository: "api", RunID: 31, RunAttempt: attempt}); err != nil {
		t.Fatal(err)
	}

	return &gatewayCase{
		ctx: t.Context(), a: a, lease: leaseID,
		cfg: &config.Config{Targets: []config.GitHubConfig{{Name: "main", Org: "acme"}},
			Tiers: []config.Tier{{Label: "t", Debug: &config.TierDebug{Attach: true, SSH: true}}}},
		records: &fakeRecords{
			attempt: billetgithub.RunAttemptRecord{RunID: 31, Attempt: 2, Event: "push", Repository: "acme/api",
				HeadRepository: "acme/api", TriggeringActor: billetgithub.Actor{Login: "mona", ID: 9, Type: "User"}},
			job:        billetgithub.WorkflowJobRecord{ID: 41, RunID: 31, RunAttempt: 2, RunnerName: "billet-" + leaseID},
			permission: billetgithub.PermissionWrite,
			remaining:  4000,
		},
		keys: &fakeKeys{keys: []string{"ssh-ed25519 AAAAmona"}},
	}
}

// attach asks what a connection's handshake asks: Admit, then, as for a client that proved
// a listed key, Authorize.
func attach(ctx context.Context, g *gatewayAuthority, lease string) (sshattach.Admission, error) {
	admission, err := g.Admit(ctx, lease)
	if err != nil {
		return admission, err
	}

	return admission, g.Authorize(ctx, lease, admission)
}

func (c *gatewayCase) authority() *gatewayAuthority {
	return newGatewayAuthority(c.ctx.Done(), c.cfg, c.a, []server.Target{{Config: config.GitHubTarget{Name: "main"},
		Provisioner: c.records}}, c.keys)
}

// THE ATTEMPT'S TRIGGERING USER IS ADMITTED WITH THEIR KEYS: the job's run from the ledger,
// the attempt from the ledger where the queue-time sweep recorded it and from GitHub's record
// of the job where it has not.
func TestTheTriggeringUserIsAdmittedWithTheirKeys(t *testing.T) {
	t.Parallel()

	for _, recorded := range []int64{2, 0} {
		c := newGatewayCase(t, recorded)

		got, err := attach(t.Context(), c.authority(), c.lease)
		if err != nil {
			t.Fatalf("attempt recorded %d: %v", recorded, err)
		}

		if got.Login != "mona" || got.UserID != 9 || len(got.Keys) != 1 || got.Node != "n1" || got.Tier != "t" {
			t.Errorf("attempt recorded %d: admitted %+v", recorded, got)
		}

		read := slices.Contains(c.records.readsSoFar(), "job")
		if read != (recorded == 0) {
			t.Errorf("attempt recorded %d: the job was read %t", recorded, read)
		}
	}
}

// WHICH ATTEMPT A JOB RAN IN IS GITHUB'S RECORD OF THE JOB, one read whatever the size of
// its run, and only of a job its record puts in the lease's run on the lease's runner.
func TestWhichAttemptAJobRanInIsGitHubsRecordOfTheJob(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		jobID   string
		change  func(c *gatewayCase)
		refused bool
		says    string
	}{
		"another run's job": {"41", func(c *gatewayCase) { c.records.job.RunID = 32 }, true, "run 32"},
		"another runner's job": {"41", func(c *gatewayCase) {
			c.records.job.RunnerName = "billet-ffffffffffffffffffffffffffffffff"
		}, true, "another runner"},
		"a job with no runner yet": {"41", func(c *gatewayCase) { c.records.job.RunnerName = "" }, false, "no runner"},
		"the job unread":           {"41", func(c *gatewayCase) { c.records.jobErr = errors.New("502") }, false, "read job 41"},
		"no job recorded":          {"", func(*gatewayCase) {}, false, "no job has started"},
		"a job id that is not one": {"j1", func(*gatewayCase) {}, false, "no GitHub job"},
	} {
		c := newGatewayCaseWithJob(t, 0, tc.jobID)
		tc.change(c)

		_, err := c.authority().Admit(t.Context(), c.lease)
		if err == nil {
			t.Errorf("%s: admitted", name)

			continue
		}

		if errors.Is(err, sshattach.ErrRefused) != tc.refused || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want refused %t saying %q", name, err, tc.refused, tc.says)
		}

		if slices.Contains(c.records.readsSoFar(), "attempt acme/api") {
			t.Errorf("%s: the attempt was read for a job that is not the lease's", name)
		}
	}
}

// EVERY WAY THE CHAIN SAYS NO IS A REFUSAL, and every way it cannot tell is not one, though
// both turn the connection away: a log that read could-not-tell as no would send an
// operator looking at the wrong thing.
func TestEveryStepOfTheChainRefusesOrCannotTell(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change  func(c *gatewayCase)
		refused bool
		says    string
	}{
		"a tier that does not set debug.ssh": {func(c *gatewayCase) {
			c.cfg.Tiers[0].Debug.SSH = false
		}, true, "debug.ssh"},
		"a tier this config has not": {func(c *gatewayCase) { c.cfg.Tiers[0].Label = "other" }, true, "debug.ssh"},
		"a fork's pull request": {func(c *gatewayCase) {
			c.records.attempt.HeadRepository = "outsider/api"
		}, true, "a fork's"},
		"a bot's attempt": {func(c *gatewayCase) { c.records.attempt.TriggeringActor.Type = "Bot" }, true, "Bot"},
		"another repository's run": {func(c *gatewayCase) {
			c.records.attempt.Repository, c.records.attempt.HeadRepository = "acme/web", "acme/web"
		}, true, "acme/web"},
		"read access":                    {func(c *gatewayCase) { c.records.permission = "read" }, true, "not write"},
		"no access":                      {func(c *gatewayCase) { c.records.permission = "none" }, true, "not write"},
		"no keys":                        {func(c *gatewayCase) { c.keys.keys = nil }, true, "no SSH keys"},
		"no such account":                {func(c *gatewayCase) { c.keys.err = billetgithub.ErrNoSuchUser }, true, "no account"},
		"the permission unread":          {func(c *gatewayCase) { c.records.permErr = errors.New("502") }, false, "permission"},
		"the attempt unread":             {func(c *gatewayCase) { c.records.attemptErr = errors.New("502") }, false, "attempt"},
		"the keys unread":                {func(c *gatewayCase) { c.keys.err = errors.New("timeout") }, false, "SSH keys"},
		"the budget down to its reserve": {func(c *gatewayCase) { c.records.remaining = 100 }, false, "reserve"},
	} {
		c := newGatewayCase(t, 2)
		tc.change(c)

		_, err := attach(t.Context(), c.authority(), c.lease)
		if err == nil {
			t.Errorf("%s: admitted", name)

			continue
		}

		if errors.Is(err, sshattach.ErrRefused) != tc.refused || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want refused %t saying %q", name, err, tc.refused, tc.says)
		}
	}
}

// THE RESERVE IS SCHEDULING'S: a gateway whose installation is down to it reads nothing of
// GitHub at all.
func TestTheReserveReadsNothing(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 0)
	c.records.remaining = 100

	if _, err := attach(t.Context(), c.authority(), c.lease); err == nil {
		t.Fatal("admitted on a budget down to its reserve")
	}

	if reads := c.records.readsSoFar(); len(reads) != 0 {
		t.Errorf("read %v on a budget down to its reserve", reads)
	}
}

// A LEASE WHOSE VM IS NOT THERE, OR WHOSE JOB HAS NOT STARTED, IS ASKED NOTHING OF GITHUB.
func TestALeaseWithNothingToReachAsksGitHubNothing(t *testing.T) {
	t.Parallel()

	gone := newGatewayCase(t, 2)

	_, err := gone.authority().Admit(t.Context(), "0123456789abcdef0123456789abcdef")
	if !errors.Is(err, sshattach.ErrRefused) {
		t.Errorf("a lease the ledger does not hold: %v", err)
	}

	unstarted := newGatewayCase(t, 2)

	lease, err := unstarted.a.Lease(t.Context(), unstarted.lease)
	if err != nil {
		t.Fatal(err)
	}

	if err := unstarted.a.Advance(t.Context(), unstarted.lease, lease.Epoch, alloc.PhaseTeardown); err != nil {
		t.Fatal(err)
	}

	if _, err := unstarted.authority().Admit(t.Context(), unstarted.lease); !errors.Is(err, sshattach.ErrRefused) ||
		!strings.Contains(err.Error(), "not running") {
		t.Errorf("a VM being torn down: %v", err)
	}

	for _, c := range []*gatewayCase{gone, unstarted} {
		if reads := c.records.readsSoFar(); len(reads) != 0 {
			t.Errorf("GitHub was read %v for a lease with nothing to reach", reads)
		}
	}
}

// EACH ANSWER IS KEPT FOR ITS TIME: what the run attempt says for an hour, since it never
// changes, the account's keys and the user's permission for a minute, and an answer that
// could not tell for seconds.
func TestEachAnswerIsKeptForItsTime(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	now := time.Now()
	g := c.authority()
	g.now = func() time.Time { return now }

	count := func(what string) int {
		n := 0
		for _, r := range c.records.readsSoFar() {
			if strings.HasPrefix(r, what) {
				n++
			}
		}

		return n
	}

	for range 3 {
		if _, err := attach(t.Context(), g, c.lease); err != nil {
			t.Fatal(err)
		}
	}

	if count("attempt") != 1 || count("permission") != 1 || c.keys.reads.Load() != 1 {
		t.Fatalf("three attaches within a minute read the attempt %d, the permission %d and the keys %d times, "+
			"want once each", count("attempt"), count("permission"), c.keys.reads.Load())
	}

	now = now.Add(admissionFor + time.Second)

	if _, err := attach(t.Context(), g, c.lease); err != nil {
		t.Fatal(err)
	}

	if count("attempt") != 1 || count("permission") != 2 || c.keys.reads.Load() != 2 {
		t.Errorf("past a minute: the attempt %d, the permission %d and the keys %d times, want 1, 2 and 2",
			count("attempt"), count("permission"), c.keys.reads.Load())
	}

	now = now.Add(attemptFor)

	if _, err := attach(t.Context(), g, c.lease); err != nil {
		t.Fatal(err)
	}

	if count("attempt") != 2 {
		t.Errorf("past an hour the attempt was read %d times in all, want 2", count("attempt"))
	}

	c.records.permErr = errors.New("502")
	now = now.Add(admissionFor + time.Second)

	if _, err := attach(t.Context(), g, c.lease); err == nil || errors.Is(err, sshattach.ErrRefused) {
		t.Fatalf("an unread permission answered %v, want could-not-tell", err)
	}

	c.records.permErr = nil
	now = now.Add(couldNotTellFor + time.Second)

	if _, err := attach(t.Context(), g, c.lease); err != nil {
		t.Errorf("a could-not-tell outlived its seconds: %v", err)
	}
}

// A STRANGER CANNOT MAKE THE GATEWAY READ A PERMISSION. Admit is what a stranger who names a
// running lease reaches, offering keys they do not hold: it reads the run attempt once for
// the lease's life and the keys page, which costs the installation nothing, and never the
// permission, which is a read of the installation's budget every minute.
func TestAStrangerCannotMakeTheGatewayReadAPermission(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	now := time.Now()
	g := c.authority()
	g.now = func() time.Time { return now }

	for range 50 {
		if _, err := g.Admit(t.Context(), c.lease); err != nil {
			t.Fatal(err)
		}

		now = now.Add(admissionFor + time.Second)
	}

	reads := c.records.readsSoFar()
	if len(reads) != 1 || !strings.HasPrefix(reads[0], "attempt") {
		t.Errorf("fifty admissions over fifty minutes read %v of the installation, want the one attempt", reads)
	}
}

// NAMES NOBODY HOLDS DO NOT PUSH OUT A RUNNING LEASE'S ANSWER: a stranger naming hundreds
// of made-up leases costs the ledger a read each and keeps nothing, so the real lease's
// answer stays kept and naming it again reads nothing more of GitHub.
func TestMadeUpLeasesDoNotPushOutARealOnesAnswer(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	g := c.authority()

	if _, err := g.Admit(t.Context(), c.lease); err != nil {
		t.Fatal(err)
	}

	reads := len(c.records.readsSoFar())

	for i := range maxAdmissions + 100 {
		made := fmt.Sprintf("%032x", i+1)
		if _, err := g.Admit(t.Context(), made); !errors.Is(err, sshattach.ErrRefused) {
			t.Fatalf("a made-up lease answered %v", err)
		}
	}

	if _, err := g.Admit(t.Context(), c.lease); err != nil {
		t.Fatal(err)
	}

	if got := len(c.records.readsSoFar()); got != reads {
		t.Errorf("naming the real lease again after %d made-up ones read GitHub %d more times", maxAdmissions+100,
			got-reads)
	}

	g.mu.Lock()
	kept := len(g.attempts)
	g.mu.Unlock()

	if kept != 1 {
		t.Errorf("%d attempts are kept, want the real lease's", kept)
	}
}

// liveLeases is a ledger in which every lease named is running, on an SSH tier, with the
// same job: what a deployment running many jobs of one run looks like to the gateway.
type liveLeases struct{}

func (liveLeases) Lease(_ context.Context, leaseID string) (*alloc.Lease, error) {
	return &alloc.Lease{ID: leaseID, Tier: "t", Node: "n1", Phase: alloc.PhaseLaunching}, nil
}

func (liveLeases) Job(_ context.Context, leaseID string) (alloc.JobRecord, error) {
	return alloc.JobRecord{LeaseID: leaseID, Repo: "acme/api", GitHubRunID: 31,
		Job: alloc.HistoryJob{JobID: "41", RunID: 31, RunAttempt: 2}}, nil
}

// NAMING MORE RUNNING LEASES THAN A SMALL CACHE HOLDS COSTS ONE READ EACH, however often
// they are named in turn: an attempt is kept for its lease's life so that what a stranger
// can make the gateway read is bounded, and one pushed out while it holds would be read
// again every time round.
func TestRunningLeasesNamedInTurnAreReadOnceEach(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	g := newGatewayAuthority(c.ctx.Done(), c.cfg, liveLeases{}, []server.Target{{
		Config: config.GitHubTarget{Name: "main"}, Provisioner: c.records}}, c.keys)

	leases := maxAdmissions + 8

	for range 2 {
		for i := range leases {
			if _, err := g.Admit(t.Context(), fmt.Sprintf("%032x", i+1)); err != nil {
				t.Fatal(err)
			}
		}
	}

	attempts := 0

	for _, r := range c.records.readsSoFar() {
		if strings.HasPrefix(r, "attempt") {
			attempts++
		}
	}

	if attempts != leases {
		t.Errorf("%d running leases named twice each read %d attempts, want one each", leases, attempts)
	}
}

// A READ IN FLIGHT ENDS WITH THE GATEWAY, not with the caller that started it and not only
// at its own bound: a gateway that stops does not leave reads of the ledger and GitHub
// running behind it.
func TestAReadInFlightEndsWithTheGateway(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	c.records.blocked = make(chan struct{})

	stop := make(chan struct{})
	g := newGatewayAuthority(stop, c.cfg, c.a, []server.Target{{Config: config.GitHubTarget{Name: "main"},
		Provisioner: c.records}}, c.keys)

	answered := make(chan error, 1)

	go func() {
		_, err := g.Admit(t.Context(), c.lease)
		answered <- err
	}()

	<-c.records.blocked
	close(stop)

	select {
	case err := <-answered:
		if err == nil || errors.Is(err, sshattach.ErrRefused) {
			t.Errorf("a read the gateway's stop ended answered %v, want could-not-tell", err)
		}
	case <-time.After(admitWait / 2):
		t.Fatal("a read in flight outlived the gateway's stop")
	}

	joined := make(chan struct{})

	go func() {
		g.wait()
		close(joined)
	}()

	select {
	case <-joined:
	case <-time.After(admitWait / 2):
		t.Fatal("the gateway's wait outlived its last read")
	}

	// NO READ STARTS ONCE THE WAIT HAS BEGUN: it would not be joined. What the ended read
	// answered is kept, so the clock moves past it.
	g.now = func() time.Time { return time.Now().Add(2 * attemptFor) }
	reads := len(c.records.readsSoFar())

	if _, err := g.Admit(t.Context(), c.lease); !errors.Is(err, errGatewayStopped) {
		t.Errorf("a read asked after the gateway stopped answered %v, want %v", err, errGatewayStopped)
	}

	if got := len(c.records.readsSoFar()); got != reads {
		t.Errorf("a read asked after the gateway stopped read GitHub %d times", got-reads)
	}
}

// AN ATTEMPT THAT COULD NOT TELL IS KEPT A MINUTE, since naming a running lease is all a
// stranger needs to ask for it, and while GitHub fails each ask is a REST read or several.
func TestAnAttemptThatCouldNotTellIsKeptAMinute(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	c.records.attemptErr = errors.New("502")

	now := time.Now()
	g := c.authority()
	g.now = func() time.Time { return now }

	for range 5 {
		if _, err := g.Admit(t.Context(), c.lease); err == nil || errors.Is(err, sshattach.ErrRefused) {
			t.Fatalf("an unread attempt answered %v, want could-not-tell", err)
		}

		now = now.Add(couldNotTellFor)
	}

	if got := len(c.records.readsSoFar()); got != 1 {
		t.Errorf("five asks over %v read GitHub %d times, want once", 5*couldNotTellFor, got)
	}

	c.records.attemptErr = nil
	now = now.Add(admissionFor)

	if _, err := g.Admit(t.Context(), c.lease); err != nil {
		t.Errorf("past a minute the attempt was not read again: %v", err)
	}
}

// AN ADMITTED LEASE'S TERMINAL IS ASKED OF ITS NODE, read again when it is opened: a VM that
// went meanwhile is refused before any node is asked.
func TestATerminalIsAskedOfTheLeasesNode(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	terminals := gatewayTerminals{cfg: c.cfg, jobs: c.a,
		plane: nodeplane.New(slog.New(slog.DiscardHandler), "deployment", time.Minute)}

	if _, err := terminals.Open(t.Context(), c.lease); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Errorf("the node was not asked: %v", err)
	}

	c.cfg.Tiers[0].Debug.SSH = false

	if _, err := terminals.Open(t.Context(), c.lease); !errors.Is(err, sshattach.ErrRefused) {
		t.Errorf("a tier that stopped letting users in: %v", err)
	}
}

// THE HOST KEY IS MADE ONCE AND KEPT: a second start reads the one the first made, and a
// key others can read is refused rather than served.
func TestTheGatewaysHostKeyIsMadeOnceAndKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: dir,
		SSHGateway: &config.SSHGatewayConfig{Listen: "127.0.0.1:0", Address: "ci.example.com:2222"}}}

	var accessed int

	access := func(context.Context, string) (func() error, error) {
		accessed++

		return func() error { return nil }, nil
	}

	first, err := loadSSHHostKey(t.Context(), cfg, access)
	if err != nil {
		t.Fatal(err)
	}

	second, err := loadSSHHostKey(t.Context(), cfg, access)
	if err != nil {
		t.Fatal(err)
	}

	if first.Fingerprint() == "" || first.Fingerprint() != second.Fingerprint() {
		t.Errorf("the second start read %s, the first made %s", second.Fingerprint(), first.Fingerprint())
	}

	if accessed != 1 {
		t.Errorf("the identity directory's exclusion was taken %d times, want once, for the making", accessed)
	}

	path := filepath.Join(dir, sshHostKeyName)

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the key is %v (%v), want 0600", info, err)
	}

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}

	if _, err := loadSSHHostKey(t.Context(), cfg, access); err == nil || !strings.Contains(err.Error(), "readable by others") {
		t.Errorf("a key others can read: %v", err)
	}

	cfg.Server.SSHGateway.HostKey = filepath.Join(dir, "absent")

	if _, err := loadSSHHostKey(t.Context(), cfg, access); err == nil {
		t.Error("a named key that is not there was made rather than refused")
	}
}

// THE CONTROLLER SERVES THE GATEWAY IT IS CONFIGURED WITH, assembled the way the CLI
// assembles it: the host key is made under identity_dir, the gateway answers an SSH
// client with it, refuses a lease it does not know, and the plane carries where it is to
// every launch's log.
func TestTheControllerServesTheSSHGateway(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := ledgertest.Dir(t)

	cfg := &config.Config{
		Server: &config.ServerConfig{Listen: "127.0.0.1:0", IdentityDir: dir, MaxVCPU: 8, MaxMemory: 16 * config.GiB,
			SSHGateway: &config.SSHGatewayConfig{Listen: "127.0.0.1:0", Address: "ci.example.com:2222"}},
		Tiers: []config.Tier{{Label: "t", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, VCPU: 2,
			Memory: 8 * config.GiB, Trust: config.WorkloadTrusted, RunnerGroup: "trusted",
			Workflows: []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"},
			Debug:     &config.TierDebug{Attach: true, SSH: true}}},
	}

	host := Host{ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
		Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard}

	cp, err := OpenControlPlane(ctx, cfg, host, nil, ControlPlaneOptions{})
	if err != nil {
		t.Fatalf("OpenControlPlane: %v", err)
	}

	t.Cleanup(func() { _ = cp.Close() })

	ctl, err := cp.BecomeController(ctx, func() {})
	if err != nil {
		t.Fatalf("BecomeController: %v", err)
	}

	defer ctl.Close()

	adopted, err := ctl.AdoptAuthority(ctx)
	if err != nil {
		t.Fatal(err)
	}

	fleet, err := ctl.ForgetFleet(ctx)
	if err != nil {
		t.Fatal(err)
	}

	wire, err := ctl.ServeWire(ctx, fleet, adopted)
	if err != nil {
		t.Fatalf("ServeWire: %v", err)
	}

	defer wire.Stop()

	raw, err := os.ReadFile(filepath.Join(dir, sshHostKeyName))
	if err != nil {
		t.Fatalf("the host key was not made under identity_dir: %v", err)
	}

	made, err := sshattach.ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	carried, ok := wire.Plane().SSHGateway()
	if !ok || carried.Host != "ci.example.com" || carried.Port != 2222 || carried.HostKey != made.Fingerprint() {
		t.Errorf("the plane carries %+v (%v), want the gateway with the key it made", carried, ok)
	}

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}

	var shown string

	client, err := ssh.Dial("tcp", wire.SSHGatewayAddr, &ssh.ClientConfig{
		User: "0123456789abcdef0123456789abcdef", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			shown = ssh.FingerprintSHA256(key)

			return nil
		},
		Timeout: 10 * time.Second,
	})
	if err == nil {
		client.Close()
		t.Fatal("a lease the ledger does not hold was admitted")
	}

	if !strings.Contains(err.Error(), "unable to authenticate") {
		t.Errorf("the gateway did not answer as an SSH server refusing the key: %v", err)
	}

	if shown != made.Fingerprint() {
		t.Errorf("the gateway showed host key %q, the one made is %q", shown, made.Fingerprint())
	}
}
