package nodeplane

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/guestclone"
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
	// Homes are the homes backends the registered process said it attaches.
	Homes []string
}

// ServesHome reports whether the process said it attaches the homes backend kind.
func (t WorkspaceTarget) ServesHome(kind string) bool { return slices.Contains(t.Homes, kind) }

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
		Provider: n.provider, Homes: slices.Clone(n.homes),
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
	// SaveBy is a save's bound (CommandBrowserSave, #1023): the plane answers it undelivered
	// once the bound has passed, and sets its SaveWithin from the time left when a process
	// takes it, never from when it was queued, so a save that waited behind the node's
	// other commands is not given its bound twice. Zero is no bound.
	SaveBy time.Time
	// ProbeBy is a signed-in probe's bound (CommandBrowserProbe, #1032), held as SaveBy
	// holds a save: a probe past it is answered undelivered, and one taken is given no
	// more than the time left to it. Zero is no bound.
	ProbeBy time.Time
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
	if why := refusedHomeFields(kind, body); why != "" {
		return nodeapi.CommandResult{
			Error:     fmt.Sprintf("nodeplane: a %s %s", kind, why),
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
		}, "", nil
	}

	if why := refusedDeliveries(kind, body); why != "" {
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

	if err := checkClone(kind, body); err != nil {
		return nodeapi.CommandResult{}, "", err
	}

	// A CLONE RIDES ONLY BESIDE A REPOSITORY TOKEN (#1150), whose proof by GitHub's id is
	// what makes the repository cloned the workspace's: ANSWERED, NOT AN ERROR, as a start
	// nothing acted on, which the controller asks again composed afresh.
	if body.Clone != nil && !slices.ContainsFunc(body.Deliveries, func(d nodeapi.WorkspaceDelivery) bool {
		return d.Kind == nodeapi.DeliveryRepositoryToken
	}) {
		return nodeapi.CommandResult{
			Error:     fmt.Sprintf("nodeplane: a %s carries a clone and no repository token", kind),
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
		}, "", nil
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
		saveBy:              fence.SaveBy,
		probeBy:             fence.ProbeBy,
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

	// A TOKEN ONLY TO A PROCESS THAT HANDS IT TO THE GUEST'S ROOT RECEIVER
	// (VersionTokenReceiver, #1191): an older one would merge it into the guest's metadata,
	// which every process in the guest reads. AND A WORKSPACE'S START WITH OR WITHOUT ONE, at
	// this wire, below the one placement asks (alloc.WorkspaceWireVersion) on purpose: one
	// started below it without a token could never be given one, and a start to a process gone
	// older since placement, but not below it, goes as an older start does.
	if body.Deliveries.Has(nodeapi.DeliveryRepositoryToken) || nodeapi.LaunchesWorkspace(kind) {
		pend.minWire = max(pend.minWire, nodeapi.VersionTokenReceiver)
	}

	// A SET OF SECRETS ONLY TO A PROCESS THAT TAKES ONE (VersionWorkspaceSecrets, #1008):
	// an older one refuses the kind. A command without one, a token or a start goes to a
	// process at the secrets' wire, so a node a version behind is still sent a removal.
	if body.Deliveries.Has(nodeapi.DeliveryWorkspaceSecrets) {
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspaceSecrets)
	}

	// A HOME ONLY TO A PROCESS AT THE HOMES' WIRE THAT LISTED ITS BACKEND (VersionHomes,
	// #513), checked again when it is taken: the controller asked the registration before
	// it minted, and a replacement registered since may not attach it.
	for _, d := range body.Deliveries {
		if d.Kind == nodeapi.DeliveryHome && d.Home != nil {
			pend.minWire = max(pend.minWire, nodeapi.VersionHomes)
			pend.home = d.Home.Backend

			// A CEPHFS HOME'S KEY ONLY TO A PROCESS THAT TAKES ONE (VersionPlaneHomes, #1157):
			// an older one provisions its own and would never mount the one it is handed.
			if d.Home.Backend == config.HomesCephFS {
				pend.minWire = max(pend.minWire, nodeapi.VersionPlaneHomes)
			}

			// THE DIRECTORIES IT PERSISTS ONLY TO A PROCESS THAT NAMES THEM TO ITS GUEST
			// (VersionHomePersist, #1339): an older one decodes the command leniently and
			// would drop them, starting a guest whose sign-ins stay on its own disk with
			// nothing said.
			if len(d.Home.Persist) > 0 {
				pend.minWire = max(pend.minWire, nodeapi.VersionHomePersist)
			}
		}
	}

	// A WORKSPACE'S NAME OR ITS AGENT'S CONVERSATION, only to a process that reads them
	// (VersionHomes): the controller sends neither below it. A DESTROY'S HOME IS A HINT and
	// raises nothing, and no destroy, removal or suspend is held for its node's homes
	// (#1215): NO NODE IS RELIED ON TO REVOKE. A cephfs key is the control plane's to
	// revoke once its compute is proved gone, whatever the node that answered (a process
	// listing no homes, one below the homes' wire, a build from before them); an EFS
	// credential lives only in the memory of the process that attached it and lapses
	// within its hour. Holding a destroy for a node that never lists the backend again
	// would strand its capacity and protect nothing.
	if namesItsStart(body) {
		pend.minWire = max(pend.minWire, nodeapi.VersionHomes)
	}

	// A PROMPT ONLY TO A PROCESS THAT CARRIES IT TO ITS GUEST (VersionAgentPrompt, #1321): an
	// older one decodes the command leniently and would drop it, starting an agent that waits
	// for a person nobody scheduled.
	if body.AgentPrompt != "" {
		pend.minWire = max(pend.minWire, nodeapi.VersionAgentPrompt)
	}

	// WHAT ONLY A NODE THAT SUSPENDS DOES, only to a process at the wire that says it
	// (VersionWorkspaceSuspends, #1070): one placed there and taken by an older
	// replacement would be asked of a backend that never said it can. A SUSPEND OR A RESUME
	// ONLY TO ONE THAT SEALS ITS GENERATION (VersionSealedSuspends, #514): an older one
	// would ignore the key the command carries and write its generation in the clear.
	switch kind {
	case nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume:
		pend.minWire = max(pend.minWire, nodeapi.VersionSealedSuspends)
	case nodeapi.CommandWorkspaceFork, nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView:
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspaceSuspends)
	}

	// AND A VIEW, A RELEASE OR A FORK ONLY TO A PROCESS THAT SAID IT FORKS (#1150): a host
	// that forks and does not suspend may be replaced by an older process at the same wire
	// floor, which never said it can.
	switch kind {
	case nodeapi.CommandWorkspaceFork, nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView:
		pend.needsForks = true
	}

	// A WORKSPACE'S START, A BROWSER SESSION'S AND A GOLDEN BUILD'S ONLY TO A PROCESS THAT SAID
	// IT REFUSES ITS OWN ADDRESS, where the deployment requires it (#1437, #1511): placement
	// read the process registered then.
	pend.needsOwnAddress = p.requireOwnAddress && startsDrivenGuest(kind)

	// A BROWSER SESSION'S START ONLY AT A SITE server.browsers.sites NAMES, as placement chose.
	pend.needsBrowserSite = kind == nodeapi.CommandBrowserLaunch

	// A BROWSER SESSION ONLY TO A PROCESS THAT KNOWS ONE (VersionBrowserSessions, #1022), an
	// older one ignoring its Browser and starting nothing it could answer for; AND THAT REFUSES
	// IT WHAT A WORKSPACE IS (VersionBrowserPublic, #1469), an older one refusing its network.
	if kind == nodeapi.CommandBrowserLaunch {
		pend.minWire = max(pend.minWire, nodeapi.VersionBrowserSessions, nodeapi.VersionBrowserPublic)
	}

	// A CONTEXT'S SAVE, AND A START THAT RESTORES ONE, ONLY TO A PROCESS THAT CARRIES
	// CONTEXTS (VersionBrowserContexts, #1023): an older one would ignore the profile and
	// start a fresh browser the session takes for its context, and refuses the save by kind.
	if kind == nodeapi.CommandBrowserSave || (body.Browser != nil && body.Browser.Profile != nil) {
		pend.minWire = max(pend.minWire, nodeapi.VersionBrowserContexts)
	}

	// A PROBE ONLY TO A PROCESS THAT RUNS ONE (VersionBrowserProbe, #1032): an older one
	// refuses its kind, and its answer would carry what this plane reads as unknown anyway.
	if kind == nodeapi.CommandBrowserProbe {
		pend.minWire = max(pend.minWire, nodeapi.VersionBrowserProbe)
	}

	// A CLONE, AND THE QUESTION OF WHAT BECAME OF ONE, ONLY TO A PROCESS THAT KNOWS THEM
	// (VersionWorkspaceClone, #1150): an older one would start the workspace leniently
	// without its clone, and answer as if it had been asked for none.
	if body.Clone != nil || kind == nodeapi.CommandWorkspaceClone {
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspaceClone)
	}

	// AN APPLICATION'S BUILD, ITS POLL AND ITS TOKEN ONLY TO A PROCESS THAT KNOWS THEM
	// (VersionApplicationGolden, #518): an older one would build the image alone, which a
	// golden recording an application must never be.
	if body.Application != nil || kind == nodeapi.CommandGoldenHeld ||
		body.Deliveries.Has(nodeapi.DeliveryGoldenBuildToken) {
		pend.minWire = max(pend.minWire, nodeapi.VersionApplicationStarts)
	}

	// AND ONE NAMING REGISTRIES ONLY TO A PROCESS THAT READS THEM (VersionBuildRegistries, #1513):
	// an older one refuses its declaration unread, whichever caller forgot to say so.
	if body.Application != nil {
		pend.minWire = max(pend.minWire, body.Application.Wire())
	}

	// A FULL EGRESS OR A DENY LIST ONLY TO A PROCESS THAT APPLIES THEM (VersionWorkspacePublic,
	// #1320): an older one would start a full workspace as a list of nothing, and drop a deny
	// list leniently.
	if body.Network != nil && (body.Network.Public || len(body.Network.Deny) > 0) {
		pend.minWire = max(pend.minWire, nodeapi.VersionWorkspacePublic)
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
// names no session or no identity, or whose network is not every public destination and
// nothing else (#1469), and a browser start on any other command (#1022).
func checkBrowserStart(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) error {
	// A PROBE NAMES ITS SESSION AND ITS PROBE, held to the engine's grammar, and nothing a
	// start or a save says (#1032).
	if kind == nodeapi.CommandBrowserProbe {
		switch b := body.Browser; {
		case b == nil || workspace.CheckID(b.Session) != nil || workspace.CheckID(body.Compute) != nil:
			return fmt.Errorf("nodeplane: a %s names its session and its compute by their ids", kind)
		case b.Probe == nil:
			return fmt.Errorf("nodeplane: a %s names the probe it runs, and this one names none", kind)
		case b.Identity != "" || b.Learn || b.Open || b.Profile != nil || b.SaveWithin != 0:
			return fmt.Errorf("nodeplane: a %s names its session, its launch and its probe alone", kind)
		}

		p := body.Browser.Probe

		if err := guestbrowser.CheckProbe(guestbrowser.Probe{URL: p.URL, SignedIn: p.SignedIn, SignedOut: p.SignedOut,
			Within: time.Duration(p.Within) * time.Millisecond}); err != nil {
			return fmt.Errorf("nodeplane: a %s's probe: %w", kind, err)
		}

		return nil
	}

	if body.Browser != nil && body.Browser.Probe != nil {
		return fmt.Errorf("nodeplane: a %s carries a probe, which only a %s does", kind, nodeapi.CommandBrowserProbe)
	}

	// A SAVE NAMES ITS SESSION AND NOTHING A START SAYS: it stops the browser that runs,
	// whatever it was started with.
	if kind == nodeapi.CommandBrowserSave {
		switch b := body.Browser; {
		case b == nil || workspace.CheckID(b.Session) != nil || workspace.CheckID(body.Compute) != nil:
			return fmt.Errorf("nodeplane: a %s names its session and its compute by their ids", kind)
		case b.SaveWithin < 0:
			return fmt.Errorf("nodeplane: a %s's bound is no time left", kind)
		case b.Identity != "" || b.Learn || b.Open || b.Profile != nil || body.Network != nil:
			return fmt.Errorf("nodeplane: a %s names its session and its launch alone", kind)
		}

		return nil
	}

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
	case b.Open || body.Network == nil || !body.Network.Public || len(body.Network.Allow) > 0 ||
		len(body.Network.PreviewPorts) > 0 || len(body.Network.Previews) > 0:
		// A FULL WORKSPACE'S EGRESS, NAMED (#1469), never said open, and never a list: a list is
		// compiled with GitHub's runner endpoints added, which a session's own list must not
		// carry unseen. Its node refuses it what a workspace is refused, the deny list among it.
		return fmt.Errorf("nodeplane: a %s names its network as every public destination and nothing else, and "+
			"this one does not", kind)
	case body.Volume != "" || body.Workspace != "":
		return fmt.Errorf("nodeplane: a %s names a workspace or its checkout, which a browser session has none of",
			kind)
	case b.Launch != "" || b.SaveWithin != 0:
		return fmt.Errorf("nodeplane: a %s names no launch and no save's bound, which only a save carries", kind)
	case b.Profile != nil && !nodeapi.ValidProfile(*b.Profile):
		return fmt.Errorf("nodeplane: a %s names a profile by a size and a SHA-256, and this one does not", kind)
	}

	return nil
}

// checkClone refuses, before anything is queued, a clone on any command but a
// workspace's launch, and a ref the guest's grammar refuses (#1150).
func checkClone(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) error {
	if body.Clone == nil {
		return nil
	}

	if kind != nodeapi.CommandWorkspaceLaunch {
		return fmt.Errorf("nodeplane: a %s carries a clone, which only a %s does", kind, nodeapi.CommandWorkspaceLaunch)
	}

	if err := guestclone.CheckRef(body.Clone.Ref); err != nil {
		return fmt.Errorf("nodeplane: a %s's clone: %w", kind, err)
	}

	return nil
}

// refusedDeliveries says why a command's deliveries are refused, or "" when they are
// not: only a workspace's start and a deliver carry any, a deliver carries at least one,
// at most one of each kind, and each must be of a kind defined, whole
// (nodeapi.WorkspaceDelivery.Check).
// namesItsStart says whether body carries what only a workspace's start names: its name,
// or its agent's conversation and whether it is resumed.
func namesItsStart(body nodeapi.WorkspaceCommand) bool {
	return body.Name != "" || body.AgentConversation != "" || body.AgentResume
}

// refusedHomeFields says why a command's home, name or conversation is not one its kind
// carries, "" for none: a destroy or a removal alone names a home, and that home names no
// credential;
// a workspace's start alone names the workspace and its conversation.
func refusedHomeFields(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) string {
	if namesItsStart(body) && !nodeapi.LaunchesWorkspace(kind) {
		return "names a workspace or its conversation, and only a workspace's start does"
	}

	if body.AgentResume && body.AgentConversation == "" {
		return "resumes its agent's conversation and names none"
	}

	// WHAT A SCHEDULED RUN'S AGENT IS ASKED, ONLY ON A CREATE'S LAUNCH (#1321).
	if (body.AgentPrompt != "" || body.AgentPermissionMode != "") && kind != nodeapi.CommandWorkspaceLaunch {
		return "names its agent's prompt, and only a workspace's launch does"
	}

	if err := nodeapi.CheckAgentTask(body.AgentConversation, body.AgentResume, body.AgentPrompt,
		body.AgentPermissionMode); err != nil {
		return err.Error()
	}

	// A GENERATION'S KEY RIDES A SUSPEND OR A RESUME ALONE (#514), whose floor is the wire
	// that seals: on any other command it would reach a process that may not know it.
	// A suspend or a resume without one is the node's to refuse, which it does before it asks
	// its backend anything.
	if (body.GenerationKey != nil || body.GenerationKeyID != "") && kind != nodeapi.CommandWorkspaceSuspend &&
		kind != nodeapi.CommandWorkspaceResume {
		return "carries a workspace's generation key, and only a suspend or a resume does"
	}

	switch {
	case body.Home != nil && kind != nodeapi.CommandWorkspaceDestroy && kind != nodeapi.CommandWorkspaceDestroySaved &&
		kind != nodeapi.CommandWorkspaceSuspend:
		return "names a home, and only a destroy, a removal or a suspend does"
	case body.Home != nil:
		if err := body.Home.CheckNamed(); err != nil {
			return fmt.Sprintf("names a home that is refused: %v", err)
		}
	}

	return ""
}

func refusedDeliveries(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) string {
	deliveries := body.Deliveries
	carries := nodeapi.LaunchesWorkspace(kind) || kind == nodeapi.CommandWorkspaceDeliver ||
		kind == nodeapi.CommandGoldenHeld

	switch {
	case kind == nodeapi.CommandWorkspaceDeliver && len(deliveries) == 0:
		return "delivers nothing"
	case !carries && len(deliveries) > 0:
		return fmt.Sprintf("carries %d deliveries, and only a workspace's start, a deliver or a golden build's poll "+
			"carries any", len(deliveries))
	}

	// AN APPLICATION ONLY ON ITS BUILD, ITS BUILD'S POLLS AND ITS CAPTURE (#518), whole, and
	// every poll names the one it asks about: the token it carries is held to its repository.
	// Tokens are cleared only by an application's capture.
	switch {
	case body.Application != nil && kind != nodeapi.CommandGoldenBuild && kind != nodeapi.CommandGoldenHeld &&
		kind != nodeapi.CommandGoldenCapture:
		return "names an application, and only a golden build, its poll or its capture does"
	case len(body.ClearedTokens) > 0 && (kind != nodeapi.CommandGoldenCapture || body.Application == nil):
		return "clears tokens, and only an application's capture does"
	case body.Application != nil:
		if err := body.Application.Check(); err != nil {
			return fmt.Sprintf("names an application that is refused: %v", err)
		}

		if err := nodeapi.CheckCleared(body.ClearedTokens); err != nil {
			return fmt.Sprintf("clears tokens that are refused: %v", err)
		}
	case kind == nodeapi.CommandGoldenHeld:
		return "names no application, and a golden build's poll asks about one"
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

		// WHAT A HOME PERSISTS ON A LAUNCH OR A FORK ALONE (#1339), as the node holds it: a resume
		// restores its own suspension, and a renewal hands a running guest a credential alone.
		if d.Home != nil && len(d.Home.Persist) > 0 && kind != nodeapi.CommandWorkspaceLaunch &&
			kind != nodeapi.CommandWorkspaceFork {
			return "names a home's persisted directories, and only a launch or a fork does"
		}

		// A BUILD'S TOKEN ON A BUILD'S POLL ALONE, and a poll carries nothing else: a workspace's
		// guest is never handed a build's token, nor a build's guest a workspace's delivery.
		switch {
		case (d.Kind == nodeapi.DeliveryGoldenBuildToken) != (kind == nodeapi.CommandGoldenHeld):
			return fmt.Sprintf("carries a delivery of kind %s, and a golden build's token rides its poll alone", d.Kind)
		case d.Kind == nodeapi.DeliveryGoldenBuildToken && !strings.EqualFold(d.Repository, body.Application.Repository):
			return fmt.Sprintf("carries a build's token for %s to a build of %s", d.Repository,
				body.Application.Repository)
		}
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

// startsDrivenGuest says whether kind starts a guest a person or a repository drives: a
// workspace's VMM, a browser session's or a golden build's, which require_own_address holds
// to a host that refuses its own address (#1511).
func startsDrivenGuest(kind nodeapi.CommandKind) bool {
	return nodeapi.LaunchesWorkspace(kind) || kind == nodeapi.CommandBrowserLaunch ||
		kind == nodeapi.CommandGoldenBuild
}

// ownAddressSaid is what req says of its node's own address, as negotiated: A REGISTRATION NAMING
// NO PROCESS NEVER SAYS YES (#1437). It keeps the name's process, and can vouch for nothing that
// process enforces, so its yes is recorded as could-not-tell, for placement and delivery alike.
func ownAddressSaid(req nodeapi.RegisterRequest, negotiated nodeapi.WorkspaceCapability) string {
	if req.Incarnation == "" && negotiated.OwnAddress == nodeapi.OwnAddressRefused {
		return nodeapi.OwnAddressUnlearned
	}

	return negotiated.OwnAddress
}

// negotiatedWorkspaces is the workspace capability a registration may carry at the
// version it negotiated: none below VersionWorkspaces, so a pairing that negotiated
// lower is placed no workspace, whatever it sent.
func negotiatedWorkspaces(capability *nodeapi.WorkspaceCapability, negotiated int) nodeapi.WorkspaceCapability {
	if capability == nil || negotiated < nodeapi.VersionWorkspaces {
		return nodeapi.WorkspaceCapability{}
	}

	out := *capability

	// SUSPENDING AS THE WIRE THAT SAYS IT MEANT IT (VersionWorkspaceSuspends), for what it
	// implies of forking below; a suspend itself is placed only from the sealed one below.
	suspends := out.Suspends && negotiated >= nodeapi.VersionWorkspaceSuspends

	// BROWSER SESSIONS ONLY AT THE WIRE THAT CARRIES THEM (VersionBrowserSessions): below
	// it, a node is taken to run none.
	if negotiated < nodeapi.VersionBrowserSessions {
		out.Browsers = false
	}

	// FORKING AT THE WIRE THAT SAYS IT APART (VersionWorkspaceForks): below it, a node that
	// suspends is taken to fork, as the suspends capability always meant, and one that
	// suspends forks at any wire (provider.WorkspaceSuspender embeds the forker).
	if negotiated < nodeapi.VersionWorkspaceForks {
		out.Forks = false
	}

	out.Forks = out.Runs && (out.Forks || suspends)

	// SUSPENDING ONLY AT THE WIRE THAT SEALS WHAT IT CAPTURES (VersionSealedSuspends, #514):
	// below it, a node is taken to suspend nothing, so no generation is written in the clear.
	out.Suspends = suspends && negotiated >= nodeapi.VersionSealedSuspends

	// THE OWN ADDRESS ONLY AT THE WIRE THAT SAYS IT (VersionOwnAddress, #1437): below it, the
	// answer is unknown. At it, absent is a node that learns none, and anything but the two
	// words it sends is one that could not tell.
	switch {
	case negotiated < nodeapi.VersionOwnAddress:
		out.OwnAddress = ""
	case out.OwnAddress == "":
		out.OwnAddress = alloc.OwnAddressNo
	case out.OwnAddress != nodeapi.OwnAddressRefused:
		out.OwnAddress = nodeapi.OwnAddressUnlearned
	}

	// HOMES ONLY AT THE WIRE THAT CARRIES THEM (VersionHomes): below it, a node is taken to
	// attach none, and is never sent one.
	if negotiated < nodeapi.VersionHomes {
		out.Homes = nil
	}

	// A CEPHFS HOME ONLY FROM THE WIRE AT WHICH THE CONTROL PLANE PROVISIONS IT
	// (VersionPlaneHomes, #1157): below it, a node provisions its homes itself and would
	// ignore the key it is handed, so it is taken to attach none and is placed no cephfs
	// workspace. Its other backends are kept.
	if negotiated < nodeapi.VersionPlaneHomes {
		out.Homes = slices.DeleteFunc(slices.Clone(out.Homes), func(h nodeapi.HomeBackend) bool {
			return h.Kind == config.HomesCephFS
		})
	}

	return out
}
