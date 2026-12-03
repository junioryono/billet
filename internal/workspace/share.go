package workspace

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/junioryono/billet/internal/config"
)

// A WORKSPACE SHARED (#1322): its owner lets named people, or everyone GitHub says may
// write its repository, reach it at a role. A share grants nothing on its own: whoever
// it names is proved again through the repository's workspaces App at every use, and
// what it lets them do is closed here. The decision and its proofs are internal/api's,
// the rows and every write internal/alloc's.

// Role is what a share lets its grantee do. The vocabulary is closed in Go, for the
// reason migration 35 gives.
type Role string

const (
	// RoleViewer sees the workspace and opens its previews.
	RoleViewer Role = "viewer"
	// RoleCollaborator also attaches a terminal in it, which is how its agent is driven.
	RoleCollaborator Role = "collaborator"
)

// BasisOwner is the basis a workspace's owner reaches it on, beside the roles a share
// gives: never a share's role.
const BasisOwner = "owner"

// ErrBadRole is a role that is not viewer or collaborator.
var ErrBadRole = errors.New("workspace: a share's role is viewer or collaborator")

// CheckRole refuses anything but a role this package names.
func CheckRole(r Role) error {
	switch r {
	case RoleViewer, RoleCollaborator:
		return nil
	}

	return fmt.Errorf("%w, and %q is not", ErrBadRole, bounded(string(r)))
}

// Action is what a grantee asks to do with a workspace.
type Action string

const (
	// ActionView is seeing a workspace and opening its previews.
	ActionView Action = "view"
	// ActionAttach is a terminal in it.
	ActionAttach Action = "attach"
)

// Permits says r lets its grantee do a. Nothing is a yes by default: an unknown role or
// action permits nothing.
func (r Role) Permits(a Action) bool {
	switch r {
	case RoleCollaborator:
		return a == ActionView || a == ActionAttach
	case RoleViewer:
		return a == ActionView
	}

	return false
}

// GranteeKind is whom a share names: one person by GitHub's id, or everyone GitHub says
// may write the workspace's repository.
type GranteeKind string

const (
	// GranteePerson is one person, by GitHub's id for them.
	GranteePerson GranteeKind = "person"
	// GranteeWriters is everyone GitHub says may write the repository, each proved at use.
	GranteeWriters GranteeKind = "writers"
)

// MaxShares bounds the shares one workspace holds, the writers share included.
const MaxShares = 32

// Share is one share of a workspace as the ledger holds it. GrantID names the grant, made
// when it was granted and kept by a change of role; GranteeID and GranteeLogin are a
// person's, GitHub's id and the login it resolved from when the share was made; both are
// zero for the writers share.
type Share struct {
	WorkspaceID  string
	GrantID      string
	Kind         GranteeKind
	GranteeID    int64
	GranteeLogin string
	Role         Role
	GrantedByID  int64
	GrantedBy    string
	GrantedAt    string
	UpdatedAt    string
}

// Shared is what a workspace's shares give one person, before anything is proved: the
// role a share naming them gives, and the role the writers share gives anyone GitHub
// says may write. Each is empty when there is none. NamedAt and WritersAt name each
// share's grant, which a change of role keeps and a revocation followed by a new grant
// does not: they tell a share that stood all along from one revoked and granted again.
type Shared struct {
	Named     Role
	Writers   Role
	NamedAt   string
	WritersAt string
}

// SharedWith is what shares give person, a GitHub id: nothing for an id that is not
// positive, which names nobody.
func SharedWith(shares []Share, person int64) Shared {
	var s Shared

	if person <= 0 {
		return s
	}

	for i := range shares {
		switch sh := &shares[i]; {
		case sh.Kind == GranteePerson && sh.GranteeID == person:
			s.Named, s.NamedAt = sh.Role, sh.GrantID
		case sh.Kind == GranteeWriters:
			s.Writers, s.WritersAt = sh.Role, sh.GrantID
		}
	}

	return s
}

// Still says the share of kind that gave person their access, its grant version, still
// stands and still lets them do act: the same grant, its role perhaps changed since, never
// one revoked and granted again in between. A collaborator's role changed to viewer no
// longer lets them attach, and so ends their terminal while their preview stands.
func (s Shared) Still(kind GranteeKind, version string, act Action) bool {
	switch kind {
	case GranteePerson:
		return s.NamedAt == version && s.Named.Permits(act)
	case GranteeWriters:
		return s.WritersAt == version && s.Writers.Permits(act)
	}

	return false
}

// ShareNotice is what an owner is told whenever they share a workspace: a collaborator
// reaches the guest as its user, where the owner's home, secrets and repository token are,
// and what they leave there outlives revoking them.
const ShareNotice = "A collaborator drives your agent on your sign-in, can read and write your home, and can " +
	"read every secret this workspace receives; what they run or leave there keeps running after you revoke " +
	"them. Their terminal runs as this workspace's user, beside your home, your secrets and your repository " +
	"token. After revoking a collaborator, remove the workspace, or suspend and resume it, and review your " +
	"home's agent settings and shell startup files. Share as viewer to let someone see the workspace and its " +
	"previews and nothing more."

// AgentSessionDoc is where claude.ai's sharing of an agent's own session is described; a
// workspace's agent runs as a Remote Control session titled with its name. billet's share
// is what governs the VM.
const AgentSessionDoc = "https://code.claude.com/docs/en/share-sessions"

// ErrBadGitHubID is a GitHub id that is not a positive decimal number as GitHub writes one.
var ErrBadGitHubID = errors.New("workspace: a GitHub id is a positive decimal number, written without leading zeros")

// ParseGitHubID is a GitHub id as a person or a query writes it: a positive decimal number,
// with no sign, no leading zero and no base prefix, so one id is never read as another.
func ParseGitHubID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != s {
		return 0, fmt.Errorf("%w, and %q is not", ErrBadGitHubID, bounded(s))
	}

	return id, nil
}

// CheckGranteeLogin refuses a login GitHub could not name, by the rule an owner's is
// held to.
func CheckGranteeLogin(login string) error {
	if err := config.CheckOrg(login); err != nil {
		return fmt.Errorf("workspace: a grantee's login: %w", err)
	}

	return nil
}
