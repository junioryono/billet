// Package apiwire is the bodies of the API's workspace routes (#517), as both ends
// read them: the control plane's API, which answers with them, and billet's own
// command line, which reads them without linking the server, its ledger or its
// drivers. A leaf: the standard library alone.
package apiwire

// The codes only the workspace routes answer with, beside the API's own.
const (
	CodeConflict   = "conflict"
	CodeNotOffered = "not_offered"
)

// NoSuchRoute is the API's words for a path it serves nothing at: a client tells
// an edge that offers no route for what it asked (an edge from before attach) from
// a workspace that does not exist by these words and its 404.
const NoSuchRoute = "no such route"

// WorkspaceResponse is a workspace as its owner is shown it. Every empty string is
// "not recorded"; the times are the ledger's, RFC 3339 in UTC. Where it runs (its
// host, its volume, its compute leases) is the operator's and is not shown.
type WorkspaceResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Repository is owner/name, and Organisation its owner.
	Repository   string `json:"repository"`
	Organisation string `json:"organisation"`
	// Owner is the owner's GitHub login when the workspace was created.
	Owner string `json:"owner"`
	// Golden is the golden snapshot it was restored from.
	Golden string `json:"golden"`
	// State is creating, running, suspending, suspended, resuming, destroying,
	// destroyed, failed or needs_recovery, or store_lost for one whose destroy ended
	// without discarding its checkout, because an operator acknowledged its store lost
	// (#1085): it is never shown destroyed.
	State string `json:"state"`
	// Storage says what a destroyed workspace's checkout was settled on: discarded, none
	// ever made, or the discard not performed because its store was acknowledged lost;
	// empty for one not destroyed, or destroyed before it was recorded.
	Storage string `json:"storage"`
	// Request is an explicit request not yet carried out: suspend, resume, destroy
	// or empty; RequestedBy and RequestedAt say who asked and when.
	Request     string `json:"request"`
	RequestedBy string `json:"requested_by"`
	RequestedAt string `json:"requested_at"`
	// Branch is the branch a fork was given, and ForkedFrom the workspace it was
	// forked from.
	Branch     string `json:"branch"`
	ForkedFrom string `json:"forked_from"`
	// Recovery says why a workspace needs recovery, which only an operator gives it.
	Recovery string `json:"recovery"`
	// TokenRefusal says why its running VMM has no repository token, so a push from it
	// fails: GitHub refused its owner, or nothing can prove them (#1001). Empty when none
	// was refused.
	TokenRefusal string `json:"token_refusal"`
	// SecretsRefusal says why its running VMM holds none of its secrets, so its
	// application finds them missing: its golden predates the receiver, naming the golden
	// to rebuild, or together they are past what a workspace receives (#1008). Empty when
	// a set was applied or none was sent.
	SecretsRefusal string `json:"secrets_refusal"`
	// HomePersistRefusal says why its home persists none of the directories the
	// deployment's homes keep (server.workspaces.homes.persist), so a tool's sign-in in it
	// stays in it: its node, or its golden, naming the golden to rebuild, predates them
	// (#1339). Empty is no refusal recorded: its start named them to a guest that reads
	// them, none are kept, or its start's answer was lost and asked again. It is never
	// evidence that each was linked, which is its guest's word, in its own log.
	HomePersistRefusal string `json:"home_persist_refusal"`
	// RemovalRefusal says why the last removal asked without discard was refused when it
	// was carried out: its checkout held work that is nowhere else, or could not be read
	// with its writes held, or it was not running (#1039). The workspace runs on. Empty
	// when none was refused, or a removal was asked since.
	RemovalRefusal string `json:"removal_refusal"`
	// RemovalGuarded says the removal Request names is carried out only once its guest,
	// its checkout's writes held, reports nothing unsaved, and is refused otherwise
	// (#1039). False for a removal asked with discard, or of a workspace with nothing to
	// lose.
	RemovalGuarded bool `json:"removal_guarded"`
	// Ref is the ref its checkout was asked to be cloned at, empty for the repository's
	// default branch; Clone is what became of that clone (pending, cloned or refused,
	// empty when none was asked, as for a fork), and CloneRefusal why a refused one was,
	// labelled where it is the guest's word (#1150).
	Ref          string `json:"ref"`
	Clone        string `json:"clone"`
	CloneRefusal string `json:"clone_refusal"`
	// Conversation is the conversation billet asked its agent to start on, a UUID, and
	// ConversationResumed whether that was a resume of one an earlier workspace held
	// (#1037): what billet asked, not a proof the agent did it, since the conversation is
	// in its owner's home, which billet never reads. Empty for a workspace from before.
	Conversation        string `json:"conversation"`
	ConversationResumed bool   `json:"conversation_resumed"`
	// ConversationInHome says a launch or fork of it carried its owner's home beside its
	// conversation, so its agent kept the conversation there and a create may resume it
	// once it is removed; false, that was never proved, and a conversation on its own
	// disk ends with it.
	ConversationInHome bool `json:"conversation_in_home"`
	// CheckoutBranch is the branch its guest said its checkout was on when its removal
	// read it: THE GUEST'S CLAIM, and what `resume` of its conversation is cloned at unless
	// the create names a ref. Empty for none claimed.
	CheckoutBranch string `json:"checkout_branch"`
	// HomeUnsettled is why its last stop did not write its owner's home back, in words, empty
	// when it did or nothing was asked (#1316): the home may lack its guest's latest writes,
	// its agent's conversation among them, and a resume of that conversation says so.
	HomeUnsettled string `json:"home_unsettled"`
	// IdleWarnedAt is when its owner was warned it had been idle; a suspension is
	// recommended, and nothing is stopped.
	IdleWarnedAt string `json:"idle_warned_at"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	DestroyedAt  string `json:"destroyed_at"`
	// Role is what the asker reaches it as (#1322): owner, or viewer or collaborator for
	// a person it is shared with.
	Role string `json:"role"`
	// Shares is who its owner shares it with, shown to its owner alone; a person it is
	// shared with sees only their own Role.
	Shares []WorkspaceShare `json:"shares,omitempty"`
	// Agent is what its coding agent is doing, AS ITS GUEST REPORTS IT (#1324), read when
	// one workspace is shown and it runs; absent from a list and for a workspace that does
	// not run.
	Agent *AgentState `json:"agent,omitempty"`
}

// The words an agent's state is read in (#1324): closed sets, so nothing a guest wrote
// reaches a reader.
const (
	// AgentRead is a read the guest answered; AgentUnknown one it did not, or whose answer
	// could not be read, which says nothing of whether an agent runs.
	AgentRead    = "read"
	AgentUnknown = "unknown"

	// AgentReportedByGuest labels every state: the guest's word, never billet's judgement.
	AgentReportedByGuest = "guest"

	// Why a read is unknown.
	AgentWhyNotOffered  = "not_offered"  // this control plane serves no node wire to ask through
	AgentWhyNodeTooOld  = "node_too_old" // its node's billet does not ask an agent's state
	AgentWhyNoService   = "no_service"   // its guest serves no state: still starting, or its golden predates it
	AgentWhyStarting    = "starting"     // its guest is not yet proved running
	AgentWhyUnreachable = "unreachable"  // its node could not be reached, or did not answer in time
	AgentWhyUnreadable  = "unreadable"   // its guest's answer is not one billet reads
	AgentWhyBusy        = "busy"         // the control plane is asking as many guests as it asks at once
)

// AgentState is what a workspace's coding agent is doing, as its guest reports it: whether
// its session is up (up, down, unknown, or, as its guest's supervisor says (#1391),
// restarting after an unexpected end or exited for good), what its hooks last recorded
// (none, working, waiting, finished, unknown) with the hook's event (UserPromptSubmit,
// Notification, Stop, other) and when, by the guest's clock. Beside restarting and exited
// alone, Exit says how the agent ended (deliberate: it exited by its own choice, its owner's
// /exit among them; stopped: it was told to stop; crashed; unknown); Restarts is how many
// times in a row its supervisor has started it again (over the whole run, for a scheduled run's
// agent, #1464), at most 5, after which it is left exited, beside any session once it is one or more. Beside restarting, the state is none, or
// the finished of the agent that ended, never of the one started again. StartRequest is the
// last start of the agent its owner asked (#1462), by the identity its start's answer named,
// and StartOutcome what became of it: starting, started, ended (it ended as it started),
// not_started or unknown. Replaced says the attempt that runs replaced an earlier one of the
// same start, which ended as it began, and FinishedAttempt and FinishedAt a scheduled run's
// attempt whose agent recorded it finished before it ended and was started again, and when
// (#1464). Only a read the guest answered says any of them.
type AgentState struct {
	Read         string `json:"read"`
	Why          string `json:"why,omitempty"`
	ReportedBy   string `json:"reported_by"`
	Session      string `json:"session,omitempty"`
	State        string `json:"state,omitempty"`
	Event        string `json:"event,omitempty"`
	At           string `json:"at,omitempty"`
	Exit         string `json:"exit,omitempty"`
	Restarts     int    `json:"restarts,omitempty"`
	StartRequest string `json:"start_request,omitempty"`
	StartOutcome string `json:"start_outcome,omitempty"`

	Replaced        bool   `json:"replaced,omitempty"`
	FinishedAttempt string `json:"finished_attempt,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
}

// What became of an owner's start of a workspace's agent, as its guest reports it (#1462).
const (
	AgentStartStarting   = "starting"
	AgentStartStarted    = "started"
	AgentStartEnded      = "ended"
	AgentStartNotStarted = "not_started"
	AgentStartUnknown    = "unknown"
)

// StartAgentRequest is an owner's start of a workspace's coding agent (#1462), or a
// collaborator's of one shared with them: by default the start of an agent that has ended, on
// its conversation; with Restart, the end of a running one's session first, a hung agent's
// among them, and its start on the same conversation. A body is optional.
type StartAgentRequest struct {
	Restart bool `json:"restart,omitempty"`
}

// StartAgentResponse is a start its workspace's guest accepted: Request is the identity it is
// carried out under, which the workspace's agent shows beside what became of it
// (agent.start_request and agent.start_outcome on GET /api/v1/workspaces/{id}).
type StartAgentResponse struct {
	Workspace string `json:"workspace"`
	Restart   bool   `json:"restart"`
	Request   string `json:"request"`
}

// WorkspaceList is one person's workspaces: their own, or those shared with them.
type WorkspaceList struct {
	Workspaces []WorkspaceResponse `json:"workspaces"`
}

// The grantees a share names (#1322).
const (
	// GranteePerson is one person, by GitHub's id and the login it resolved from.
	GranteePerson = "person"
	// GranteeWriters is everyone GitHub says may write the workspace's repository, each
	// proved when they use it.
	GranteeWriters = "writers"
)

// WorkspaceShare is one share of a workspace: whom it names, at what role, and who
// granted it when.
type WorkspaceShare struct {
	// Grantee is person or writers.
	Grantee string `json:"grantee"`
	// Login and GitHubID are a person's: the login as it was when the share was made,
	// and GitHub's id for them, which decides. Empty for the writers.
	Login    string `json:"login,omitempty"`
	GitHubID int64  `json:"github_id,omitempty"`
	// Role is viewer or collaborator.
	Role      string `json:"role"`
	GrantedBy string `json:"granted_by"`
	GrantedAt string `json:"granted_at"`
	UpdatedAt string `json:"updated_at"`
}

// ShareRequest is a share asked by a workspace's owner: whom it names, exactly one of a
// person by login or the writers, and the role it gives.
type ShareRequest struct {
	// Login is the person's GitHub login, resolved to GitHub's id once, here.
	Login string `json:"login,omitempty"`
	// Writers, true, names everyone GitHub says may write the workspace's repository,
	// each proved when they use it.
	Writers bool `json:"writers,omitempty"`
	// Role is viewer (the workspace and its previews) or collaborator (a terminal
	// too, which drives its agent on the owner's sign-in).
	Role string `json:"role"`
	// AcknowledgeOwnerAccess, true, is the owner's acknowledgement of what a collaborator
	// reaches (workspace.ShareNotice), which a collaborator share requires; a viewer's
	// needs none.
	AcknowledgeOwnerAccess bool `json:"acknowledge_owner_access,omitempty"`
}

// ShareResponse is a share made, changed or revoked.
type ShareResponse struct {
	Workspace string         `json:"workspace"`
	Share     WorkspaceShare `json:"share"`
	// Revoked says the share was revoked; a share made or changed is false.
	Revoked bool `json:"revoked"`
	// Notice is what a share means for its owner, said at every share made or changed:
	// a collaborator drives their agent on their sign-in, can read and write their home and
	// read the workspace's secrets, and what they leave there outlives revoking them.
	Notice string `json:"notice,omitempty"`
}

// CreateWorkspaceRequest asks for a workspace.
type CreateWorkspaceRequest struct {
	// Repository is owner/name, a repository the deployment serves and its owner's
	// workspaces App reaches; required but with Resume, where empty is the conversation's
	// own workspace's repository.
	Repository string `json:"repository,omitempty"`
	// Name is a lowercase DNS label, unique among the owner's open workspaces.
	Name string `json:"name"`
	// Golden is the golden to restore from; empty is the newest published golden of
	// the repository.
	Golden string `json:"golden,omitempty"`
	// Ref is the branch, tag or whole commit its checkout is cloned at (#1150); empty is
	// the repository's default branch. A branch is checked out as a local branch
	// tracking origin's, and a tag or a commit leaves HEAD detached.
	Ref string `json:"ref,omitempty"`
	// Resume is a conversation of the asker's, by its id, that the new workspace's agent
	// resumes rather than beginning a new one (#1037); none of their open workspaces may
	// still hold it. An empty repository is the one its workspace was of, and an empty
	// ref the branch that workspace's guest last said its checkout was on.
	// Given empty, it is refused: an unset variable is never a new conversation.
	Resume *string `json:"resume,omitempty"`
	// AcceptUnsettled resumes a conversation whose workspace was stopped before its home was
	// written back, whose latest turns may be missing from the home (#1316): without it, such
	// a resume is refused, saying why.
	AcceptUnsettled bool `json:"accept_unsettled,omitempty"`
}

// ForkWorkspaceRequest asks for a fork of a running workspace.
type ForkWorkspaceRequest struct {
	Name string `json:"name"`
	// Branch is the fork's new branch; empty is billet/<name>.
	Branch string `json:"branch,omitempty"`
}
