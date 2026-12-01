package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/config"
)

// WorkloadWorkspace is a workspace's VMM (ADR-017): restored from a golden or from
// the workspace's own suspension, trusted, with no runner registration, and its
// checkout on a volume of its own (Spec.Workspace).
const WorkloadWorkspace Workload = WorkloadGoldenBuild + 1

// WorkspaceSpec is what a workspace's VMM needs beyond a Spec: which workspace it
// is, and the block image its checkout lives on.
type WorkspaceSpec struct {
	// WorkspaceID names the workspace; the instance is still named for its compute
	// lease (InstanceName), because a workspace outlives each VMM that runs it.
	WorkspaceID string
	// Volume is the block image holding the checkout, created on first use and
	// never present in any golden.
	Volume string
	// Owner, Organisation and Repository are who the workspace is for. Delivered to
	// the guest's metadata, never argv.
	Owner        string
	Organisation string
	Repository   string
	// PreviewPorts are the guest's TCP ports a relay may open a connection to, from
	// inside the workspace's own network namespace (#510), the only way any connection
	// reaches the guest. Empty admits none.
	PreviewPorts []uint16
}

// maxPreviewPorts bounds a workspace's preview ports, which are rendered into a rule:
// config's bound, so the control plane refuses what a node would.
const maxPreviewPorts = config.MaxPreviewPorts

// CheckPreviewPorts refuses preview ports a rule could not hold: port zero, a repeat,
// or more than 64 of them.
func (w WorkspaceSpec) CheckPreviewPorts() error {
	if len(w.PreviewPorts) > maxPreviewPorts {
		return fmt.Errorf("a workspace names %d preview ports, more than %d", len(w.PreviewPorts),
			maxPreviewPorts)
	}

	for i, port := range w.PreviewPorts {
		if port == 0 {
			return errors.New("a workspace names preview port 0")
		}

		if slices.Contains(w.PreviewPorts[:i], port) {
			return fmt.Errorf("a workspace names preview port %d twice", port)
		}
	}

	return nil
}

// Permits reports whether port is one of the preview ports.
func (w WorkspaceSpec) Permits(port uint16) bool {
	return port != 0 && slices.Contains(w.PreviewPorts, port)
}

// GenerationEvidence is what a suspend captured: the files and the disk snapshots
// of one generation of one workspace, digested where it was written. A resume is
// checked against it before anything is claimed. Every field is required.
type GenerationEvidence struct {
	Workspace   string
	Generation  string
	Source      string
	Fingerprint string
	Record      string
	State       string
	Memory      string
	SystemSnap  string
	VolumeSnap  string
}

// Missing names the first empty field, or "" when none is.
func (e GenerationEvidence) Missing() string {
	for _, f := range []struct{ name, value string }{
		{"workspace", e.Workspace}, {"generation", e.Generation}, {"source", e.Source},
		{"fingerprint", e.Fingerprint}, {"record digest", e.Record}, {"state digest", e.State},
		{"memory digest", e.Memory}, {"system snapshot", e.SystemSnap}, {"volume snapshot", e.VolumeSnap},
	} {
		if f.value == "" {
			return f.name
		}
	}

	return ""
}

// CheckoutView is an immutable view of a workspace's checkout, captured while
// every writer to it was quiesced, which a fork copies from.
type CheckoutView struct {
	ID        string
	Workspace string
	// Snap is the view's snapshot, as TakeView answered it.
	Snap string
}

var (
	// ErrWorkspaceNotReady is a host that cannot start a workspace now, and
	// says why: a missing network namespace or restore barrier refuses the launch
	// (ADR-017, "missing or unproved enforcement refuses the launch").
	ErrWorkspaceNotReady = errors.New("this host cannot run a workspace")
	// ErrGenerationNotExpected is a generation that is not the one the evidence
	// names, or a resume given no evidence.
	ErrGenerationNotExpected = errors.New("the generation is not the one the evidence names")
	// ErrSuspendAborted is a suspend that failed and was undone: the generation is
	// unusable and the original VMM is proved running again, behind nothing. Any
	// other suspend error is could-not-tell.
	ErrSuspendAborted = errors.New("the suspend failed and the workspace runs on")
)

// WorkspaceHost is a backend that runs workspaces. Its absence, or a WorkspaceReady
// that answers an error, refuses every launch, resume and fork; an optional
// capability carries no safety invariant by its absence.
//
// Every operation is idempotent by the ids it is given, because the control plane
// asks again whenever an answer is lost: a launch or a resume by its instance name,
// a suspend by its generation, a view by its id.
type WorkspaceHost interface {
	// WorkspaceReady is nil when this host can start a workspace now, and otherwise
	// wraps ErrWorkspaceNotReady with what is missing.
	WorkspaceReady(ctx context.Context) error

	// LaunchWorkspace restores the golden want names into a new VMM for spec, and
	// attaches the workspace's volume, created if this is its first VMM, before
	// anything in the guest may use it.
	LaunchWorkspace(ctx context.Context, spec Spec, snapshot string, want SnapshotEvidence) (*Instance, error)

	// SuspendWorkspace captures one generation of a running workspace behind the
	// guest's barrier, records it durably, and only then stops the VMM, keeping
	// its disks. It answers the generation's evidence and how far the stop got;
	// ErrSuspendAborted is a failure that was undone, and any other error is
	// could-not-tell.
	SuspendWorkspace(ctx context.Context, instance, generation string) (GenerationEvidence, Teardown, error)

	// ResumeWorkspace runs the generation want names in a new VMM for spec, refusing
	// before anything is claimed when the generation is not that one, and refusing,
	// durably and across a restart of the node, a generation it has ever begun to load:
	// a generation runs at most once (ADR-017), and the control plane never sends a
	// resume twice but a node must not rely on that alone.
	ResumeWorkspace(ctx context.Context, spec Spec, want GenerationEvidence) (*Instance, error)

	// TakeView captures an immutable view of a running workspace's checkout, every
	// writer quiesced while it is taken, and answers its snapshot.
	TakeView(ctx context.Context, instance, view string) (string, error)

	// ReleaseView drops a view's snapshot, found by its id when from names no
	// snapshot (a view whose answer was lost). Idempotent.
	ReleaseView(ctx context.Context, from CheckoutView) error

	// ForkCheckout copies the files of a view into the running workspace instance's
	// volume, inside microVMs and never through the host's kernel, and leaves the
	// copy on branch: a fresh branch at the copied HEAD with no push configuration
	// aimed at the source. Nothing the checkout controls runs before the copy is
	// published.
	ForkCheckout(ctx context.Context, instance string, from CheckoutView, branch string) error

	// DiscardWorkspace removes a destroyed workspace's storage on this host: its
	// volume and the generations named. Called only once every VMM that could
	// reach them is proved gone. Idempotent.
	DiscardWorkspace(ctx context.Context, workspace, volume string, generations []string) error

	// CheckoutMayHoldData answers whether a workspace's volume may hold what a guest
	// wrote, from any attempt on any host: false only on proof no guest was ever told it,
	// an error for could-not-tell. A start that failed and left no instance is answered
	// as one that started nothing only on that proof, since the plane then destroys the
	// workspace and discards the volume; a launch whose answer was lost after its guest
	// ran, and whose VMM then ended, leaves nothing else that remembers it (#976).
	CheckoutMayHoldData(ctx context.Context, volume string) (bool, error)
}

// CheckoutRoot is where every workspace's checkouts are mounted in its guest.
const CheckoutRoot = "/work"

// checkoutSegment is one half of a repository as a path segment: GitHub's characters,
// beginning with a letter or digit, so no half is "." or "..", hidden, or an option.
var checkoutSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// CheckoutDir is where a workspace's checkout is mounted in its guest:
// /work/<owner>/<name>, one path per repository and the same in every workspace of it,
// never one naming the workspace (decided 2026-12-01, #517). The agent in the guest
// keys its conversations and memory by the working directory, so a repository's build
// up across its workspaces, and a conversation resumes in any of them. A repository
// that is not owner/name in GitHub's characters has no such path, and is refused.
func CheckoutDir(repository string) (string, error) {
	owner, name, found := strings.Cut(repository, "/")
	if !found || !checkoutSegment.MatchString(owner) || !checkoutSegment.MatchString(name) {
		return "", fmt.Errorf("the repository %q is not owner/name in GitHub's characters, so its checkout "+
			"has no path", repository)
	}

	return CheckoutRoot + "/" + owner + "/" + name, nil
}

// CheckJobOnly refuses a spec that is not a job, for a backend that runs nothing
// else: a golden build or a workspace handed to one would start as a job with no
// registration, or as one with none of the boundary a workspace needs.
func CheckJobOnly(backend string, spec Spec) error {
	if spec.Workload != WorkloadJob || spec.Workspace != nil {
		return fmt.Errorf("%s: %s asks to run a %s, and this backend runs only jobs", backend, spec.Name,
			spec.Workload)
	}

	return nil
}

// ErrPortNotPermitted says a dial named a port the workspace does not permit.
var ErrPortNotPermitted = errors.New("provider: the workspace does not permit a connection to that port")

// ErrNotWorkspace says the instance a dial named runs on no namespace of its own.
var ErrNotWorkspace = errors.New("provider: the instance is not a workspace")

// ErrWorkspaceNotRunning says the instance is a workspace whose guest could not be
// proved running behind its rules yet: not a "no", and asked again later. Apart from
// ErrWorkspaceNotReady, which is a host that cannot start one.
var ErrWorkspaceNotRunning = errors.New("provider: the workspace is not running yet")

// WorkspaceDialer is a backend that can open a connection to a workspace's guest,
// the only way one is opened: the socket is made inside the workspace's own network
// namespace, to a preview port, and nothing on the host or beyond it can reach the
// guest otherwise. What it returns carries the guest's bytes, which nothing on the
// host reads.
type WorkspaceDialer interface {
	DialWorkspace(ctx context.Context, instance string, port uint16) (net.Conn, error)
}

// WorkspaceKeeper is a backend that serves what a running workspace's namespace
// needs from the node process (its guest's DHCP), and is given what List found after
// a restart so it can serve again what an earlier process did.
//
// AN OPTIONAL CAPABILITY THAT CARRIES NO SAFETY INVARIANT: what it serves is the
// guest's address, which a guest goes on holding for its lease's time without it,
// and the namespace's rules hold whether or not it runs.
type WorkspaceKeeper interface {
	KeepWorkspaces(ctx context.Context, running []*Instance)
}
