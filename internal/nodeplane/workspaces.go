package nodeplane

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// The plane's half of the workspace and golden commands (ADR-017, #509). Each is a
// question to one named host, answered once: the control plane's reconciler asks,
// records what the answer proves in the ledger, and asks again when an answer is
// lost. Nothing here decides capacity; a command's answer is only evidence the
// ledger may act on.

// WorkspaceTarget is the host a workspace or golden command is for, as the plane
// knows it now.
type WorkspaceTarget struct {
	Node        string
	Incarnation string
	// LedgerEpoch is the registration's fence in the ledger, which a fingerprint is
	// recorded under.
	LedgerEpoch int64
	Wire        int
	Provider    config.ProviderKind
}

// WorkspaceTargetOf reports the process registered under a node's name, and whether
// one is. A node that is not registered here, or whose registration has not
// settled, is not one: it would be asked nothing.
func (p *Plane) WorkspaceTargetOf(name string) (WorkspaceTarget, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return WorkspaceTarget{}, false
	}

	if _, registering := p.registering[name]; registering {
		return WorkspaceTarget{}, false
	}

	return WorkspaceTarget{
		Node: n.name, Incarnation: n.incarnation, LedgerEpoch: n.ledgerEpoch, Wire: n.wireVersion,
		Provider: n.provider,
	}, true
}

// WorkspaceDispatch fences a workspace command: to the process that must take it,
// and to the backend placement chose. Empty fields do not fence.
type WorkspaceDispatch struct {
	Incarnation string
	Provider    config.ProviderKind
	// MinWire is the lowest wire a process taking the command must speak, above
	// VersionWorkspaces: what the command asks of the process, where its body cannot
	// say (a workspace's teardown, whose checkout an older process would not let go of).
	MinWire int
}

// WorkspaceCommand asks one host a workspace or golden command and waits for its
// answer, and reports the node process that took it.
//
// GATED WHERE IT IS SENT: only a process at VersionWorkspaces takes one, checked
// again when it is taken. A timeout after delivery is ambiguous, never a failure:
// the node may be acting on it, so the caller records nothing it would prove.
func (p *Plane) WorkspaceCommand(
	ctx context.Context, nodeName string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
	fence WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	if !nodeapi.IsWorkspaceCommand(kind) {
		return nodeapi.CommandResult{}, "", fmt.Errorf("nodeplane: %s is not a workspace command", kind)
	}

	// A DELIVERY OF A KIND NOTHING DEFINES, OR ONE TO A COMMAND THAT DELIVERS NOTHING, is
	// refused before anything is queued, as the node refuses it when it is taken: each
	// kind's issue (#513, #1001, #1008) defines its own, delivered only to a fork recorded
	// proved unique and released (#938). ANSWERED, NOT AN ERROR: nothing acted on it,
	// which the controller records as a start not attempted rather than leave the compute
	// launching for ever.
	why := refusedDeliveries(kind, body)
	if why == "" {
		why = refusedHome(kind, body, p.homesBackend)
	}

	if why != "" {
		return nodeapi.CommandResult{
			Error:     fmt.Sprintf("nodeplane: a %s %s", kind, why),
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
		}, "", nil
	}

	// A WORKSPACE'S VMM IS NEVER STARTED WITHOUT ITS NETWORK: refused here, before
	// anything is queued, as a command nothing acted on.
	if nodeapi.LaunchesWorkspace(kind) && body.Network == nil {
		return nodeapi.CommandResult{}, "", fmt.Errorf("nodeplane: a %s names the workspace's network, and this "+
			"one names none", kind)
	}

	if err := checkBrowserStart(kind, body); err != nil {
		return nodeapi.CommandResult{}, "", err
	}

	id, err := commandID()
	if err != nil {
		return nodeapi.CommandResult{}, "", err
	}

	p.mu.Lock()
	n, known := p.nodes[nodeName]
	p.mu.Unlock()

	// A HOST NOT REGISTERED HERE IS ASKED NOTHING, and nothing queued is nothing
	// acted on: said so, as a command never delivered is.
	if !known {
		return nodeapi.CommandResult{
			ID: id, Error: fmt.Sprintf("no node process took the command: node %s is not registered", nodeName),
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
		}, "", nil
	}

	pend := &pending{
		cmd:                 nodeapi.Command{ID: id, Kind: kind, Workspace: &body},
		done:                make(chan nodeapi.CommandResult, 1),
		minWire:             nodeapi.VersionWorkspaces,
		expectedIncarnation: fence.Incarnation,
		expectedProvider:    fence.Provider,
	}

	// AND ONLY TO A PROCESS THAT READS IT: an older one would start the workspace
	// without its list (VersionWorkspaceNetwork).
	if body.Network != nil {
		pend.minWire = nodeapi.VersionWorkspaceNetwork
	}

	// A RESTORE OF A GOLDEN ONLY TO A PROCESS THAT PROVES ITS FORK UNIQUE before it
	// releases it (#938), holds its network until then (VersionHeldNetwork, #1070), and
	// claims its checkout only in the store it names (VersionWorkspaceStore, #1085): an
	// older one would release a fork that still holds its golden's machine id, keys and
	// random state, let it reach the network meanwhile, claim its checkout in a store the
	// ledger does not name, or answer such a start as one that started nothing
	// (VersionStartOnStore).
	if nodeapi.LaunchesWorkspace(kind) {
		pend.minWire = max(pend.minWire, nodeapi.VersionStartOnStore)
	}

	// A WORKSPACE'S START, TOKEN OR NOT, AND ITS TOKEN'S RENEWAL, only to a process that
	// takes the token (VersionRepositoryToken, #1001): an older one refuses every delivery,
	// so a start carrying one would never run, and one started without could never be
	// given one later.
	if nodeapi.LaunchesWorkspace(kind) || kind == nodeapi.CommandWorkspaceDeliver {
		pend.minWire = max(pend.minWire, nodeapi.VersionRepositoryToken)
	}

	// A SET OF SECRETS ONLY TO A PROCESS THAT TAKES ONE (VersionWorkspaceSecrets, #1008):
	// an older one refuses the kind. A command without one goes where the token goes, so a
	// running workspace on a node a version behind keeps its token through an upgrade.
	if body.Deliveries.Has(nodeapi.DeliveryWorkspaceSecrets) {
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspaceSecrets)
	}

	// A HOME, AND AN AGENT'S START, ONLY TO A PROCESS THAT TAKES THEM (VersionHomes, #513):
	// an older one would decode the command leniently and start the workspace without its
	// home. A destroy's home is no reason to hold the destroy: a node lets go of what its
	// own record names, and one below this wire never attached a home to ignore.
	if body.Deliveries.Has(nodeapi.DeliveryHome) || body.Name != "" || body.AgentConversation != "" || body.AgentResume {
		pend.minWire = max(pend.minWire, nodeapi.VersionHomes)
	}

	// WHAT ONLY A NODE THAT SUSPENDS DOES, only to a process at the wire that says it
	// (VersionWorkspaceSuspends, #1070): one placed there and taken by an older
	// replacement would be asked of a backend that never said it can.
	switch kind {
	case nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume, nodeapi.CommandWorkspaceFork,
		nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView:
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspaceSuspends)
	}

	// A BROWSER SESSION ONLY TO A PROCESS THAT KNOWS ONE (VersionBrowserSessions, #1022):
	// an older one would ignore its Browser and start nothing it could answer for.
	if kind == nodeapi.CommandBrowserLaunch {
		pend.minWire = max(pend.minWire, nodeapi.VersionBrowserSessions)
	}

	if fence.MinWire > pend.minWire {
		pend.minWire = fence.MinWire
	}

	res, err := p.dispatch(ctx, n, pend)

	// A COMMAND NO NODE PROCESS EVER TOOK IS ONE NOTHING ACTED ON, and the plane knows
	// it exactly: a pending command is taken off the queue under the mutex before its
	// wait returns undelivered, whether a replacement process was refused it, its
	// wire was too old, or its wait ran out. Said in its own field, so a start the
	// plane never delivered goes back to placed rather than reading as one that may
	// have begun.
	p.mu.Lock()
	delivered := pend.delivered
	p.mu.Unlock()

	if !delivered {
		why := res.Error
		if err != nil {
			why = err.Error()
		}

		return nodeapi.CommandResult{
			ID: id, Error: "no node process took the command: " + why,
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
		}, "", nil
	}

	if err != nil {
		return nodeapi.CommandResult{}, "", fmt.Errorf("node %s: %w", nodeName, err)
	}

	incarnation, _ := p.tookCommand(pend)

	return res, incarnation, nil
}

// checkBrowserStart refuses, before anything is queued, a browser session's launch that
// names no session or no identity, or whose egress is not said open with no network, and
// a browser start on any other command (#1022).
func checkBrowserStart(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) error {
	if kind != nodeapi.CommandBrowserLaunch {
		if body.Browser != nil {
			return fmt.Errorf("nodeplane: a %s carries a browser session's start, which only a %s does", kind,
				nodeapi.CommandBrowserLaunch)
		}

		return nil
	}

	switch b := body.Browser; {
	case b == nil:
		return fmt.Errorf("nodeplane: a %s names the browser session it starts, and this one names none", kind)
	case workspace.CheckID(b.Session) != nil || workspace.CheckID(body.Compute) != nil:
		return fmt.Errorf("nodeplane: a %s names its session and its compute by their ids", kind)
	case b.Identity == "":
		return fmt.Errorf("nodeplane: a %s names the identity its browser starts with, and this one names none", kind)
	case !b.Open || body.Network != nil:
		// OPEN IS SAID, NEVER INFERRED, and a list is not offered: a list is compiled with
		// GitHub's runner endpoints added, which a session's own list must not carry
		// unseen. Its namespace refuses every internal range either way.
		return fmt.Errorf("nodeplane: a %s says its egress is open and names no network, and this one does not",
			kind)
	case body.Volume != "" || body.Workspace != "":
		return fmt.Errorf("nodeplane: a %s names a workspace or its checkout, which a browser session has none of",
			kind)
	}

	return nil
}

// refusedDeliveries says why a command's deliveries are refused, or "" when they are
// not: only a workspace's start and a deliver carry any, a deliver carries at least one,
// at most one of each kind, and each must be of a kind defined, whole
// (nodeapi.WorkspaceDelivery.Check).
func refusedDeliveries(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) string {
	deliveries := body.Deliveries
	carries := nodeapi.LaunchesWorkspace(kind) || kind == nodeapi.CommandWorkspaceDeliver

	switch {
	case kind == nodeapi.CommandWorkspaceDeliver && len(deliveries) == 0:
		return "delivers nothing"
	case !carries && len(deliveries) > 0:
		return fmt.Sprintf("carries %d deliveries, and only a workspace's start or a deliver carries any",
			len(deliveries))
	}

	kinds := make(map[string]bool, len(deliveries))

	for i, d := range deliveries {
		if err := d.Check(); err != nil {
			return fmt.Sprintf("carries a delivery (%d) that is refused: %v", i, err)
		}

		// AS THE NODE JUDGES IT, so nothing is queued that the node would refuse unanswered:
		// one of each kind, and a token for the workspace's own repository.
		if kinds[d.Kind] {
			return fmt.Sprintf("carries more than one delivery of kind %s", d.Kind)
		}

		kinds[d.Kind] = true

		if d.Kind == nodeapi.DeliveryRepositoryToken && !strings.EqualFold(d.Repository, body.Repository) {
			return fmt.Sprintf("carries a token for %s to a workspace of %s", d.Repository, body.Repository)
		}

		// A HOME ONLY AT A START (#513), as the node refuses it on a deliver.
		if d.Kind == nodeapi.DeliveryHome && !nodeapi.LaunchesWorkspace(kind) {
			return "carries a home, which only a workspace's start does"
		}
	}

	// A HOME TO LET GO OF ONLY ON A DESTROY, whole.
	if body.Home != nil {
		if kind != nodeapi.CommandWorkspaceDestroy {
			return "names a home to let go of, which only a workspace's destroy does"
		}

		if err := body.Home.Check(); err != nil {
			return fmt.Sprintf("names a home that is refused: %v", err)
		}
	}

	return ""
}

// refusedHome says why a command's home is not this plane's workspaces' backend, or "":
// a start carries a home exactly when its workspaces have one, and on that backend.
func refusedHome(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand, backend string) string {
	for _, d := range body.Deliveries {
		if d.Kind == nodeapi.DeliveryHome && d.Home != nil && d.Home.Backend != backend {
			return fmt.Sprintf("carries a home on %s, and this control plane's homes are on %q", d.Home.Backend,
				backend)
		}
	}

	if body.Home != nil && body.Home.Backend != backend {
		return fmt.Sprintf("names a home on %s, and this control plane's homes are on %q", body.Home.Backend, backend)
	}

	if backend != "" && nodeapi.LaunchesWorkspace(kind) && !body.Deliveries.Has(nodeapi.DeliveryHome) {
		return "carries no home, and this control plane's workspaces never start without one"
	}

	return ""
}

// WorkspaceComputeStore answers which workspace computes the ledger charges to a
// host. ASKED OF THE LEASE STORE as GuestReportStore is: a store that keeps none
// refuses the route, so a node never reads an empty answer as "none".
type WorkspaceComputeStore interface {
	OpenWorkspaceComputeIDs(ctx context.Context, node string) (map[string]workspace.Kind, error)
}

// The allocator keeps them; this fails the build if it ever stops.
var _ WorkspaceComputeStore = (*alloc.Allocator)(nil)

// openWorkspaceComputes answers a node asking which workspace computes it must never
// sweep as orphans or adopt as jobs. A failure is an error, never an empty list: a
// node deciding what to destroy reads "none" as permission.
func (h *handler) openWorkspaceComputes(w http.ResponseWriter, r *http.Request) {
	node := r.PathValue("node")

	if err := h.requireRegistered(node); err != nil {
		writeStoreErr(w, err)

		return
	}

	store, ok := h.store.(WorkspaceComputeStore)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "unsupported",
			"this control plane keeps no workspace computes")

		return
	}

	open, err := store.OpenWorkspaceComputeIDs(r.Context(), node)
	if err != nil {
		writeStoreErr(w, err)

		return
	}

	out := nodeapi.OpenWorkspaceComputesResponse{Computes: make([]nodeapi.OpenWorkspaceCompute, 0, len(open))}
	for id, kind := range open {
		out.Computes = append(out.Computes, nodeapi.OpenWorkspaceCompute{ID: id, Kind: string(kind)})
	}

	sort.Slice(out.Computes, func(i, j int) bool { return out.Computes[i].ID < out.Computes[j].ID })

	writeJSON(w, http.StatusOK, out)
}

// negotiatedWorkspaces is the workspace capability a registration may carry at the
// version it negotiated: none below VersionWorkspaces, so a pairing that negotiated
// lower is placed no workspace, whatever it sent.
func negotiatedWorkspaces(capability *nodeapi.WorkspaceCapability, negotiated int) nodeapi.WorkspaceCapability {
	if capability == nil || negotiated < nodeapi.VersionWorkspaces {
		return nodeapi.WorkspaceCapability{}
	}

	out := *capability

	// SUSPENDING ONLY AT THE WIRE THAT SAYS IT (VersionWorkspaceSuspends): below it, a
	// node is taken to suspend nothing.
	if negotiated < nodeapi.VersionWorkspaceSuspends {
		out.Suspends = false
	}

	// BROWSER SESSIONS ONLY AT THE WIRE THAT CARRIES THEM (VersionBrowserSessions): below
	// it, a node is taken to run none.
	if negotiated < nodeapi.VersionBrowserSessions {
		out.Browsers = false
	}

	// HOMES ONLY AT THE WIRE THAT CARRIES THEM (VersionHomes, #513): below it, a node is
	// taken to provision none.
	if negotiated < nodeapi.VersionHomes {
		out.Homes = nil
	}

	return out
}

// runsWorkspacesWithHomes is whether a node whose capability is c runs this plane's
// workspaces: one that runs workspaces, and, when this plane's workspaces have homes on
// backend, provisions that backend's (#513). A node that does not is recorded as running
// none, so placement never gives it a workspace that would start without its home.
func runsWorkspacesWithHomes(c nodeapi.WorkspaceCapability, backend string) bool {
	return c.Runs && (backend == "" || c.ProvidesHomes(backend))
}
