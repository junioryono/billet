package nodeapi

import (
	"github.com/junioryono/billet/internal/config"
)

// The workspace and golden commands (VersionWorkspaces, ADR-017). Each names a
// compute lease by its id, never a request id: a workspace's VMM has no job, and
// outlives the node process that started it. Every one is asked again whenever an
// answer is lost, so a node answers each idempotently by the ids it carries.
const (
	// CommandWorkspaceLaunch restores a golden into a workspace's new VMM.
	CommandWorkspaceLaunch CommandKind = "workspace_launch"
	// CommandWorkspaceSuspend captures a generation of a running workspace and then
	// stops its VMM, keeping its disks.
	CommandWorkspaceSuspend CommandKind = "workspace_suspend"
	// CommandWorkspaceResume runs a claimed generation in a workspace's new VMM.
	CommandWorkspaceResume CommandKind = "workspace_resume"
	// CommandWorkspaceView takes an immutable view of a running workspace's
	// checkout, on the source's host.
	CommandWorkspaceView CommandKind = "workspace_view"
	// CommandWorkspaceReleaseView drops a view.
	CommandWorkspaceReleaseView CommandKind = "workspace_release_view"
	// CommandWorkspaceFork restores a golden into a fork's new VMM and copies a
	// view's files into its volume.
	CommandWorkspaceFork CommandKind = "workspace_fork"
	// CommandWorkspaceDestroy stops a workspace compute's VMM and answers whether
	// that is proved.
	CommandWorkspaceDestroy CommandKind = "workspace_destroy"
	// CommandWorkspaceDiscard removes a destroyed workspace's storage on its host.
	CommandWorkspaceDiscard CommandKind = "workspace_discard"
	// CommandGoldenBuild starts the VMM a golden is captured from.
	CommandGoldenBuild CommandKind = "golden_build"
	// CommandGoldenCapture captures a golden build's VMM and answers its evidence.
	CommandGoldenCapture CommandKind = "golden_capture"
	// CommandGoldenShare makes a golden fetchable by the hosts of its store.
	CommandGoldenShare CommandKind = "golden_share"
	// CommandGoldenFetch publishes a golden on a host that does not hold it.
	CommandGoldenFetch CommandKind = "golden_fetch"
	// CommandGoldenRemove removes a host's copy of a golden.
	CommandGoldenRemove CommandKind = "golden_remove"
	// CommandGoldenDisks lists the golden families a host's store holds.
	CommandGoldenDisks CommandKind = "golden_disks"
	// CommandGoldenReclaim removes golden families from a host's store, on the
	// ledger's proof that nothing names them.
	CommandGoldenReclaim CommandKind = "golden_reclaim"
	// CommandNodeFingerprint asks a host its compatibility fingerprint for an image.
	CommandNodeFingerprint CommandKind = "node_fingerprint"
	// CommandWorkspaceFind asks a host whether a workspace compute's instance exists,
	// and does nothing to it: the question a host that rebooted under a workspace
	// answers with its absence.
	CommandWorkspaceFind CommandKind = "workspace_find"
	// CommandBrowserLaunch restores a browser golden into a browser session's new VMM and
	// starts its guest engine (#1022, VersionBrowserSessions). A session's VMM is stopped
	// and found by CommandWorkspaceDestroy and CommandWorkspaceFind, which name a compute
	// lease of any kind.
	CommandBrowserLaunch CommandKind = "browser_launch"
)

// IsWorkspaceCommand reports whether a kind is one of the workspace or golden
// commands, which only a node at VersionWorkspaces is sent.
func IsWorkspaceCommand(k CommandKind) bool {
	switch k {
	case CommandWorkspaceLaunch, CommandWorkspaceSuspend, CommandWorkspaceResume, CommandWorkspaceView,
		CommandWorkspaceReleaseView, CommandWorkspaceFork, CommandWorkspaceDestroy, CommandWorkspaceDiscard,
		CommandGoldenBuild, CommandGoldenCapture, CommandGoldenShare, CommandGoldenFetch,
		CommandGoldenRemove, CommandGoldenDisks, CommandGoldenReclaim, CommandNodeFingerprint,
		CommandWorkspaceFind, CommandBrowserLaunch:
		return true
	default:
		return false
	}
}

// WorkspaceCapability is what a node says it can do with workspaces, in its
// registration (VersionWorkspaces).
type WorkspaceCapability struct {
	// Runs says its provider starts workspaces and can now (WorkspaceReady).
	Runs bool `json:"runs,omitempty"`
	// Builds says its provider builds and captures goldens.
	Builds bool `json:"builds,omitempty"`
	// Store is the store its goldens share through, ceph:<fsid>/<pool>.
	Store string `json:"store,omitempty"`
	// Suspends says its provider suspends and resumes a workspace, takes a view of its
	// checkout and forks one, the readiness a resume needs among it
	// (provider.WorkspaceSuspender), from VersionWorkspaceSuspends (#1070). Absent, a
	// suspend or a fork of a workspace on it is refused before anything is recorded.
	Suspends bool `json:"suspends,omitempty"`
	// Browsers says its provider runs browser sessions and can now
	// (provider.BrowserHost's BrowserReady), from VersionBrowserSessions (#1022). Absent,
	// no session is placed on it.
	Browsers bool `json:"browsers,omitempty"`
}

// SnapshotEvidence is a golden's manifest on the wire: what its capture published,
// recorded by the control plane and carried back by every restore (#508).
type SnapshotEvidence struct {
	Deployment  string `json:"deployment"`
	Builder     string `json:"builder"`
	Scope       string `json:"scope"`
	Disk        string `json:"disk"`
	Fingerprint string `json:"fingerprint"`
	Record      string `json:"record"`
	State       string `json:"state"`
	Memory      string `json:"memory"`
}

// GenerationEvidence is what a suspend captured, on the wire.
type GenerationEvidence struct {
	Workspace   string `json:"workspace"`
	Generation  string `json:"generation"`
	Source      string `json:"source"`
	Fingerprint string `json:"fingerprint"`
	Record      string `json:"record"`
	State       string `json:"state"`
	Memory      string `json:"memory"`
	SystemSnap  string `json:"system_snap"`
	VolumeSnap  string `json:"volume_snap"`
}

// WorkspaceCommand is what a workspace or golden command asks, every field meaning
// what its kind reads and nothing for the others.
type WorkspaceCommand struct {
	// Compute is the compute lease the command is about; its instance is
	// billet-<Compute>.
	Compute string `json:"compute,omitempty"`
	// Provider is the backend placement chose, refused by a node that runs another.
	Provider config.ProviderKind `json:"provider,omitempty"`
	// Workspace, Volume and the owner are the workspace a VMM runs.
	Workspace    string `json:"workspace,omitempty"`
	Volume       string `json:"volume,omitempty"`
	Owner        string `json:"owner,omitempty"`
	Organisation string `json:"organisation,omitempty"`
	Repository   string `json:"repository,omitempty"`
	// Image, VCPU and Memory are the guest's shape: a golden's, at which every
	// restore of it runs.
	Image  string          `json:"image,omitempty"`
	VCPU   int             `json:"vcpu,omitempty"`
	Memory config.ByteSize `json:"memory,omitempty"`
	// Snapshot and Golden name a golden and its evidence.
	Snapshot string            `json:"snapshot,omitempty"`
	Golden   *SnapshotEvidence `json:"golden,omitempty"`
	// Scope is what a capture is admitted for.
	Scope string `json:"scope,omitempty"`
	// Generation names a suspension to write, and GenerationEvidence one to resume.
	Generation         string              `json:"generation,omitempty"`
	GenerationEvidence *GenerationEvidence `json:"generation_evidence,omitempty"`
	// View, ViewWorkspace and ViewSnap name a fork's source view, and Branch the
	// branch the fork is left on.
	View          string `json:"view,omitempty"`
	ViewWorkspace string `json:"view_workspace,omitempty"`
	ViewSnap      string `json:"view_snap,omitempty"`
	Branch        string `json:"branch,omitempty"`
	// Generations are a destroyed workspace's generations to discard.
	Generations []string `json:"generations,omitempty"`
	// Store is the store a workspace's checkout is in, ceph:<fsid>/<pool>, on its start
	// and its discard from VersionWorkspaceStore (#1085): a node on another refuses
	// either.
	Store string `json:"store,omitempty"`
	// Builders are the golden families a reclaim removes.
	Builders []string `json:"builders,omitempty"`
	// Network is a workspace's egress list and preview ports, which every launch,
	// fork and resume carries from VersionWorkspaceNetwork and a node refuses one
	// without (#976).
	Network *WorkspaceNetwork `json:"network,omitempty"`
	// Deliveries are what is handed to a workspace's guest at its delivery stage, the
	// one place a credential or a secret reaches it (#976): a credential home and model
	// credentials (#513), a repository token (#1001), workspace secrets (#1008). Each
	// kind's issue adds its own fields to WorkspaceDelivery, and its delivery to the
	// guest only after the fork is recorded proved unique and released (#938), since what
	// a fork is given before then every fork of its golden could read. No kind is defined
	// yet: the plane, the node and the guest each refuse any, and the controller sends
	// none.
	Deliveries []WorkspaceDelivery `json:"deliveries,omitempty"`
	// Browser is what a browser session's launch starts in its guest
	// (CommandBrowserLaunch, VersionBrowserSessions): its engine's identity, and whether
	// the engine learns the guest's own fields.
	Browser *BrowserStart `json:"browser,omitempty"`
}

// BrowserStart is a browser session's start on the wire (#1022).
type BrowserStart struct {
	// Session names the session, which its namespace is named for too.
	Session string `json:"session"`
	// Identity is the engine's identity (guestbrowser.Identity) as one JSON object in a
	// string: whole when it is pinned, its chosen fields alone when Learn. A string, so
	// nothing on the wire reads it but the node, which decodes it strictly.
	Identity string `json:"identity"`
	// Learn asks the engine to read the guest's fields from its page. SAID, NEVER
	// INFERRED from fields left empty, so a pinned start (#1023's contexts) never becomes
	// one that learns.
	Learn bool `json:"learn,omitempty"`
	// Open is a session whose egress is watched rather than listed, said on purpose and
	// required: a list is not offered for a session yet, since the one a workspace takes
	// adds GitHub's runner endpoints, and a launch naming a Network is refused. Its
	// namespace refuses every internal range either way.
	Open bool `json:"open,omitempty"`
}

// BrowserStarted is what a browser session's start answers.
type BrowserStarted struct {
	// Launch is the engine's launch, which a stop names.
	Launch string `json:"launch"`
	// Product is what Chrome reported, as "Chrome/<build>".
	Product string `json:"product"`
	// Identity is the identity the engine verified, as one JSON object in a string; a
	// learned one's guest fields are the guest's report.
	Identity string `json:"identity"`
	// RestoreMillis is how long the restore took to a released fork, and StartMillis how
	// long from then to the engine's answer, both of this command: the session's start
	// time, measured (#1022). A launch asked again that found its fork and its start
	// answers what this asking took, which is not the session's start.
	RestoreMillis int64 `json:"restore_ms,omitempty"`
	StartMillis   int64 `json:"start_ms,omitempty"`
}

// WorkspaceDelivery is one thing handed to a workspace's guest at its delivery stage:
// its kind, which says how the guest receives it and which issue defines it.
type WorkspaceDelivery struct {
	Kind string `json:"kind"`
}

// WorkspaceNetwork is a workspace's network on the wire: what its guest may reach, in
// a tier's egress grammar, and the ports the relay may open a connection to. Both are
// always present, an empty list being one that reaches only GitHub's runner endpoints.
// Previews, from VersionPreviewURLs, is each preview port's URL as a browser opens it,
// which the guest is told so its application can name its own; absent when the control
// plane serves no previews.
type WorkspaceNetwork struct {
	Allow        []string     `json:"allow"`
	PreviewPorts []uint16     `json:"preview_ports"`
	Previews     []PreviewURL `json:"previews,omitempty"`
}

// PreviewURL is one preview port's URL.
type PreviewURL struct {
	Port uint16 `json:"port"`
	URL  string `json:"url"`
}

// LaunchesWorkspace reports whether kind starts a workspace's VMM, and so must carry
// its network.
func LaunchesWorkspace(kind CommandKind) bool {
	switch kind {
	case CommandWorkspaceLaunch, CommandWorkspaceFork, CommandWorkspaceResume:
		return true
	default:
		return false
	}
}

// GoldenDisk is one golden family a store holds, on the wire.
type GoldenDisk struct {
	Builder    string `json:"builder"`
	Deployment string `json:"deployment,omitempty"`
	Snapshot   string `json:"snapshot,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Shared     bool   `json:"shared,omitempty"`
}

// WorkspaceResult is what a workspace or golden command answers beyond OK.
//
// EACH OUTCOME THE PLANE BRANCHES ON HAS ITS OWN FIELD, for CommandResult's reason:
// an outcome read out of prose is how a reworded error releases capacity a VMM is
// still using.
type WorkspaceResult struct {
	// Stopped says a destroy or a suspend proved the VMM gone (provider.TeardownStopped),
	// or a failed workspace start proved it left no instance while its checkout may hold
	// a guest's writes (provider.WorkspaceHost.CheckoutMayHoldData, #976).
	// Absent, a stop was only requested and the compute stays charged.
	Stopped bool `json:"stopped,omitempty"`
	// NothingStarted says a failed launch, resume or fork proved no VMM exists for
	// its compute, which is the only answer that may release one never started.
	NothingStarted bool `json:"nothing_started,omitempty"`
	// NotAttempted says nothing acted on the command: the node refused a start before
	// asking its provider for anything (draining, or unable to run a workspace now,
	// with no instance there), or the plane never delivered it to any node process.
	// The start may be asked again later, and a resume answered so keeps its
	// generation.
	NotAttempted bool `json:"not_attempted,omitempty"`
	// Aborted says a failed suspend was undone and the original VMM runs on.
	Aborted bool `json:"aborted,omitempty"`
	// Absent says a golden is not published on the host (provider.ErrGoldenAbsent).
	Absent bool `json:"absent,omitempty"`
	// Found says a find saw the compute's instance; false on an OK find is a
	// positive observation that it is not there. Running says the instance found is
	// executing.
	Found   bool `json:"found,omitempty"`
	Running bool `json:"running,omitempty"`
	// Evidence is a capture's, and Generation a suspend's.
	Evidence   *SnapshotEvidence   `json:"evidence,omitempty"`
	Generation *GenerationEvidence `json:"generation,omitempty"`
	// ViewSnap is a view's snapshot.
	ViewSnap string `json:"view_snap,omitempty"`
	// Fingerprint is a host's for the image asked.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Disks are the golden families a store holds.
	Disks []GoldenDisk `json:"disks,omitempty"`
	// Reclaimed are the families a reclaim removed.
	Reclaimed []string `json:"reclaimed,omitempty"`
	// Browser is a browser session's start (CommandBrowserLaunch).
	Browser *BrowserStarted `json:"browser,omitempty"`
}

// OpenWorkspaceComputesResponse answers a node asking which workspace computes the
// ledger still charges to it, which it must never sweep or adopt as jobs.
type OpenWorkspaceComputesResponse struct {
	Computes []OpenWorkspaceCompute `json:"computes"`
}

// OpenWorkspaceCompute is one compute lease still charged to the asking node.
type OpenWorkspaceCompute struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}
