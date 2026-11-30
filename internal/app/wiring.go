// Package app assembles billet: the one place its roles are built from a
// config, so the CLI and the tests build them the same way. Today it holds the
// adapters from the scale-set client to what the control plane and the node
// consume, and the node wire's TLS assembly; the ledger modes and the role
// assemblies follow it here (#356 Phase 3c).
//
// The adapters exist because internal/scaleset returns its OWN types: the
// alternative is that package importing internal/server purely to name a
// two-field struct, which points the dependency the wrong way for a package
// whose whole job is to keep a preview API at arm's length.
//
// They are a package rather than a few funcs in main because the end-to-end
// test assembles billet the same way the CLI does, and a hand-copied adapter
// defeats that. The copy in the test had already drifted — it dereferenced a
// scale set the client returns as nil for "no such set", which the original
// checks for — and a test that exercises different wiring than production is
// testing the wrong program.
package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/scaleset"
	"github.com/junioryono/billet/internal/server"
)

// Provisioner adapts the client to the control plane's scale-set needs.
type Provisioner struct{ Client *scaleset.Client }

// Target is one GitHub target with the client that holds its credential.
type Target struct {
	Config config.GitHubTarget
	Client *scaleset.Client
}

// BuildTargets assembles the two views of a target set the control plane
// consumes: the server's, which reconciles and polls each tier's scale set
// through its target's provisioner, and the node plane's, which mints
// registrations through the same target's client.
//
// ONE ASSEMBLY FOR BOTH, keyed by the target's config name on each side, so a
// tier resolves to the same credential whichever half of the control plane is
// asking — and so internal/e2e assembles a multi-target deployment the way the
// CLI does rather than by hand.
//
// REFUSED RATHER THAN SILENTLY SPLIT. The server keeps a slice and resolves the
// first entry of a name, the plane keeps a map and would hold the last, so two
// entries under one name would reconcile a tier through one App and mint its
// registrations through another. Config refuses duplicate names at load; this
// refuses them at the seam every caller passes through, and refuses a client
// whose own target is not the one the config names.
func BuildTargets(targets []Target) ([]server.Target, map[string]nodeplane.JITSource, error) {
	servers := make([]server.Target, 0, len(targets))
	jit := make(map[string]nodeplane.JITSource, len(targets))

	for i := range targets {
		t := &targets[i]

		switch {
		case t.Config.Name == "":
			return nil, nil, errors.New("app: a target with no name")
		case t.Client == nil:
			return nil, nil, fmt.Errorf("app: target %q has no client", t.Config.Name)
		case t.Client.Target().Path() != t.Config.Path():
			return nil, nil, fmt.Errorf("app: target %q is %s in the config and %s on its client",
				t.Config.Name, t.Config.Path(), t.Client.Target().Path())
		}

		if _, dup := jit[t.Config.Name]; dup {
			return nil, nil, fmt.Errorf("app: two targets named %q", t.Config.Name)
		}

		servers = append(servers, server.Target{Config: t.Config, Provisioner: Provisioner{Client: t.Client}})
		jit[t.Config.Name] = NodeJIT{Client: t.Client}
	}

	return servers, jit, nil
}

type poolRunnerStore interface {
	PoolRunnerByLease(ctx context.Context, leaseID string) (alloc.PoolRunner, error)
	PreserveRecoveredBusyPoolRunner(ctx context.Context, runner alloc.PoolRunner) error
	RetireRecoveredPoolRunner(ctx context.Context, runner alloc.PoolRunner) (alloc.PoolRunner, error)
	RetirePoolRunner(ctx context.Context, leaseID string) error
}

type runnerRecoveryClient interface {
	RecoverRunner(ctx context.Context, runnerName string) (billetgithub.RunnerRecovery, error)
	RemoveRunner(ctx context.Context, runnerID int64, runnerName string) error
}

// EnsureScaleSet makes a tier's scale set exist.
func (p Provisioner) EnsureScaleSet(
	ctx context.Context, name, group string, labels []string,
) (*server.ScaleSet, error) {
	set, err := p.Client.EnsureScaleSet(ctx, name, group, labels)
	if err != nil {
		return nil, err
	}

	return &server.ScaleSet{ID: set.ID, Name: set.Name, Group: set.Group}, nil
}

// Session opens a long-poll session on one scale set.
func (p Provisioner) Session(ctx context.Context, scaleSetID int, owner string) (server.Session, error) {
	return p.Client.Session(ctx, scaleSetID, owner)
}

// RemoveRunner removes routing before the control plane tears compute down.
func (p Provisioner) RemoveRunner(ctx context.Context, runnerID int64, runnerName string) error {
	return p.Client.RemoveRunner(ctx, runnerID, runnerName)
}

// THE LISTENER FINDS WHAT IT NEEDS BY ASSERTING THIS ADAPTER, not the client
// behind it. Without the registry's two methods the assertion failed in every
// deployment and the offline-member retirement never ran (#317); without the
// run evidence every `publish: default-branch` cache answered "unproven" and
// stayed read-only (#318). The evidence is forwarded now that a reusable
// workflow, whose ref only a shared commit relates to the run's, may read and
// never write.
var (
	// WITHOUT IT AN UNTRUSTED DOCKER TIER IS REFUSED at startup and at every
	// registration, both of which assert the method on these two (ADR-034).
	_ interface {
		ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error
	} = Provisioner{}
	_ interface {
		ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error
	} = NodeJIT{}
	_ server.RunnerInspector = Provisioner{}
	_ server.RunEvidence     = Provisioner{}
	_ server.RunEvidence     = NodeJIT{}
	_ server.QueueTimes      = Provisioner{}
	_ server.RESTHeadroom    = Provisioner{}
	_ server.RunReruns       = Provisioner{}
	_ server.RunQueue        = Provisioner{}
	_ server.RunRecovery     = Provisioner{}
	_ server.RunJobSteps     = Provisioner{}
	// WITHOUT IT EVERY SSH ATTACH IS COULD-NOT-TELL, since the gateway asserts it on the
	// tier's target (#744).
	_ billetgithub.AttachRecords = Provisioner{}
)

// WorkflowJob reads one workflow job, for the SSH gateway.
func (p Provisioner) WorkflowJob(ctx context.Context, owner, repository string, jobID int64,
) (billetgithub.WorkflowJobRecord, error) {
	return p.Client.WorkflowJob(ctx, owner, repository, jobID)
}

// RunAttempt reads one attempt of a run, for the SSH gateway.
func (p Provisioner) RunAttempt(ctx context.Context, owner, repository string, runID, attempt int64,
) (billetgithub.RunAttemptRecord, error) {
	return p.Client.RunAttempt(ctx, owner, repository, runID, attempt)
}

// RepositoryPermission reads what an account may do to a repository now, for the SSH
// gateway.
func (p Provisioner) RepositoryPermission(ctx context.Context, owner, repository, login string) (string, error) {
	return p.Client.RepositoryPermission(ctx, owner, repository, login)
}

// LatestAttempt reads the attempt a run is on, and its jobs once it is completed.
func (p Provisioner) LatestAttempt(ctx context.Context, owner, repository string, runID int64,
) (server.RunAttempt, error) {
	return p.Client.LatestAttempt(ctx, owner, repository, runID)
}

// RerunFailedJobs asks GitHub to run a run's failed jobs again.
func (p Provisioner) RerunFailedJobs(ctx context.Context, owner, repository string, runID int64) error {
	return p.Client.RerunFailedJobs(ctx, owner, repository, runID)
}

// RerunJob asks GitHub to run one job again.
func (p Provisioner) RerunJob(ctx context.Context, owner, repository string, jobID int64) error {
	return p.Client.RerunJob(ctx, owner, repository, jobID)
}

// RESTHeadroom is the target's App installation's REST budget as GitHub last
// stated it.
func (p Provisioner) RESTHeadroom() (int64, int64, time.Time, bool) {
	return p.Client.RESTHeadroom()
}

// RunJobs reads when GitHub queued each job of a run and the commit it ran on, by
// runner name.
func (p Provisioner) RunJobs(ctx context.Context, owner, repository string, runID int64,
) (map[string]server.RunJob, error) {
	return p.Client.RunJobs(ctx, owner, repository, runID)
}

// WorkflowRun reads GitHub's record of one run, for a cache authority.
func (p Provisioner) WorkflowRun(ctx context.Context, owner, repository string, runID int64,
) (server.WorkflowRun, error) {
	return p.Client.WorkflowRun(ctx, owner, repository, runID)
}

// RunJobSteps reads every job of a run with its steps, for an alert rule naming a
// step.
func (p Provisioner) RunJobSteps(ctx context.Context, owner, repository string, runID int64,
) (map[string]server.RunnerSteps, error) {
	return p.Client.RunJobSteps(ctx, owner, repository, runID)
}

// DefaultBranch reads a repository's default branch, for a cache authority.
func (p Provisioner) DefaultBranch(ctx context.Context, owner, repository string) (string, error) {
	return p.Client.DefaultBranch(ctx, owner, repository)
}

// InspectRunner reads one pool registration's state at GitHub by its exact name.
func (p Provisioner) InspectRunner(ctx context.Context, runnerName string, runnerID int64,
) (server.RunnerState, error) {
	return p.Client.InspectRunner(ctx, runnerName, runnerID)
}

// WithdrawRunner deletes exactly this runner id at GitHub.
func (p Provisioner) WithdrawRunner(ctx context.Context, runnerID int64) error {
	return p.Client.WithdrawRunner(ctx, runnerID)
}

// ValidateTrustedRunnerGroup verifies a trusted tier's workflow boundary.
func (p Provisioner) ValidateTrustedRunnerGroup(ctx context.Context, group string,
	workflows []string,
) error {
	return p.Client.ValidateTrustedRunnerGroup(ctx, group, workflows)
}

// ValidatePrivatePool proves GitHub keeps public repositories out of a pool.
func (p Provisioner) ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error {
	return p.Client.ValidatePrivatePool(ctx, group, scaleSetID)
}

// JITSource adapts the client to what the node needs to mint registrations.
type JITSource struct {
	Client *scaleset.Client
	Pool   poolRunnerStore
}

// Describe resolves a tier's scale set, reporting a nil set when there is none.
//
// The nil check is the whole reason this is shared code. Describe returns
// (nil, nil, nil) for a scale set that does not exist — a perfectly reasonable
// contract, and one that segfaults the moment a caller assumes an error would
// have been returned instead.
func (j JITSource) Describe(ctx context.Context, name, group string) (*node.Set, []string, error) {
	set, labels, err := j.Client.Describe(ctx, name, group)
	if err != nil || set == nil {
		return nil, labels, err
	}

	return &node.Set{ID: set.ID, Name: set.Name}, labels, nil
}

// JITConfig mints a single-use runner registration.
func (j JITSource) JITConfig(
	ctx context.Context, scaleSetID int, runnerName, workFolder string,
) (node.Registration, error) {
	return j.Client.JITConfig(ctx, scaleSetID, runnerName, workFolder)
}

// RemoveRunner removes a failed local launch's GitHub registration.
func (j JITSource) RemoveRunner(
	ctx context.Context, _ string, runnerID int64, runnerName string,
) error {
	return j.Client.RemoveRunner(ctx, runnerID, runnerName)
}

// EnsureRunnerRemoved resolves a restart-surviving registration from the
// control-plane journal before recovered compute is touched.
func (j JITSource) EnsureRunnerRemoved(ctx context.Context, leaseID string) error {
	if j.Pool == nil {
		return errors.New("app: runner identity storage is unavailable")
	}
	binding, err := j.Pool.PoolRunnerByLease(ctx, leaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := j.Pool.RetirePoolRunner(ctx, leaseID); err != nil {
		return err
	}
	return j.Client.RemoveRunner(ctx, binding.RunnerID, binding.RunnerName)
}

// RecoverRunner preserves a legacy quarantined registration while it is busy,
// or removes it while idle before the node tears its compute down.
func (j JITSource) RecoverRunner(ctx context.Context, leaseID, tier string,
	requestID int64, runnerName string,
) (node.RunnerRecovery, error) {
	return recoverRunner(ctx, j.Pool, j.Client, leaseID, tier, requestID, runnerName)
}

func recoverRunner(ctx context.Context, pool poolRunnerStore, client runnerRecoveryClient,
	leaseID, tier string, requestID int64, runnerName string,
) (node.RunnerRecovery, error) {
	if pool == nil {
		return "", errors.New("app: runner identity storage is unavailable")
	}
	if client == nil {
		return "", errors.New("app: runner recovery client is unavailable")
	}
	binding, err := pool.PoolRunnerByLease(ctx, leaseID)
	if err == nil {
		if binding.Tier != tier || binding.LaunchRequestID != requestID {
			return "", errors.New("app: durable runner identity does not match its lease")
		}
		switch binding.Status {
		case alloc.PoolRunnerBusy:
			if binding.ActualRequestID != 0 || binding.RunID != 0 || binding.JobID != "" {
				return node.RunnerRecoveryTracked, nil
			}
			runnerName = binding.RunnerName
		case alloc.PoolRunnerIdle:
			runnerName = binding.RunnerName
		case alloc.PoolRunnerRetiring:
			if err := client.RemoveRunner(ctx, binding.RunnerID, binding.RunnerName); err != nil {
				return "", err
			}
			return node.RunnerRecoveryRetired, nil
		case alloc.PoolRunnerRetired:
			return node.RunnerRecoveryRetired, nil
		default:
			return "", errors.New("app: durable runner identity has an unknown status")
		}
	}
	if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
		return "", err
	}
	recovery, err := client.RecoverRunner(ctx, runnerName)
	if err != nil {
		return "", err
	}
	if recovery.Present && binding.LeaseID != "" && binding.RunnerID != 0 &&
		binding.RunnerID != recovery.RunnerID {
		return "", errors.New("app: recovered runner id changed; refusing replacement identity")
	}
	if recovery.Busy {
		if err := pool.PreserveRecoveredBusyPoolRunner(ctx, alloc.PoolRunner{
			LeaseID: leaseID, Tier: tier, LaunchRequestID: requestID,
			RunnerID: recovery.RunnerID, RunnerName: runnerName,
		}); err != nil {
			return "", err
		}
		return node.RunnerRecoveryBusy, nil
	}
	// REMOTE FIRST, THEN AN ATOMIC LOCAL CLAIM. JobStarted is authoritative and
	// may land while either GitHub call is in flight; the final store transaction
	// must see and preserve that busy binding. A crash between the two is safe:
	// the idle row and charged quarantine remain, and the next recovery observes
	// the now-absent registration before claiming it again.
	if recovery.Present {
		if err := client.RemoveRunner(ctx, recovery.RunnerID, runnerName); err != nil {
			return "", err
		}
	}
	retiringID := int64(0)
	if recovery.Present {
		retiringID = recovery.RunnerID
	}
	settled, err := pool.RetireRecoveredPoolRunner(ctx, alloc.PoolRunner{
		LeaseID: leaseID, Tier: tier, LaunchRequestID: requestID,
		RunnerID: retiringID, RunnerName: runnerName,
	})
	if err != nil {
		return "", err
	}
	if settled.Status == alloc.PoolRunnerBusy &&
		(settled.ActualRequestID != 0 || settled.RunID != 0 || settled.JobID != "") {
		return node.RunnerRecoveryTracked, nil
	}
	return node.RunnerRecoveryRetired, nil
}

// ValidateTrustedRunnerGroup verifies policy immediately before local minting.
// The tier is what a router over several targets selects a client by; one
// client serves every tier it is given.
func (j JITSource) ValidateTrustedRunnerGroup(ctx context.Context, _ string, group string,
	workflows []string,
) error {
	return j.Client.ValidateTrustedRunnerGroup(ctx, group, workflows)
}

// ValidatePrivatePool proves, immediately before local minting, that GitHub keeps
// public repositories out of an untrusted container pool (ADR-034).
func (j JITSource) ValidatePrivatePool(ctx context.Context, _ string, group string, scaleSetID int) error {
	return j.Client.ValidatePrivatePool(ctx, group, scaleSetID)
}

// NodeJIT is the same source, shaped for the node wire.
//
// TWO SHAPES FOR ONE THING, and the duplication is deliberate. internal/nodeplane
// declares its own JITSet and JITRegistration so the transport does not import
// the runtime it serves — they sit on opposite sides of a process boundary, and
// coupling them would defeat the point of having one. The cost is this adapter;
// the benefit is that neither side moves because the other was edited.
type NodeJIT struct{ Client *scaleset.Client }

// GitHubTarget is the GitHub path of the owner this client registers runners
// on, which the plane records with every runner it mints so that its removal
// and recovery reach the same owner whatever the catalogue names later.
func (n NodeJIT) GitHubTarget() string { return n.Client.Target().Path() }

// The plane asks a source for its owner through this interface; a NodeJIT that
// stopped answering it would mint runners whose owner nothing records.
var _ nodeplane.TargetSource = NodeJIT{}

// Describe finds a scale set for the wire.
//
// The nil-set-means-absent contract is preserved rather than flattened: the node
// treats absence as a reason to stop, and a zero-valued set would have it launch
// against scale set 0.
func (n NodeJIT) Describe(
	ctx context.Context, name, group string,
) (*nodeplane.JITSet, []string, error) {
	set, labels, err := n.Client.Describe(ctx, name, group)
	if err != nil || set == nil {
		return nil, labels, err
	}

	return &nodeplane.JITSet{ID: set.ID, Name: set.Name}, labels, nil
}

// WorkflowRun reads GitHub's record of one run, for the node wire's cache
// authority route.
func (n NodeJIT) WorkflowRun(ctx context.Context, owner, repository string, runID int64,
) (server.WorkflowRun, error) {
	return n.Client.WorkflowRun(ctx, owner, repository, runID)
}

// DefaultBranch reads a repository's default branch, for the node wire's cache
// authority route.
func (n NodeJIT) DefaultBranch(ctx context.Context, owner, repository string) (string, error) {
	return n.Client.DefaultBranch(ctx, owner, repository)
}

// JITConfig mints a registration for a remote node.
func (n NodeJIT) JITConfig(
	ctx context.Context, scaleSetID int, runnerName, workFolder string,
) (nodeplane.JITRegistration, error) {
	return n.Client.JITConfig(ctx, scaleSetID, runnerName, workFolder)
}

// RemoveRunner removes a remote node's failed-launch registration.
func (n NodeJIT) RemoveRunner(ctx context.Context, runnerID int64, runnerName string) error {
	return n.Client.RemoveRunner(ctx, runnerID, runnerName)
}

// RecoverRunner resolves the exact legacy registration for a remote node.
func (n NodeJIT) RecoverRunner(
	ctx context.Context, runnerName string,
) (nodeplane.JITRunnerRecovery, error) {
	recovery, err := n.Client.RecoverRunner(ctx, runnerName)
	return nodeplane.JITRunnerRecovery{RunnerID: recovery.RunnerID,
		Present: recovery.Present, Busy: recovery.Busy}, err
}

// ValidateTrustedRunnerGroup verifies policy immediately before remote minting.
func (n NodeJIT) ValidateTrustedRunnerGroup(ctx context.Context, group string,
	workflows []string,
) error {
	return n.Client.ValidateTrustedRunnerGroup(ctx, group, workflows)
}

// ValidatePrivatePool proves, immediately before remote minting, that GitHub
// keeps public repositories out of an untrusted container pool.
func (n NodeJIT) ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error {
	return n.Client.ValidatePrivatePool(ctx, group, scaleSetID)
}

// JobsNamed reads whether a run is over and what its jobs of one name are doing.
func (p Provisioner) JobsNamed(ctx context.Context, owner, repository string, runID int64, name string,
) (server.NamedJobs, error) {
	return p.Client.JobsNamed(ctx, owner, repository, runID, name)
}

// QueuedAttempt forwards to the target's client.
func (p Provisioner) QueuedAttempt(ctx context.Context, owner, repository string, runID int64,
) (server.QueuedAttempt, error) {
	return p.Client.QueuedAttempt(ctx, owner, repository, runID)
}

// CancelRun forwards to the target's client.
func (p Provisioner) CancelRun(ctx context.Context, owner, repository string, runID int64) error {
	return p.Client.CancelRun(ctx, owner, repository, runID)
}
