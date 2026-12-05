package agentguest

// A HOME'S PERSISTED DIRECTORIES (#1339): each entry of server.workspaces.homes.persist is a
// directory under the workspace account's ~, kept in the owner's home at
// <home>/persist/<entry> and linked from ~/<entry>, so a tool's sign-in there (AWS CLI v2's
// SSO cache at ~/.aws/sso) reaches every workspace of the owner. RUN AS THE ACCOUNT, NEVER
// ROOT, after the receiver mounted the home and before anything of the owner's starts:
// nothing it makes in the account's own ~ is root's, and nothing root does follows a link
// the account could have planted.

// PersistOutcome is what became of one persisted directory, its reason one of a closed set.
type PersistOutcome struct {
	Entry string
	// Reason is PersistLinked, or why the entry is not persisted.
	Reason string
}

// The reasons an entry is, or is not, persisted.
const (
	// PersistLinked is ~/<entry> a link to the home's directory, made now or before.
	PersistLinked = "linked"
	// PersistExists is something at ~/<entry> already, a file, a directory or a link to
	// anywhere but the home's directory, which is kept, never replaced: a sign-in made in
	// this workspace before the start stays its own.
	PersistExists = "exists"
	// PersistLinkInPath is a component of the path, in ~ or in the home, that is a link, not
	// a directory, or another mount: nothing is followed, made or crossed through it.
	PersistLinkInPath = "link_in_path"
	// PersistFailed is anything else that failed, such as a directory that could not be
	// made, or the home's directory for the entry held to other modes than 0700 and not
	// the account's to change.
	PersistFailed = "failed"
)

// Persisted reports whether o is an entry linked into the home.
func (o PersistOutcome) Persisted() bool { return o.Reason == PersistLinked }
