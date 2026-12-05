package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestsecrets"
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
	// OwnerID is the owner's GitHub id, which a backend that forks records with the VMM
	// and stamps on every view of its checkout, so a fork is given only a view of its own
	// owner's (#1150). Zero is none, and no view is taken of a VMM started without one.
	OwnerID int64
	// PreviewPorts are the guest's TCP ports a relay may open a connection to, from
	// inside the workspace's own network namespace (#510), the only way any connection
	// reaches the guest. Empty admits none.
	PreviewPorts []uint16
	// PreviewURLs is each preview port's URL as a browser opens it, which the guest is
	// told so its application can name its own origin; empty tells it none.
	PreviewURLs []PreviewURL
	// Deliveries are what the guest's delivery stage receives (#976): handed to it only
	// once its fork is proved unique and released, never in what a restore installs.
	Deliveries WorkspaceDeliveries
	// HomePersist are the directories under the workspace account's ~ its owner's home
	// keeps (#1339), which a backend names to its guest beside the home's kind; empty, or
	// without a home, names none. No credential: the list is the operator's configuration.
	HomePersist []string
	// Name is the workspace's name, which its agent's Remote Control session is titled
	// (#1151); empty names none, and the guest starts no agent.
	Name string
	// GoldenID is the golden the VMM is restored from, which the guest names in what it
	// writes of which workspace it is (/run/billet/workspace.json, #518): a create's or a
	// fork's, empty for a resume, which restores the workspace's own suspension. It names
	// and authorises nothing.
	GoldenID string
	// AgentConversation is the conversation its agent starts on, a UUID billet chose, or
	// empty to let the agent choose; AgentResume resumes it rather than begins it (#1037).
	AgentConversation string
	AgentResume       bool
	// AgentPrompt is what a scheduled workspace's agent is asked when its conversation
	// begins, and AgentPermissionMode how it asks for a tool's permission, empty for its
	// default (#1321): a create's launch alone carries them. The prompt is the owner's
	// words, never logged.
	AgentPrompt         string
	AgentPermissionMode string
	// Clone asks the guest to clone the workspace's repository into its checkout once it
	// is mounted (#1150): a create's alone, nil for a fork, a resume or a launch asked of a
	// workspace started before its clone was asked for. No credential: the guest's git
	// asks its credential helper for the repository's token.
	Clone *CheckoutClone
	// Fork is a fork's launch: the view its checkout is copied from and the branch it is
	// left on, which a backend whose guest copies the view itself puts before the guest
	// before it is told its checkout (#1150). Nil for anything but a fork.
	Fork *CheckoutFork
}

// CheckoutFork is a fork's view and the branch its copy is left on.
type CheckoutFork struct {
	View   CheckoutView
	Branch string
}

// ErrForkRefused is a view or a fork refused for a reason that will not pass if asked
// again: a ForkRefused says which.
var ErrForkRefused = errors.New("the fork cannot be made")

// ForkRefused is a view or a fork refused for good, for Reason, one word of the closed set
// the node wire carries (nodeapi.ForkRefusal), never anything a guest wrote.
type ForkRefused struct {
	Reason string
}

func (e *ForkRefused) Error() string { return "the fork cannot be made: " + e.Reason }

// Is makes every ForkRefused an ErrForkRefused.
func (e *ForkRefused) Is(target error) bool { return target == ErrForkRefused }

// CheckoutClone is a create's clone: the ref its owner asked for, empty for the
// repository's default branch (guestclone.CheckRef's grammar). The repository is the
// workspace's own, as the host recorded it.
type CheckoutClone struct {
	Ref string
}

// CloneOutcome is what became of a workspace's clone, as its guest says: the guest's
// word, which decides nothing.
type CloneOutcome struct {
	guestclone.Outcome
	// GoldenPredates is a guest whose golden was built before guests cloned: it never
	// clones, so its workspace says so rather than wait on it.
	GoldenPredates bool
	// NotAsked is a VMM this host never asked to clone: a workspace started before its
	// clone was asked for, or a fork.
	NotAsked bool
}

// CloneReporter is a WorkspaceHost that says what became of a running workspace's clone
// (#1150), and touches nothing. It refuses an instance that is not the named
// workspace's, proved unique and released. Any error is could-not-tell, which the
// control plane reads as a clone still pending.
//
// AN OPTIONAL CAPABILITY THAT CARRIES NO SAFETY INVARIANT: a backend without it answers
// nothing, and its workspaces' clones stay pending.
type CloneReporter interface {
	CloneOutcome(ctx context.Context, instance, workspace string) (CloneOutcome, error)
}

// WorkspaceDeliveries is what a workspace's guest is handed at its delivery stage: a
// repository token (#1001), its secrets (#1008) and its owner's home (#513). Each is a
// credential, so the guest is given it only after its fork is recorded proved unique and
// released (#938); what the guest may read before then names the token's kind alone
// (KindsDocument), and says a home comes (HomeMetadataKey).
type WorkspaceDeliveries struct {
	RepositoryToken *agentauth.RepositoryToken
	// Secrets is the workspace's whole set of secrets, pushed to the guest's receiver
	// over vsock (guestsecrets), never written to its metadata: nil delivers none, and
	// an empty set removes what the guest held.
	Secrets *guestsecrets.Set
	// Home is the owner's home, pushed to the same receiver, which mounts it before the
	// guest is told its checkout; nil starts the workspace with none.
	Home *agentauth.GuestHome
	// HomeTunnel carries an nfs home (agentauth.HomeKindNFS) to its store: the backend
	// listens on the guest's gateway inside its namespace and hands it the listener before
	// the home is pushed. Required for an nfs home and refused for any other.
	HomeTunnel HomeTunnel
}

// HomeTunnel carries one workspace's NFS home from a listener on its guest's gateway to
// the home's store, under a credential the backend never sees (#1178). Carry takes the
// listener at once, closing any it carried before, and carries what it accepts in the
// background until the tunnel is closed or another listener takes its place; it answers
// an error, the listener closed, only when the tunnel is closed. Closing the tunnel is
// its home's revocation on this node, and is its attacher's.
type HomeTunnel interface {
	Carry(ctx context.Context, ln net.Listener) error
	// Carrying says ln is the listener the tunnel carries now: one closed under it, or
	// replaced, is not, and the backend makes another.
	Carrying(ln net.Listener) bool
}

// WorkspaceHomeServer is a WorkspaceHost that serves a running workspace's nfs home on a
// listener of its own, on the guest's gateway inside the workspace's namespace: again
// after this node's process restarted, when the guest's mount outlived the tunnel that
// carried it. It refuses an instance that is not workspace's, proved unique and
// released, or whose guest was recorded mounting another home than home, and serves each
// tunnel in a namespace once; a tunnel already served there is answered nil.
type WorkspaceHomeServer interface {
	ServeWorkspaceHome(ctx context.Context, instance, workspace string, home agentauth.GuestHome, t HomeTunnel) error
}

// The delivery stage's kinds, as the guest's agent reads them.
const deliveryRepositoryToken = "repository-token"

// Kinds are the kinds the guest's metadata names, in a fixed order: the token's alone.
// SECRETS ARE NEVER NAMED THERE: an agent compares the document byte for byte and stops
// on a kind it does not know, and secrets reach the guest's receiver over vsock, which
// an older guest does not run.
func (d WorkspaceDeliveries) Kinds() []string {
	var kinds []string
	if d.RepositoryToken != nil {
		kinds = append(kinds, deliveryRepositoryToken)
	}

	return kinds
}

// KindsDocument is the kinds delivered as the guest's agent reads them before anything is
// handed over, a JSON list of {"kind": ...} with nothing secret in it: "[]" for none, and
// `[{"kind":"repository-token"}]` for a token, byte for byte, which the agent compares.
func (d WorkspaceDeliveries) KindsDocument() string {
	type entry struct {
		Kind string `json:"kind"`
	}

	kinds := d.Kinds()
	entries := make([]entry, 0, len(kinds))

	for _, k := range kinds {
		entries = append(entries, entry{Kind: k})
	}

	out, err := json.Marshal(entries)
	if err != nil {
		// A list of fixed strings always encodes.
		return "[]"
	}

	return string(out)
}

// Withheld is the deliveries with every credential taken out, their kinds kept: what a
// restore is handed, since it runs before the fork is proved unique and needs to name
// the kinds alone.
func (d WorkspaceDeliveries) Withheld() WorkspaceDeliveries {
	if d.RepositoryToken != nil {
		tok := *d.RepositoryToken
		tok.Token = ""
		d.RepositoryToken = &tok
	}

	d.Secrets = nil

	// A HOME'S KIND IS KEPT, ITS KEY NOT: the restore's metadata says one comes, and the
	// key reaches the guest only by its receiver.
	if d.Home != nil {
		d.Home = &agentauth.GuestHome{Kind: d.Home.Kind}
	}

	d.HomeTunnel = nil

	return d
}

func (d WorkspaceDeliveries) redacted() string {
	secrets := ""
	if d.Secrets != nil {
		secrets = ",secrets:" + strconv.Itoa(len(d.Secrets.Entries))
	}

	if d.Home != nil {
		secrets += ",home:" + d.Home.Kind
	}

	return "provider.WorkspaceDeliveries{kinds:" + strings.Join(d.Kinds(), ",") + secrets + "}"
}

// String covers %v and %s, naming the kinds alone.
func (d WorkspaceDeliveries) String() string { return d.redacted() }

// GoString covers %#v.
func (d WorkspaceDeliveries) GoString() string { return d.redacted() }

// Format catches every other verb.
func (d WorkspaceDeliveries) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, d.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing a credential.
func (d WorkspaceDeliveries) MarshalJSON() ([]byte, error) { return json.Marshal(d.redacted()) }

// LogValue is the slog-safe rendering.
func (d WorkspaceDeliveries) LogValue() slog.Value { return slog.StringValue(d.redacted()) }

// ErrRepositoryTokenUnsupported is a workspace's guest that holds no repository token
// where its backend delivers one (#1191): its golden predates that, asking again changes
// nothing, and the golden must be built again. What else a delivery carries is still
// handed over.
var ErrRepositoryTokenUnsupported = errors.New("its golden's guest holds no repository token in its receiver; " +
	"build the golden again from a guest image of this billet or later")

// RepositoryTokenHolder is a WorkspaceHost that replaces the repository token in a
// running workspace's guest, and nothing else of it: the renewal of the token its
// delivery stage received (#1001). It refuses an instance that is not a workspace whose
// fork was recorded proved unique and released, before the token reaches it.
//
// AN OPTIONAL CAPABILITY THAT CARRIES NO SAFETY INVARIANT by its absence: a backend
// without it is never sent a renewal, and its workspace's token runs out.
type RepositoryTokenHolder interface {
	// UpdateRepositoryToken replaces the token in instance's guest, refusing an instance
	// the backend has not recorded as workspace's, for the token's repository.
	UpdateRepositoryToken(ctx context.Context, instance, workspace string, tok agentauth.RepositoryToken) error
}

// SecretsOutcome is what became of a set of secrets handed to a workspace's guest
// (#1008), beyond its being answered: the zero value is a set the guest now holds.
type SecretsOutcome struct {
	// NotReceived is a guest whose proof says it runs no receiver: its golden was built
	// from a guest image that predates them, so a set that is not empty is never given
	// to it, and the workspace goes on without its secrets until the golden is rebuilt.
	NotReceived bool
	// Held is the identity of a newer set the guest holds and kept, when it had one: the
	// newer set's own delivery decides, unless it is numbered after anything this
	// controller could have sent.
	Held *guestsecrets.Set
}

// WorkspaceSecretsHolder is a WorkspaceHost that hands a running workspace's guest its
// whole set of secrets (#1008): the set replaces what the guest held, an empty one
// removing it. It refuses an instance that is not a workspace whose fork was recorded
// proved unique and released, before anything is pushed. Any error is could-not-tell:
// the guest may or may not hold the set.
type WorkspaceSecretsHolder interface {
	DeliverWorkspaceSecrets(ctx context.Context, instance, workspace string, set guestsecrets.Set) (
		SecretsOutcome, error)
}

// PreviewURL is one preview port's URL.
type PreviewURL struct {
	Port uint16 `json:"port"`
	URL  string `json:"url"`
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

// maxPreviewURL bounds one preview URL's length.
const maxPreviewURL = 512

// CheckPreviewURLs refuses preview URLs the guest could be misled by: one for a port that
// is not a preview port or named twice, or one that is not an http or https origin alone
// (a host and port, no user, path, query or fragment) of printable characters a shell
// reads as one word, which the guest writes into an environment file.
func (w WorkspaceSpec) CheckPreviewURLs() error {
	for i, p := range w.PreviewURLs {
		if !w.Permits(p.Port) {
			return fmt.Errorf("a preview URL names port %d, which is not a preview port", p.Port)
		}

		if slices.ContainsFunc(w.PreviewURLs[:i], func(q PreviewURL) bool { return q.Port == p.Port }) {
			return fmt.Errorf("two preview URLs name port %d", p.Port)
		}

		if !previewOrigin(p.URL) {
			return fmt.Errorf("the preview URL of port %d is not an http or https origin alone", p.Port)
		}
	}

	return nil
}

// previewOriginGrammar is a preview's origin as the guest agent accepts one, written in the
// same expression there (BILLET_GUEST_WORKSPACE_PREVIEWS), so a URL the node accepts is one
// the guest writes: http or https, a host of ASCII letters, digits, dots and hyphens, and a
// port; no user, path, query or fragment, and nothing a shell would expand.
var previewOriginGrammar = regexp.MustCompile(
	`^https?://[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::([1-9][0-9]{0,4}))?$`)

// previewOrigin says raw is a preview's origin as the guest accepts one, its port in range.
func previewOrigin(raw string) bool {
	m := previewOriginGrammar.FindStringSubmatch(raw)
	if len(raw) > maxPreviewURL || m == nil {
		return false
	}

	if m[1] == "" {
		return true
	}

	port, err := strconv.Atoi(m[1])

	return err == nil && port <= 65535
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

// WorkspaceForker is a WorkspaceHost that also takes views of a workspace's checkout and
// forks one from a view: what a node says it can do with its `forks` capability
// (nodeapi.VersionWorkspaceForks), computed from this interface and nothing else, so a
// backend without it is never sent a view or a fork, and a workspace on it can never be
// stranded by a fork it cannot do (#1150).
type WorkspaceForker interface {
	WorkspaceHost

	// TakeView captures an immutable view of workspace's checkout in its running instance,
	// every writer quiesced while it is taken, and answers its snapshot; an instance that is
	// not workspace's is refused.
	TakeView(ctx context.Context, instance, workspace, view string) (string, error)

	// ReleaseView drops a view's snapshot, found by its id when from names no
	// snapshot (a view whose answer was lost). Idempotent.
	ReleaseView(ctx context.Context, from CheckoutView) error

	// ForkCheckout copies the files of a view into the running workspace instance's
	// volume, inside microVMs and never through the host's kernel, and leaves the
	// copy on branch: a fresh branch at the copied HEAD with no push configuration
	// aimed at the source. Nothing the checkout controls runs before the copy is
	// published. A copy that will never be made is a ForkRefused; any other error is a
	// copy not yet known made, asked again.
	ForkCheckout(ctx context.Context, instance string, from CheckoutView, branch string) error
}

// SuspendRequest is one suspend of a running workspace.
type SuspendRequest struct {
	// Instance is the workspace's VMM, and Generation the id its capture is recorded under.
	Instance, Generation string
	// Sealer seals the generation's memory and state as they are written (#514).
	Sealer GenerationSealer
}

// GenerationSealer seals and opens one field (GenerationMemory, GenerationState) of a
// workspace's generation under the workspace's data key, bound to the generation and the
// field, so one generation's file never opens as another's. It holds the key for one
// command, and is the one way a backend reaches it.
type GenerationSealer interface {
	// Seal answers a writer that seals what is written to it into dst; its Close ends the
	// sealed stream, and a stream not closed is not whole.
	Seal(generation, field string, dst io.Writer) (io.WriteCloser, error)
	// Open answers a reader of what src sealed, which errors on any part that is not.
	Open(generation, field string, src io.Reader) (io.Reader, error)
}

// The fields of a generation a backend seals.
const (
	GenerationMemory = "memory"
	GenerationState  = "state"
)

// WorkspaceSuspender is a WorkspaceForker that also suspends and resumes a workspace:
// what a node says it can do with its `suspends` capability
// (nodeapi.VersionSealedSuspends), computed from this interface and nothing else, so
// a backend without it is never sent one and a workspace on it can never be stranded by
// a suspend it cannot do (#1070). A backend that suspends forks too.
//
// A RESUME IS A RESTORE, and a restored fork runs nothing of a lease until it is proved
// unique and released (#938): RestoredReleased is how a node asked again for a resume
// finds out whether the one it started finished, never from the VMM running alone. It
// is part of this interface so no backend can suspend without answering it.
type WorkspaceSuspender interface {
	WorkspaceForker

	// SuspendWorkspace captures one generation of a running workspace behind the
	// guest's barrier, its memory and state sealed through req.Sealer, records it
	// durably, and only then stops the VMM, keeping its disks. It answers the
	// generation's evidence and how far the stop got; ErrSuspendAborted is a failure
	// that was undone, its guest released with the home it had, and any other error is
	// could-not-tell.
	SuspendWorkspace(ctx context.Context, req SuspendRequest) (GenerationEvidence, Teardown, error)

	// ResumeWorkspace runs the generation want names in a new VMM for spec, its memory
	// and state opened through sealer, refusing before anything is claimed when the
	// generation is not that one, and refusing, durably and across a restart of the
	// node, a generation it has ever begun to load: a generation runs at most once
	// (ADR-017), and the control plane never sends a resume twice but a node must not
	// rely on that alone.
	ResumeWorkspace(ctx context.Context, spec Spec, want GenerationEvidence, sealer GenerationSealer) (*Instance,
		error)

	// RestoredReleased reports whether instance, a VMM this backend restored for a
	// resume, was proved unique and released from its hold: false while it is still
	// proving, or was never released; an error for could-not-tell.
	RestoredReleased(ctx context.Context, instance string) (bool, error)
}

// CheckJobOnly refuses a spec that is not a job, for a backend that runs nothing
// else: a golden build or a workspace handed to one would start as a job with no
// registration, or as one with none of the boundary a workspace needs.
func CheckJobOnly(backend string, spec Spec) error {
	if spec.Workload != WorkloadJob || spec.Workspace != nil || spec.Browser != nil {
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

var (
	// ErrCheckoutUnsaved is a removal refused because the workspace's guest, every write to
	// its checkout held, reported work that is nowhere else: its VMM was not touched.
	ErrCheckoutUnsaved = errors.New("provider: the workspace's checkout holds work that is nowhere else")
	// ErrCheckoutUnread is a removal refused because what the workspace's checkout holds
	// could not be read with its writes held (no VMM to ask, a guest that did not answer,
	// could not freeze or answered what cannot be read): its VMM was not touched.
	ErrCheckoutUnread = errors.New("provider: what the workspace's checkout holds could not be read")
)

// CheckoutKeeper is a backend that asks a running workspace's guest what its checkout
// holds that is nowhere else, and carries out its owner's removal without discard only
// on the guest's word that there is none (#1039, internal/guestcheckout).
//
// AN OPTIONAL CAPABILITY WHOSE ABSENCE REFUSES: a backend without it reads no checkout,
// so every removal without discard of a workspace on it is refused as unread.
type CheckoutKeeper interface {
	// OpenCheckoutReport reaches instance's guest's checkout service, asks it for a
	// report, which changes nothing, and answers the connection the guest's answer comes
	// on, unread. Only a workspace's VMM proved unique and released is reached.
	OpenCheckoutReport(ctx context.Context, instance string) (io.ReadWriteCloser, error)
	// DestroySaved stops instance's VMM only once its guest, every write to its checkout
	// held, reports the checkout saved, and signals it while the writes are still held:
	// TeardownStopped and nil is a VMM proved gone on that report. ErrCheckoutUnsaved and
	// ErrCheckoutUnread leave the VMM running and untouched; any other error is
	// could-not-tell, the guest's writes let go and its VMM perhaps stopped.
	DestroySaved(ctx context.Context, instance string) (Teardown, error)
	// FinishSaved finishes the teardown of instance, whose VMM the caller proved stopped
	// on a saved checkout, whatever of it is left: nil once nothing of it remains. A VMM
	// it finds executing is never stopped, and is an error.
	FinishSaved(ctx context.Context, instance string) error
}

// AgentStarter is a backend that asks a running workspace's guest for its owner's start of its
// coding agent (#1462, internal/guestcheckout's RequestStartAgent and RequestRestartAgent).
//
// AN OPTIONAL CAPABILITY WHOSE ABSENCE REFUSES: a backend without it starts no agent, and the
// owner is told so.
type AgentStarter interface {
	// OpenAgentStart reaches instance's guest's checkout service, writes the one request an
	// owner's start, or restart when restart, is, and answers the connection the guest's one
	// answer comes on, unread. Only a workspace's VMM proved unique and released is reached.
	// It writes the request once: whatever follows, the caller asks again only as a new ask.
	OpenAgentStart(ctx context.Context, instance string, restart bool) (io.ReadWriteCloser, error)
}

// HomeSettler is a backend that asks a running workspace's guest to settle its owner's home
// before its VMM is stopped (#1316): the VMM is stopped with no warning its guest sees, so
// what the guest wrote to the home and never wrote back is lost from it, the coding agent's
// conversation among it.
//
// AN OPTIONAL CAPABILITY WHOSE ABSENCE IS COULD-NOT-TELL: a backend without it settles
// nothing, and every stop on it leaves what the home holds of its guest's last writes
// unknown, which is recorded, never taken as settled.
type HomeSettler interface {
	// SettleHome asks instance's guest to end its coding agent and then write back its
	// owner's home and its checkout: nil only on the guest's word that both were done. A
	// *HomeUnsettled names why not.
	SettleHome(ctx context.Context, instance string) error
	// SyncHome asks instance's guest to write back its owner's home and its checkout and to
	// end nothing, before a suspend that keeps the agent: nil only on the guest's word.
	SyncHome(ctx context.Context, instance string) error
	// ResumeAgent asks instance's guest to start its coding agent again on the conversation
	// it ran, after a settle whose removal was refused: nil only on the guest's word.
	ResumeAgent(ctx context.Context, instance string) error
}

// SettleHolds is how long a settle holds, from before it is asked: a stop proved within it
// killed the VMM before the guest's own hold on its agent lapsed (guestcheckout.SettledFor,
// counted from the settle's start in the guest, which is later), so the agent wrote nothing after its home
// was written back. A stop proved later is answered as one whose settle could not be told.
const SettleHolds = 45 * time.Second

// Why a home is unsettled: a closed set, so a caller names one without quoting the guest.
const (
	// UnsettledAgent is a coding agent that did not end, or start again, within its bound.
	UnsettledAgent = "agent"
	// UnsettledSync is a home or a checkout whose write-back failed or did not end in time.
	UnsettledSync = "sync"
	// UnsettledNoAgent is a guest whose service has no agent to settle.
	UnsettledNoAgent = "no_agent"
	// UnsettledUnanswered is a guest that could not be asked, or did not answer one of the
	// words above.
	UnsettledUnanswered = "unanswered"
	// UnsettledTooOld is a guest, or a backend, too old to be asked.
	UnsettledTooOld = "too_old"
)

// HomeUnsettled is a home its guest did not settle, for a reason of the set.
type HomeUnsettled struct {
	Why string
	Err error
}

func (e *HomeUnsettled) Error() string {
	if e.Err != nil {
		return "provider: the workspace's home was not settled (" + e.Why + "): " + e.Err.Error()
	}

	return "provider: the workspace's home was not settled (" + e.Why + ")"
}

func (e *HomeUnsettled) Unwrap() error { return e.Err }

// UnsettledWhy is why err left a home unsettled: its reason when it is a *HomeUnsettled,
// "" for nil, and unanswered for anything else.
func UnsettledWhy(err error) string {
	if err == nil {
		return ""
	}

	if u, ok := errors.AsType[*HomeUnsettled](err); ok {
		return u.Why
	}

	return UnsettledUnanswered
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

// OwnAddressRefuser is a WorkspaceHost that can learn its node's own public address and
// refuse it to every workspace (node.egress.own_address, #1437). Learns says it was asked
// to; Refuses says it holds at least one such address, which every workspace is refused.
//
// AN OPTIONAL CAPABILITY THAT CARRIES NO SAFETY INVARIANT BY ITS ABSENCE: a backend without
// it says it refuses no own address, and a control plane that requires one places it no
// workspace.
type OwnAddressRefuser interface {
	OwnAddress() (learns, refuses bool)
}
