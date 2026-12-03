package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// A workspace's repository token (ADR-017, #512): minted by the target's workspaces
// App, for one repository, only after GitHub says the workspace's owner may write to
// it. The App alone entitles no one: an installation covering a repository says
// nothing about who may use it, so every mint and every renewal proves the owner
// first, and could-not-tell refuses.
//
// EVERYTHING BY ID. A repository is named by owner/name once, when a workspace is
// created or a golden is built, and read by GitHub's id from then on: a name can be
// renamed and given to another repository, and a login renamed and given to another
// user, and a proof that followed either would be about someone else.

var (
	// ErrNoWriteAccess is GitHub's answer that the owner may not write to the
	// repository: their permission is read, none or anything but admin and write,
	// the repository is archived, or GitHub knows no such user.
	ErrNoWriteAccess = errors.New("github: the workspace's owner may not write to the repository")
	// ErrNotCovered is a repository the workspaces App's installation does not
	// reach. GitHub answers 404 both for a repository outside the installation's
	// selection and for one that does not exist, so this says only that.
	ErrNotCovered = errors.New("github: the workspaces App's installation does not reach the repository " +
		"(GitHub answers 404 both for one outside its selection and for one that does not exist)")
	// ErrOutsideTarget is a repository the target does not serve: another owner,
	// or for a repository target any repository but its own.
	ErrOutsideTarget = errors.New("github: the repository is not inside the workspaces App's target")
	// ErrScopeMismatch is a mint GitHub answered with a token whose grant is not the one
	// asked: another repository or more than one, a selection other than selected, or
	// permissions other than those asked (a workspace's two, a golden build's one). It is
	// could-not-tell too (Undecided), since the owner's access was just proved; but it is
	// the installation's configuration, not a passing fault, so a caller backs off rather
	// than asking again at once (#1001).
	ErrScopeMismatch = errors.New("github: GitHub minted a token reaching other than the one repository and " +
		"the permissions asked (check the workspaces App installation's repository selection)")
	// ErrNotAdmin is GitHub's answer that the user is not an admin of the
	// repository: their base role is write, read, none or anything but admin
	// (maintain is answered as write, and never proves).
	ErrNotAdmin = errors.New("github: the user is not an admin of the repository")
	// ErrNoReadAccess is GitHub's answer that the user may not read the repository:
	// their base role is none, or GitHub knows no such person (#1322).
	ErrNoReadAccess = errors.New("github: the user may not read the repository")
	// ErrNoSuchPerson is GitHub's answer that no person holds the id: no such user, or an
	// account that is not a person. It says nothing of one repository, and a caller keeping
	// GitHub's word drops all it held of that person. It travels beside ErrNoWriteAccess or
	// ErrNoReadAccess, whichever proof asked.
	ErrNoSuchPerson = errors.New("github: no person holds that id")
)

// RepositoryTokenRenewal is how long before its expiry a repository token is
// replaced: GitHub's tokens last an hour, so a renewal has twenty minutes to prove
// the owner again and reach the guest before the old one stops working.
const RepositoryTokenRenewal = 20 * time.Minute

// repositoryTokenLife bounds the expiry a mint's answer may state: GitHub's hour and
// the clock skew tolerated between it and this host.
const (
	repositoryTokenLife = time.Hour
	repositoryTokenSkew = 5 * time.Minute
)

// revokeBound is how long a revocation billet starts itself is given, on a context
// of its own: a refused token is ended even when the caller has given up.
const revokeBound = 10 * time.Second

// revokeConcurrency is how many revocations of one refused answer run at once.
const revokeConcurrency = 4

// mintedPermissions is what a repository token is asked for, and with
// `metadata: read`, which GitHub may add, all it may hold.
var mintedPermissions = map[string]string{"contents": "write", "pull_requests": "write"}

// RepositoryRef is a repository as GitHub names it: its id, the account that owns
// it, and its owner/name now.
type RepositoryRef struct {
	ID       int64
	OwnerID  int64
	FullName string
}

// WorkspaceRequest is whose workspace a token is for and the repository it reaches,
// all by GitHub's ids, with the repository's name as the workspace records it.
type WorkspaceRequest struct {
	// Repository is owner/name, as the workspace was created for.
	Repository string
	// RepositoryID is GitHub's id for it, read when the workspace was created.
	RepositoryID int64
	// OrgID is the repository owner's account id, which the workspace's
	// organisation must be.
	OrgID int64
	// UserID is the workspace owner's user id.
	UserID int64
}

// WriteProof is what GitHub answered that proved the owner may write.
type WriteProof struct {
	RepositoryID int64
	// Repository is the repository's canonical owner/name, as GitHub spells it.
	Repository string
	OrgID      int64
	UserID     int64
	// Login is the owner's login at the moment of the proof.
	Login string
	// Permission is GitHub's base role for the owner: admin or write.
	Permission string
}

// RepositoryToken is one workspace's installation token: one repository,
// `contents: write` and `pull_requests: write`, an hour at most. Every rendering is
// redacted; Bearer is the one way to the credential.
type RepositoryToken struct {
	token        Token
	RepositoryID int64
	// Repository is the canonical owner/name the token reaches.
	Repository string
}

// NewRepositoryToken is a repository token from its parts, for a stand-in of the mint:
// Mint is the one way a deployment comes by one.
func NewRepositoryToken(bearer string, expiresAt time.Time, repositoryID int64, repository string) RepositoryToken {
	return RepositoryToken{token: NewToken(bearer, expiresAt, mintedPermissions),
		RepositoryID: repositoryID, Repository: repository}
}

// Bearer is the credential, for the guest's metadata alone.
func (t RepositoryToken) Bearer() string { return t.token.Bearer() }

// Permissions are the permissions GitHub's answer said the token holds.
func (t RepositoryToken) Permissions() map[string]string { return t.token.Permissions() }

// ExpiresAt is when GitHub stops accepting it.
func (t RepositoryToken) ExpiresAt() time.Time { return t.token.ExpiresAt() }

// RenewBy is when the token is to be replaced by a new mint, which proves the owner
// again.
func (t RepositoryToken) RenewBy() time.Time { return t.token.ExpiresAt().Add(-RepositoryTokenRenewal) }

func (t RepositoryToken) redacted() string {
	return "github.RepositoryToken{repository:" + strconv.Quote(t.Repository) + " id:" +
		strconv.FormatInt(t.RepositoryID, 10) + " expires:" + t.token.ExpiresAt().UTC().Format(time.RFC3339) +
		" token:[redacted]}"
}

// String redacts the token.
func (t RepositoryToken) String() string { return t.redacted() }

// GoString covers %#v.
func (t RepositoryToken) GoString() string { return t.redacted() }

// Format makes every verb safe.
func (t RepositoryToken) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, t.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps the token out of anything that serializes it.
func (t RepositoryToken) MarshalJSON() ([]byte, error) { return json.Marshal(t.redacted()) }

// LogValue is the slog-safe rendering.
func (t RepositoryToken) LogValue() slog.Value { return slog.StringValue(t.redacted()) }

// WorkspaceTokens is a target's workspaces App: it proves a workspace's owner may
// write to a repository, and mints that workspace's token.
//
// A HANDLE ON ONE STATE, so its rendering methods sit on a value receiver.
type WorkspaceTokens struct{ *workspaceTokensState }

type workspaceTokensState struct {
	client         *http.Client
	request        time.Duration
	base           string
	target         Target
	appID          int64
	installationID int64
	key            AppKey
	// proof mints the token the proof reads with: `metadata: read` alone, cached
	// while it has a minute left, and never handed to anyone.
	proof appKeyTokens
	now   func() time.Time
}

// newWorkspacesHTTPClient is the bounded client every workspaces request is made on.
// A REDIRECT IS AN ANSWER, NEVER FOLLOWED: a renamed repository answers 301 to a
// read by name, and following it would prove access to a repository nobody named.
func newWorkspacesHTTPClient() *http.Client {
	client := newPolicyHTTPClient(defaultPolicyBounds)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return client
}

// NewWorkspaceTokensAt is a target's workspaces App on the REST API at base; empty
// is the real GitHub. It holds key and reads nothing until it is asked.
func NewWorkspaceTokensAt(base string, target Target, appID, installationID int64, key AppKey) WorkspaceTokens {
	if base == "" {
		base = apiBase
	}

	client := newWorkspacesHTTPClient()

	return WorkspaceTokens{&workspaceTokensState{
		client: client, request: defaultPolicyBounds.request, base: base, target: target, appID: appID,
		installationID: installationID, key: AppKey(append([]byte(nil), key...)),
		proof: newAppKeyTokens(client, defaultPolicyBounds.request, base, appID, installationID, key,
			TokenScope{Permissions: map[string]string{"metadata": "read"}}),
		now: time.Now,
	}}
}

// ResolveRepository names a repository by GitHub's id, read by its owner/name
// through the installation: what a golden build and a new workspace record, and
// every proof after reads by. It proves nothing about anyone's access.
func (w WorkspaceTokens) ResolveRepository(ctx context.Context, repository string) (RepositoryRef, error) {
	owner, name, err := w.inScope(repository)
	if err != nil {
		return RepositoryRef{}, err
	}

	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repos/%s/%s", w.base, urlPathEscape(owner),
		urlPathEscape(name)), repository)
	if err != nil {
		return RepositoryRef{}, err
	}

	return RepositoryRef{ID: repo.ID, OwnerID: repo.Owner.ID, FullName: repo.FullName}, nil
}

// ResolveWorkspaceRequest names a new workspace's owner and organisation by GitHub's
// ids, read once through the installation: the repository to its id and its owner's
// account id, and the owner's login to its user id. A workspace is recorded with
// these, and every proof after (ProveWriteAccess, Mint) asks by them.
func (w WorkspaceTokens) ResolveWorkspaceRequest(ctx context.Context, repository, ownerLogin string,
) (WorkspaceRequest, error) {
	ref, err := w.ResolveRepository(ctx, repository)
	if err != nil {
		return WorkspaceRequest{}, err
	}

	if ownerLogin == "" || strings.ContainsAny(ownerLogin, "/?#%") {
		return WorkspaceRequest{}, fmt.Errorf("github: %s is not a GitHub login", boundedText(ownerLogin))
	}

	status, body, err := w.get(ctx, w.base+"/users/"+urlPathEscape(ownerLogin), "read the owner by login")
	if err != nil {
		return WorkspaceRequest{}, err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return WorkspaceRequest{}, fmt.Errorf("%w: GitHub knows no user %s", ErrNoWriteAccess, boundedText(ownerLogin))
	default:
		return WorkspaceRequest{}, notAnswered("read user "+boundedText(ownerLogin), status, body)
	}

	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &user); err != nil || user.ID <= 0 || !strings.EqualFold(user.Login, ownerLogin) {
		return WorkspaceRequest{}, fmt.Errorf("%w: GitHub's answer for user %s was not that user", errNoAnswer,
			boundedText(ownerLogin))
	}

	return WorkspaceRequest{Repository: repository, RepositoryID: ref.ID, OrgID: ref.OwnerID, UserID: user.ID}, nil
}

// ProveWriteAccess asks GitHub whether the request's owner may write to its
// repository, through the workspaces App's installation, and answers how it knows.
//
// Every read is by id, and each answer carries the id it is about, so a rename of
// the repository or the login between two of them is caught. A refusal is
// ErrNoWriteAccess, ErrNotCovered or ErrOutsideTarget; GitHub unable to answer, or
// answering for something else, is an error Undecided reads as could-not-tell,
// which a caller refuses on just the same.
func (w WorkspaceTokens) ProveWriteAccess(ctx context.Context, req WorkspaceRequest) (WriteProof, error) {
	if err := w.inTarget(req); err != nil {
		return WriteProof{}, err
	}

	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, req.RepositoryID), req.Repository)
	if err != nil {
		return WriteProof{}, err
	}

	switch {
	case repo.ID != req.RepositoryID:
		return WriteProof{}, fmt.Errorf("%w: GitHub answered for repository %d, not %d", errNoAnswer, repo.ID,
			req.RepositoryID)
	case repo.Owner.ID != req.OrgID:
		return WriteProof{}, fmt.Errorf("%w: %s belongs to account %d, not the workspace's organisation %d",
			ErrOutsideTarget, repo.FullName, repo.Owner.ID, req.OrgID)
	case *repo.Archived:
		return WriteProof{}, fmt.Errorf("%w: %s is archived, and nothing can be pushed to it",
			ErrNoWriteAccess, repo.FullName)
	}

	login, err := w.login(ctx, req.UserID)
	if err != nil {
		return WriteProof{}, err
	}

	permission, err := w.permission(ctx, req.RepositoryID, login, req.UserID)
	if err != nil {
		return WriteProof{}, err
	}

	return WriteProof{RepositoryID: repo.ID, Repository: repo.FullName, OrgID: req.OrgID, UserID: req.UserID,
		Login: login, Permission: permission}, nil
}

// AdminProof is what GitHub answered that proved a user an admin of a repository.
type AdminProof struct {
	RepositoryID int64
	// Repository is the repository's canonical owner/name, as GitHub spells it.
	Repository string
	OrgID      int64
	UserID     int64
	// Login is the user's login at the moment of the proof.
	Login string
}

// ProveRepositoryAdmin asks GitHub whether the request's user is an admin of its
// repository, through the workspaces App's installation, by ids: the repository
// read by its id, the login by the user's id, and the collaborator permission by the
// repository's id with the answer's user id compared (the workspace secrets record,
// measured 2026-11-30). Only a base role of admin proves. A refusal is ErrNotAdmin,
// ErrNoWriteAccess (no such user, or an account that is not a person), ErrNotCovered
// or ErrOutsideTarget; could-not-tell is an error Undecided answers true for.
func (w WorkspaceTokens) ProveRepositoryAdmin(ctx context.Context, req WorkspaceRequest) (AdminProof, error) {
	if err := w.inTarget(req); err != nil {
		return AdminProof{}, err
	}

	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, req.RepositoryID), req.Repository)
	if err != nil {
		return AdminProof{}, err
	}

	switch {
	case repo.ID != req.RepositoryID:
		return AdminProof{}, fmt.Errorf("%w: GitHub answered for repository %d, not %d", errNoAnswer, repo.ID,
			req.RepositoryID)
	case repo.Owner.ID != req.OrgID:
		return AdminProof{}, fmt.Errorf("%w: %s belongs to account %d, not organisation %d", ErrOutsideTarget,
			repo.FullName, repo.Owner.ID, req.OrgID)
	}

	login, err := w.login(ctx, req.UserID)
	if err != nil {
		return AdminProof{}, err
	}

	role, err := w.readRole(ctx, req.RepositoryID, login, req.UserID)
	if err != nil {
		return AdminProof{}, err
	}

	// ADMIN ALONE, and its flags agreeing: a role whose push flag disagrees with
	// whether it writes, or whose admin flag disagrees with whether it is admin, or a
	// flag present as anything but true or false (null included), says nothing
	// either way.
	admin := role.permission == "admin"
	writes := admin || role.permission == "write"

	adminFlag, adminOK := flagOf(role.rawAdmin)
	pushFlag, pushOK := flagOf(role.rawPush)
	pullFlag, pullOK := flagOf(role.rawPull)
	maintainFlag, maintainOK := flagOf(role.rawMaintain)
	triageFlag, triageOK := flagOf(role.rawTriage)

	switch {
	case !slices.Contains([]string{"admin", "write", "read", "none"}, role.permission):
		return AdminProof{}, fmt.Errorf("%w: user %d's role is none the record measured", errNoAnswer, req.UserID)
	case role.nullPermissions:
		return AdminProof{}, fmt.Errorf("%w: user %d's permissions are null", errNoAnswer, req.UserID)
	case !adminOK || !pushOK || !pullOK || !maintainOK || !triageOK:
		return AdminProof{}, fmt.Errorf("%w: user %d's flags are not booleans", errNoAnswer, req.UserID)
	case adminFlag != nil && *adminFlag != admin:
		return AdminProof{}, fmt.Errorf("%w: user %d's role and its admin flag disagree", errNoAnswer, req.UserID)
	case pullFlag != nil && *pullFlag != (role.permission != "none"):
		return AdminProof{}, fmt.Errorf("%w: user %d's role reads nothing", errNoAnswer, req.UserID)
	case pushFlag != nil && *pushFlag != writes:
		return AdminProof{}, fmt.Errorf("%w: user %d's role and its push flag disagree", errNoAnswer, req.UserID)
	// MAINTAIN IS ANSWERED AS WRITE, TRIAGE AS READ: an admin holds both and a writer
	// triage, so a flag the role cannot have, or a role without one it has, says
	// nothing.
	case maintainFlag != nil && (*maintainFlag && !writes || !*maintainFlag && admin),
		triageFlag != nil && (*triageFlag && role.permission == "none" || !*triageFlag && writes):
		return AdminProof{}, fmt.Errorf("%w: user %d's role and its maintain or triage flag disagree", errNoAnswer,
			req.UserID)
	case !admin:
		return AdminProof{}, fmt.Errorf("%w: user %d is not an admin of repository %d", ErrNotAdmin, req.UserID,
			req.RepositoryID)
	}

	return AdminProof{RepositoryID: repo.ID, Repository: repo.FullName, OrgID: req.OrgID, UserID: req.UserID,
		Login: login}, nil
}

// ReadProof is what GitHub answered that proved a user may read a repository.
type ReadProof struct {
	RepositoryID int64
	UserID       int64
	Login        string
	// Permission is the user's base role: admin, write or read.
	Permission string
}

// ProveReadAccess asks GitHub whether the request's user may read its repository,
// through the workspaces App's installation, by ids, as ProveRepositoryAdmin asks: the
// repository read by its id, the login by the user's id, and the collaborator
// permission by the repository's id with the answer's user id compared. A base role of
// admin, write or read proves, its flags agreeing; none refuses (a stranger to a private
// repository is answered none, not 404, the workspaces App record measured 2026-11-30,
// and the four roles are those the workspace secrets record measured the same day). A
// refusal is ErrNoReadAccess, ErrNotCovered or ErrOutsideTarget; a role none of the
// records measured, or flags that disagree, is could-not-tell (#1322).
func (w WorkspaceTokens) ProveReadAccess(ctx context.Context, req WorkspaceRequest) (ReadProof, error) {
	return w.proveGrantee(ctx, req, false)
}

// ProveGranteeWrite asks GitHub whether a person a workspace is shared with may write its
// repository (#1322), as ProveReadAccess asks and held to the same agreement of role and
// flags: admin or write proves, read and none refuse as ErrNoWriteAccess, an archived
// repository refuses, and a role none of the records measured, or flags that disagree,
// are could-not-tell. An owner's write proof (ProveWriteAccess) reads the push flag
// alone; a grantee's terminal is held to every flag.
func (w WorkspaceTokens) ProveGranteeWrite(ctx context.Context, req WorkspaceRequest) (ReadProof, error) {
	return w.proveGrantee(ctx, req, true)
}

// proveGrantee is ProveReadAccess, or with write ProveGranteeWrite.
func (w WorkspaceTokens) proveGrantee(ctx context.Context, req WorkspaceRequest, write bool) (ReadProof, error) {
	refusal := ErrNoReadAccess
	if write {
		refusal = ErrNoWriteAccess
	}

	if err := w.inTarget(req); err != nil {
		return ReadProof{}, err
	}

	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, req.RepositoryID), req.Repository)
	if err != nil {
		return ReadProof{}, err
	}

	switch {
	case repo.ID != req.RepositoryID:
		return ReadProof{}, fmt.Errorf("%w: GitHub answered for repository %d, not %d", errNoAnswer, repo.ID,
			req.RepositoryID)
	case repo.Owner.ID != req.OrgID:
		return ReadProof{}, fmt.Errorf("%w: %s belongs to account %d, not organisation %d", ErrOutsideTarget,
			repo.FullName, repo.Owner.ID, req.OrgID)
	case write && *repo.Archived:
		return ReadProof{}, fmt.Errorf("%w: %s is archived, and nothing can be pushed to it", ErrNoWriteAccess,
			repo.FullName)
	}

	login, err := w.login(ctx, req.UserID)
	if errors.Is(err, ErrNoWriteAccess) {
		// NO SUCH USER, OR AN ACCOUNT THAT IS NOT A PERSON, reads nothing either, whichever
		// proof asked: a caller keeping GitHub's word drops their reading and their writing.
		return ReadProof{}, fmt.Errorf("%w: %w: %w", refusal, ErrNoReadAccess, err)
	}
	if err != nil {
		return ReadProof{}, err
	}

	role, err := w.readRole(ctx, req.RepositoryID, login, req.UserID)
	if err != nil {
		return ReadProof{}, err
	}

	if err := roleAgrees(role, req.UserID); err != nil {
		return ReadProof{}, err
	}

	switch {
	case role.permission == "none":
		// NO ROLE READS NOTHING EITHER, which a write proof says too: a caller keeping
		// GitHub's word drops what it held of their reading as well as their writing.
		return ReadProof{}, fmt.Errorf("%w: %w: user %d holds no role on repository %d", refusal, ErrNoReadAccess,
			req.UserID, req.RepositoryID)
	case write && role.permission != "admin" && role.permission != "write":
		return ReadProof{}, fmt.Errorf("%w: user %d does not hold admin or write on repository %d", ErrNoWriteAccess,
			req.UserID, req.RepositoryID)
	}

	return ReadProof{RepositoryID: repo.ID, UserID: req.UserID, Login: login, Permission: role.permission}, nil
}

// roleAgrees is nil for a role the records measured whose flags agree with it, and
// could-not-tell for anything else: a role none measured, permissions written as null,
// a flag present as anything but true or false, or a flag the role cannot have.
func roleAgrees(role repositoryRole, userID int64) error {
	admin := role.permission == "admin"
	writes := admin || role.permission == "write"

	adminFlag, adminOK := flagOf(role.rawAdmin)
	pushFlag, pushOK := flagOf(role.rawPush)
	pullFlag, pullOK := flagOf(role.rawPull)
	maintainFlag, maintainOK := flagOf(role.rawMaintain)
	triageFlag, triageOK := flagOf(role.rawTriage)

	switch {
	case !slices.Contains([]string{"admin", "write", "read", "none"}, role.permission):
		return fmt.Errorf("%w: user %d's role is none the record measured", errNoAnswer, userID)
	case role.nullPermissions:
		return fmt.Errorf("%w: user %d's permissions are null", errNoAnswer, userID)
	case !adminOK || !pushOK || !pullOK || !maintainOK || !triageOK:
		return fmt.Errorf("%w: user %d's flags are not booleans", errNoAnswer, userID)
	case adminFlag != nil && *adminFlag != admin:
		return fmt.Errorf("%w: user %d's role and its admin flag disagree", errNoAnswer, userID)
	case pullFlag != nil && *pullFlag != (role.permission != "none"):
		return fmt.Errorf("%w: user %d's role and its pull flag disagree", errNoAnswer, userID)
	case pushFlag != nil && *pushFlag != writes:
		return fmt.Errorf("%w: user %d's role and its push flag disagree", errNoAnswer, userID)
	case maintainFlag != nil && (*maintainFlag && !writes || !*maintainFlag && admin),
		triageFlag != nil && (*triageFlag && role.permission == "none" || !*triageFlag && writes):
		return fmt.Errorf("%w: user %d's role and its maintain or triage flag disagree", errNoAnswer, userID)
	}

	return nil
}

// Mint proves the owner may write and then mints the workspace's token, for the one
// repository the proof read and the two permissions a workspace needs. There is no
// mint without a proof: a renewal is a Mint too.
//
// GitHub's answer is checked before the token is handed out, and a token whose
// answer is anything but what was asked is revoked and refused.
func (w WorkspaceTokens) Mint(ctx context.Context, req WorkspaceRequest) (RepositoryToken, error) {
	proof, err := w.ProveWriteAccess(ctx, req)
	if err != nil {
		return RepositoryToken{}, err
	}

	return w.mint(ctx, proof.RepositoryID, proof.Repository, mintedPermissions)
}

// mint mints a token for the one repository by its id, named repository, carrying asked
// and nothing else, and checks GitHub's answer before it is handed out: a token whose
// answer is anything but what was asked is revoked and refused. The caller has proved
// whatever entitles the token.
func (w WorkspaceTokens) mint(ctx context.Context, repositoryID int64, repository string, asked map[string]string,
) (RepositoryToken, error) {
	jwt, err := SignAppJWT(w.appID, w.key, w.now())
	if err != nil {
		return RepositoryToken{}, err
	}

	// REMEMBERED WHERE THE PROOF'S READS LOOK, so an answer to one of them that
	// echoes this JWT is not read either.
	w.proof.rememberJWT(jwt)

	body, err := json.Marshal(struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}{[]int64{repositoryID}, asked})
	if err != nil {
		return RepositoryToken{}, fmt.Errorf("github: encode the token's scope: %w", err)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", w.base, w.installationID)

	status, header, answer, exchanged := exchange(ctx, w.client, w.request, http.MethodPost, endpoint, jwt, body)
	if exchanged != nil && status == 0 {
		return RepositoryToken{}, fmt.Errorf("github: mint %s's token: %w", repository, exchanged)
	}

	// EVERY TOKEN IN THE ANSWER FIRST, read as the bytes are decoded and whatever the
	// status, so a refusal of anything else can still revoke them: a field of the
	// wrong type, or a body cut short or broken off, fails a whole decode, and a token
	// nobody revokes is a write credential alive for an hour.
	// NO APP CREDENTIAL IS EVER A CANDIDATE, neither handed out nor sent to be
	// revoked: a JWT, by its form, whichever handle or process signed it, and every
	// credential the proof's source sent or was issued while GitHub could accept it,
	// its installation-wide tokens among them, however the cache has turned since.
	sent := w.proof.sent()

	found, complete := tokensOf(answer, jwt)
	// COMPARED AS IT WOULD REACH GITHUB: a header value is sent with its surrounding
	// whitespace trimmed, so a candidate that is a protected credential padded with it
	// would otherwise authenticate a revocation as that credential.
	candidates := slices.DeleteFunc(found, func(c string) bool {
		return isJWT(c) || slices.ContainsFunc(sent, func(s string) bool {
			return s == c || strings.TrimSpace(s) == strings.TrimSpace(c)
		})
	})
	credentialEcho := carriesAny(answer, sent)

	// AN ERROR PAGE THAT IS NOT JSON is read for a credential byte by byte alone:
	// unscannable, it would otherwise count as carrying one and lose its status.
	if status != http.StatusCreated && !json.Valid(answer) {
		credentialEcho = slices.ContainsFunc(sent, func(c string) bool {
			return c != "" && bytes.Contains(answer, []byte(c))
		})
	}

	// A BODY THAT BROKE OFF WAS NOT READ TO ITS END, whatever the scan of what
	// arrived could say.
	complete = complete && exchanged == nil

	// WHAT GITHUB DID NOT CONFIRM REVOKED is handed back (UnrevokedTokens), so the caller
	// can ask again until it expires: a token refused for its grant may reach more than
	// was asked.
	revoke := func() (string, error) {
		said, left := w.revokeMinted(ctx, status, candidates, complete, repository)
		if len(left) == 0 {
			return said, nil
		}

		return said, &UnrevokedTokens{Tokens: left}
	}

	// A REFUSED ANSWER SAYS NOTHING OF THE OWNER'S ACCESS, which was just proved:
	// could-not-tell, so a renewal never reads it as a reason to end a workspace's.
	refused := func(problem string) error {
		said, left := revoke()
		if left != nil {
			return fmt.Errorf("%w: github: refused GitHub's answer to %s's mint: %s; %s: %w", errNoAnswer,
				repository, problem, said, left)
		}

		return fmt.Errorf("%w: github: refused GitHub's answer to %s's mint: %s; %s", errNoAnswer,
			repository, problem, said)
	}
	refuse := func(problem string) (RepositoryToken, error) { return RepositoryToken{}, refused(problem) }

	// A GRANT OTHER THAN THE ONE ASKED is refused the same way, and says it is the
	// installation's configuration (ErrScopeMismatch), which asking again at once will not
	// change.
	refuseScope := func(problem string) (RepositoryToken, error) {
		return RepositoryToken{}, fmt.Errorf("%w: %w", ErrScopeMismatch, refused(problem))
	}

	switch {
	case exchanged != nil && status == http.StatusCreated && len(candidates) == 0:
		// A 201 WHOSE TOKEN NEVER ARRIVED cannot be revoked by anyone: said, never
		// passed over.
		return RepositoryToken{}, fmt.Errorf("github: mint %s's token: GitHub answered 201 and the token could "+
			"not be read, so it could not be revoked and may live out its hour: %w", repository, exchanged)
	case exchanged != nil:
		return refuse("the answer broke off")
	case status != http.StatusCreated && len(answer) > 0 &&
		(credentialEcho || (json.Valid(answer) && repeatsAKey(answer))):
		// AN ANSWER THAT ECHOES A CREDENTIAL, OR SAYS TWO THINGS, decides nothing:
		// neither a refusal nor a throttle is read from it.
		return refuse(fmt.Sprintf("GitHub answered HTTP %d with a credential in it, or ambiguously", status))
	case status != http.StatusCreated && len(candidates) > 0:
		// A TOKEN IN ANY ANSWER BUT A MINT'S is revoked before the status is read, so no
		// reading of a refusal, a 403 without a reason included, passes over one.
		return refuse(fmt.Sprintf("GitHub answered HTTP %d with a token in it", status))
	case status == http.StatusForbidden && !throttledBy(header) && !saysWhy(answer):
		// A 403 THAT DOES NOT SAY WHAT IT IS, no message and no throttle's headers,
		// is neither a refusal of the App nor a throttle.
		return RepositoryToken{}, fmt.Errorf("%w: github: mint %s's token: HTTP 403 with no reason given",
			errNoAnswer, repository)
	case status != http.StatusCreated:
		// NOTHING OF A REFUSAL IS QUOTED: a mint's answer could carry a token under
		// any spelling. Its status still says whether GitHub could answer.
		// A SUCCESS OR A REDIRECT THAT IS NOT A MINT says nothing either way.
		if status < http.StatusBadRequest {
			return RepositoryToken{}, fmt.Errorf("%w: github: mint %s's token: HTTP %d, which is not a mint",
				errNoAnswer, repository, status)
		}

		return RepositoryToken{}, fmt.Errorf("github: mint %s's token: %w", repository,
			unshownAPIError(status, header, answer, "the answer to a mint is not shown"))
	case credentialEcho:
		return refuse("the answer carried one of the App's credentials, or could not be checked for them")
	case len(candidates) != 1:
		return refuse("the answer carried no one token")
	case repeatsAKey(answer):
		// A KEY WRITTEN TWICE IS TWO ANSWERS, and the decoder below would keep one of
		// them: the grant is ambiguous.
		return refuse("the answer names one of its fields twice")
	}

	tok := RepositoryToken{RepositoryID: repositoryID, Repository: repository,
		token: NewToken(candidates[0], time.Time{}, nil)}

	var out struct {
		Token        string            `json:"token"`
		ExpiresAt    string            `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Selection    *string           `json:"repository_selection"`
		Repositories *[]struct {
			ID       *int64 `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(answer, &out); err != nil || out.Token != candidates[0] {
		return refuse("the answer was not a token")
	}

	expires, parseErr := time.Parse(time.RFC3339, out.ExpiresAt)
	tok.token = NewToken(out.Token, expires, out.Permissions)
	now := w.now()

	// FIXED WORDS ONLY: a value from the answer could carry the token it came with.
	switch {
	case statesAnotherGrant(out.Selection, out.Permissions, out.Repositories, repositoryID, asked):
		// A GRANT STATED AND OTHER THAN THE ONE ASKED is the installation's configuration,
		// checked before anything else the answer gets wrong or leaves out, so it is
		// diagnosed as one and backed off from.
		return refuseScope("it states a grant other than the one repository and the permissions asked")
	case parseErr != nil || !expires.After(now.Add(RepositoryTokenRenewal)) ||
		expires.After(now.Add(repositoryTokenLife+repositoryTokenSkew)):
		// PAST ITS RENEWAL POINT ALREADY is as useless as expired: the loop would
		// replace it at once.
		return refuse("its expiry is not within the hour a token lasts, past its renewal")
	case !validBearer(out.Token):
		// A TOKEN NO GUEST COULD HAND GIT is refused here, revoked, rather than refused by
		// the node after a start was sent for it.
		return refuse("its token is not printable ASCII on one line, at most 4096 bytes")
	case out.Repositories == nil || out.Selection == nil || out.Permissions == nil ||
		len(*out.Repositories) != 1 || (*out.Repositories)[0].ID == nil:
		// AN ANSWER MISSING ITS EVIDENCE is not a grant other than the one asked: refused as
		// could-not-tell, and asked again soon.
		return refuse("it does not say all of what it grants")
	case !strings.EqualFold((*out.Repositories)[0].FullName, repository):
		// RENAMED SINCE THE PROOF: the grant is still the one repository, and the
		// workspace's checkout names it otherwise.
		return refuse("the repository it reaches has been renamed since the proof")
	}

	return tok, nil
}

// validBearer reports whether a minted token is one a guest's credential helper can hand
// git as written: printable ASCII with no space, at most 4096 bytes, the rule the
// guest's document holds (agentauth.RepositoryToken.Validate).
func validBearer(bearer string) bool {
	if bearer == "" || len(bearer) > 4096 {
		return false
	}

	for i := range len(bearer) {
		if bearer[i] < 0x21 || bearer[i] > 0x7e {
			return false
		}
	}

	return true
}

// statesAnotherGrant reports whether a mint's answer states, in a field it gives, a grant
// other than the one asked: a selection other than selected, permissions other than those
// asked, or a repository other than the one, none, or more than one. A field it leaves out
// states nothing; a list it gives empty states no repository.
func statesAnotherGrant(selection *string, permissions map[string]string, repositories *[]struct {
	ID       *int64 `json:"id"`
	FullName string `json:"full_name"`
}, askedID int64, asked map[string]string,
) bool {
	if selection != nil && *selection != "selected" {
		return true
	}

	if permissions != nil && !exactlyAsked(permissions, asked) {
		return true
	}

	if repositories == nil {
		return false
	}

	if len(*repositories) != 1 {
		return true
	}

	for _, r := range *repositories {
		if r.ID != nil && *r.ID != askedID {
			return true
		}
	}

	return false
}

// revokeMinted ends every token a refused mint's answer carried, under one deadline
// on a context the caller's cancellation does not reach, and says what GitHub
// confirmed: a 201 that yielded no token is a token nobody can revoke.
func (w WorkspaceTokens) revokeMinted(ctx context.Context, status int, candidates []string, complete bool,
	repository string,
) (string, []RepositoryToken) {
	unread := ""
	if !complete {
		unread = "; the answer could not be read to its end, so a token in the rest of it may live out its hour"
	}

	if len(candidates) == 0 {
		if status == http.StatusCreated {
			return "GitHub answered 201 and no token could be read from it, so none could be revoked; it " +
				"may live out its hour", nil
		}

		return "no token was found to revoke" + unread, nil
	}

	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeBound)
	defer cancel()

	// A FEW WORKERS OVER A QUEUE, each attempt given its share of what is left of the
	// deadline, so revocations that stall neither hold the rest unasked nor start a
	// goroutine a candidate.
	var (
		unconfirmed atomic.Int32
		queued      atomic.Int32
		wg          sync.WaitGroup
		leftMu      sync.Mutex
		left        []RepositoryToken
	)

	// A TOKEN NOT CONFIRMED REVOKED is kept for its caller, its expiry the latest GitHub
	// could have given it, since the answer that carried it was not believed.
	latest := w.now().Add(repositoryTokenLife + repositoryTokenSkew)
	keep := func(bearer string) {
		leftMu.Lock()
		defer leftMu.Unlock()

		left = append(left, RepositoryToken{token: NewToken(bearer, latest, nil), Repository: repository})
	}

	queued.Store(int32(len(candidates)))
	work := make(chan string)

	for range min(revokeConcurrency, len(candidates)) {
		wg.Go(func() {
			for bearer := range work {
				attempt, done := context.WithTimeout(bounded, attemptShare(bounded, int(queued.Add(-1))+1))
				if revokeAt(attempt, w.client, w.base, RepositoryToken{token: NewToken(bearer, time.Time{}, nil),
					Repository: repository}) != nil {
					unconfirmed.Add(1)
					keep(bearer)
				}

				done()
			}
		})
	}

	// EVERY CANDIDATE NOT HANDED TO A WORKER BEFORE THE DEADLINE is counted, once.
	for sent, bearer := range candidates {
		select {
		case work <- bearer:
			continue
		case <-bounded.Done():
		}

		unconfirmed.Add(int32(len(candidates) - sent))

		for _, unsent := range candidates[sent:] {
			keep(unsent)
		}

		break
	}

	close(work)
	wg.Wait()

	if unconfirmed := unconfirmed.Load(); unconfirmed > 0 {
		return fmt.Sprintf("the revocation of %d of its %d tokens could not be confirmed, so they may live "+
			"out their hour unless revoked again%s", unconfirmed, len(candidates), unread), left
	}

	if unread != "" {
		return "GitHub confirmed it revoked the tokens it found" + unread, nil
	}

	return "GitHub confirmed it revoked", nil
}

// UnrevokedTokens is the tokens a refused mint's answer carried whose revocation GitHub
// did not confirm: alive, perhaps reaching more than was asked, for a caller to revoke
// again (Revoke) until they expire. Each renders redacted, and this names only how many.
type UnrevokedTokens struct {
	Tokens []RepositoryToken
}

func (e *UnrevokedTokens) Error() string {
	return fmt.Sprintf("github: %d tokens a refused mint carried were not confirmed revoked", len(e.Tokens))
}

// attemptShare is one revocation's share of what is left of ctx's deadline, with
// left revocations still to start, a few at a time: never less than a second.
func attemptShare(ctx context.Context, left int) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return revokeBound
	}

	waves := (max(left, 1) + revokeConcurrency - 1) / revokeConcurrency

	return max(time.Until(deadline)/time.Duration(waves), time.Second)
}

// isJWT reports whether value has a JWT's form: three base64url parts, the first a
// JSON object naming its algorithm. An App JWT is never a repository token, whoever
// signed it and whatever any history remembers.
func isJWT(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}

	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}

	var h struct {
		Alg string `json:"alg"`
	}

	return json.Unmarshal(header, &h) == nil && h.Alg != ""
}

// unshownAPIError is GitHub's refusal by its status and whether it was a throttle,
// with none of its text: an answer that came with a credential could quote one.
func unshownAPIError(status int, header http.Header, body []byte, message string) *APIError {
	// HEADERS SAY THROTTLE ONLY ON A STATUS A THROTTLE ANSWERS: the last request a
	// budget allows carries a remaining of zero whatever it was answered.
	throttled := (status == http.StatusForbidden || status == http.StatusTooManyRequests) && throttledBy(header)
	if api, ok := errors.AsType[*APIError](apiError(status, body)); ok {
		throttled = throttled || api.RateLimited
	}

	return &APIError{Status: status, Message: message, RateLimited: throttled}
}

// throttledBy reports whether an answer's headers say it is a throttle: a wait it
// asks for, or a primary budget spent.
func throttledBy(header http.Header) bool {
	return header.Get("Retry-After") != "" || header.Get("X-Ratelimit-Remaining") == "0"
}

// saysWhy reports whether a refusal carries GitHub's error shape, a message saying
// what it is.
func saysWhy(body []byte) bool {
	var e struct {
		Message string `json:"message"`
	}

	return json.Unmarshal(body, &e) == nil && strings.TrimSpace(e.Message) != ""
}

// tokensOf reads every top-level `token` string of a mint's answer, in every
// top-level object it holds, under any spelling encoding/json would also take for it,
// as the bytes are decoded: a body cut short after one, a later field of the wrong
// type, or a second document after the first still yields it. jwt, the request's
// own, is never one. It says too whether it read the body to its end.
func tokensOf(body []byte, jwt string) ([]string, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	// NUMBERS STAY TEXT: one out of a float's range is valid JSON, and must not stop
	// the scan before a later token.
	dec.UseNumber()

	var found []string

	seen := map[string]bool{}

	for {
		open, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return found, true
		}

		if err != nil {
			return found, false
		}

		switch open {
		case json.Delim('{'):
		case json.Delim('['):
			if !skipRest(dec) {
				return found, false
			}

			continue
		default:
			continue
		}

		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return found, false
			}

			name, ok := key.(string)
			if !ok {
				return found, false
			}

			// EVERY VALUE IS CONSUMED WHOLE, a token's included: an object or a list
			// where a token was expected must not leave the scan reading inside it
			// as though it were the top level.
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return found, false
			}

			var bearer string
			if strings.EqualFold(name, "token") && json.Unmarshal(value, &bearer) == nil && bearer != "" &&
				bearer != jwt && !seen[bearer] {
				seen[bearer] = true
				found = append(found, bearer)
			}
		}

		if _, err := dec.Token(); err != nil {
			return found, false
		}
	}
}

// skipRest consumes the rest of a list whose opening the decoder has just read.
func skipRest(dec *json.Decoder) bool {
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return false
		}

		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}

	return true
}

// repeatsAKey reports whether an answer is ambiguous: an object anywhere in it that
// names a field twice, or anything but exactly one document, or a body that cannot
// be read to its end. A typed decode keeps one of two equal keys, so which grant it
// read would be the decoder's choice. Where an object is decoded into a struct
// (structPaths), two names are equal as encoding/json matches field names (Unicode
// simple folding, so the long s is an s); everywhere else, a map's keys are data,
// such as an organisation's custom property names, and only an exact repeat is one.
func repeatsAKey(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	type frame struct {
		seen    map[string]bool // nil for a list
		key     bool            // an object's next token is a key
		path    string          // where the value sits, by folded field names
		folded  bool            // a struct is decoded from this object
		lastKey string          // the folded name of the field being read
	}

	var (
		stack     []*frame
		documents int
	)

	valueDone := func() {
		if len(stack) == 0 {
			documents++
		} else if top := stack[len(stack)-1]; top.seen != nil {
			top.key = true
		}
	}

	childPath := func() string {
		if len(stack) == 0 {
			return ""
		}

		top := stack[len(stack)-1]
		if top.seen == nil {
			return top.path + "[]"
		}

		if top.path == "" {
			return top.lastKey
		}

		return top.path + "." + top.lastKey
	}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return len(stack) != 0 || documents != 1
		}

		if err != nil {
			return true
		}

		if len(stack) > 0 && stack[len(stack)-1].key {
			top := stack[len(stack)-1]

			if tok == json.Delim('}') {
				stack = stack[:len(stack)-1]
				valueDone()

				continue
			}

			name, ok := tok.(string)
			if !ok {
				return true
			}

			seenAs := name
			if top.folded {
				seenAs = foldKey(name)
			}

			if top.seen[seenAs] {
				return true
			}

			top.seen[seenAs] = true
			top.key = false
			top.lastKey = foldKey(name)

			continue
		}

		switch tok {
		case json.Delim('{'):
			path := childPath()
			stack = append(stack, &frame{seen: map[string]bool{}, key: true, path: path, folded: structPaths[path]})
		case json.Delim('['):
			stack = append(stack, &frame{path: childPath()})
		case json.Delim(']'):
			stack = stack[:len(stack)-1]
			valueDone()
		default:
			valueDone()
		}
	}
}

// structPaths are where an answer billet reads is decoded into a struct, by field
// names folded as foldKey folds them: the top of every answer, the repository's
// owner, the permission's user and its flags, each minted repository, and what a
// golden's read decodes.
var structPaths = func() map[string]bool {
	paths := map[string]bool{}
	for _, p := range []string{"", "owner", "user", "user.permissions", "repositories[]",
		// A golden's read (goldenfile.go): a list of refs and what each names, a tag's
		// object, a tree's entries.
		"[]", "[].object", "object", "tree[]"} {
		parts := strings.Split(p, ".")
		for i := range parts {
			parts[i] = foldKey(parts[i])
		}

		paths[strings.Join(parts, ".")] = true
	}

	return paths
}()

// foldKey is name with every letter replaced by the least of its simple-folding
// orbit, so two names encoding/json would match are one key.
func foldKey(name string) string {
	var b strings.Builder

	for _, r := range name {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}

		b.WriteRune(least)
	}

	return b.String()
}

// exactlyAsked reports whether a minted token's permissions are what was asked,
// with or without `metadata: read`.
func exactlyAsked(got, asked map[string]string) bool {
	for name, level := range asked {
		if got[name] != level {
			return false
		}
	}

	for name, level := range got {
		if _, ok := asked[name]; !ok && (name != "metadata" || level != "read") {
			return false
		}
	}

	return true
}

// Revoke ends a repository token at GitHub.
func (w WorkspaceTokens) Revoke(ctx context.Context, tok RepositoryToken) error {
	return revokeAt(ctx, w.client, w.base, tok)
}

// RevokeRepositoryToken ends a repository token at GitHub's API at base (empty is
// the real GitHub), authenticated by the token itself: it needs no App key and no
// target, so a token whose target or key is gone can still be ended.
func RevokeRepositoryToken(ctx context.Context, base string, tok RepositoryToken) error {
	if base == "" {
		base = apiBase
	}

	return revokeAt(ctx, newWorkspacesHTTPClient(), base, tok)
}

// revokeAt is the revocation itself. A token GitHub no longer accepts (401, measured
// 2026-11-30 as the answer to a second revocation) is already ended.
func revokeAt(ctx context.Context, client *http.Client, base string, tok RepositoryToken) error {
	bearer := tok.Bearer()
	if bearer == "" {
		return nil
	}

	status, header, body, err := exchange(ctx, client, defaultPolicyBounds.request, http.MethodDelete,
		base+"/installation/token", bearer, nil)
	if err != nil {
		return fmt.Errorf("github: revoke %s's token: %w", tok.Repository, err)
	}

	switch status {
	case http.StatusNoContent, http.StatusUnauthorized:
		return nil
	default:
		return fmt.Errorf("github: revoke %s's token: %w", tok.Repository,
			unshownAPIError(status, header, body, "the answer to a revocation is not shown"))
	}
}

// inTarget refuses a request this App cannot prove anything about, before GitHub is
// asked: a repository outside the target, or ids that are not GitHub's.
func (w WorkspaceTokens) inTarget(req WorkspaceRequest) error {
	if _, _, err := w.inScope(req.Repository); err != nil {
		return err
	}

	if req.RepositoryID <= 0 || req.OrgID <= 0 || req.UserID <= 0 {
		return errors.New("github: a workspace's repository, organisation and owner are each named by a " +
			"positive GitHub id")
	}

	return nil
}

// inScope refuses a repository that is not owner/name inside the target.
func (w WorkspaceTokens) inScope(repository string) (string, string, error) {
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("github: %s is not a repository as owner/name", boundedText(repository))
	}

	if !strings.EqualFold(owner, w.target.Owner) {
		return "", "", fmt.Errorf("%w: %s is owned by %s, and this App serves %s", ErrOutsideTarget,
			boundedText(repository), boundedText(owner), w.target)
	}

	if w.target.Scope() == ScopeRepository && !strings.EqualFold(name, w.target.Repository) {
		return "", "", fmt.Errorf("%w: this App serves the repository %s alone", ErrOutsideTarget, w.target)
	}

	return owner, name, nil
}

// repositoryRecord is what the proof reads of a repository.
type repositoryRecord struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Archived *bool  `json:"archived"`
	Owner    struct {
		ID int64 `json:"id"`
	} `json:"owner"`
}

// readRepository reads a repository through the installation, by name or by id, and
// refuses an answer that is not the repository the workspace names.
func (w WorkspaceTokens) readRepository(ctx context.Context, endpoint, repository string,
) (repositoryRecord, error) {
	status, body, err := w.get(ctx, endpoint, "read the repository")
	if err != nil {
		return repositoryRecord{}, err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return repositoryRecord{}, fmt.Errorf("%w: %s", ErrNotCovered, boundedText(repository))
	default:
		return repositoryRecord{}, notAnswered("read the repository "+boundedText(repository), status, body)
	}

	var repo repositoryRecord
	if err := json.Unmarshal(body, &repo); err != nil || repo.ID <= 0 || repo.Owner.ID <= 0 || repo.Archived == nil {
		return repositoryRecord{}, fmt.Errorf("%w: the repository's answer was not one billet can read",
			errNoAnswer)
	}

	// A RENAMED OR TRANSFERRED REPOSITORY IS ANSWERED BY ITS NEW NAME, and the
	// workspace's checkout, its remote and the helper's path all still name the old
	// one: could-not-tell, until the workspace is made again for the name it has.
	if !strings.EqualFold(repo.FullName, repository) {
		return repositoryRecord{}, fmt.Errorf("%w: GitHub answered for %s, and the workspace names %s",
			errNoAnswer, boundedText(repo.FullName), boundedText(repository))
	}

	return repo, nil
}

// login is the user's login now, read by their id.
func (w WorkspaceTokens) login(ctx context.Context, userID int64) (string, error) {
	status, body, err := w.get(ctx, fmt.Sprintf("%s/user/%d", w.base, userID), "read the owner")
	if err != nil {
		return "", err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", fmt.Errorf("%w: %w: GitHub knows no user %d", ErrNoWriteAccess, ErrNoSuchPerson, userID)
	default:
		return "", notAnswered(fmt.Sprintf("read user %d", userID), status, body)
	}

	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	if err := json.Unmarshal(body, &user); err != nil || user.ID != userID || user.Login == "" || user.Type == "" {
		return "", fmt.Errorf("%w: GitHub's answer for user %d was not that user", errNoAnswer, userID)
	}

	// A WORKSPACE BELONGS TO A PERSON: an organisation or a bot holds no write
	// access of its own to prove.
	if user.Type != "User" {
		return "", fmt.Errorf("%w: %w: account %d is not a user", ErrNoWriteAccess, ErrNoSuchPerson, userID)
	}

	return user.Login, nil
}

// permission is the user's base role on the repository, read by the repository's
// id, admin or write, or a refusal.
func (w WorkspaceTokens) permission(ctx context.Context, repositoryID int64, login string, userID int64,
) (string, error) {
	role, err := w.readRole(ctx, repositoryID, login, userID)
	if err != nil {
		return "", err
	}

	// TWO FIELDS THAT DISAGREE ARE NOT AN ANSWER, in either direction: a role of
	// write whose push flag is false, or a role of read whose push flag is true, says
	// nothing either way.
	writes := role.permission == "admin" || role.permission == "write"
	if role.push != nil && *role.push != writes {
		return "", fmt.Errorf("%w: user %d's role and its push flag disagree", errNoAnswer, userID)
	}

	if !writes {
		return "", fmt.Errorf("%w: user %d does not hold admin or write on repository %d", ErrNoWriteAccess,
			userID, repositoryID)
	}

	return role.permission, nil
}

// repositoryRole is a user's base role on a repository as GitHub answered it, with
// the flags it answered beside it, each absent when GitHub left it out.
type repositoryRole struct {
	permission string
	push       *bool
	// rawPush and rawAdmin are the flags as GitHub wrote them, and nullPermissions
	// a permissions object written as null, read only by the admin proof, so a
	// malformed one changes nothing the write proof decides.
	rawPush, rawPull, rawAdmin, rawMaintain, rawTriage json.RawMessage
	nullPermissions                                    bool
}

// flagOf is a flag GitHub wrote: absent (nil and true), a boolean, or anything else,
// null included, which is no answer (false).
func flagOf(raw json.RawMessage) (*bool, bool) {
	switch strings.TrimSpace(string(raw)) {
	case "":
		return nil, true
	case "true":
		t := true

		return &t, true
	case "false":
		f := false

		return &f, true
	}

	return nil, false
}

// readRole is the collaborator permission, read by the repository's id, about the
// user it was asked of: an answer naming another user id is could-not-tell.
func (w WorkspaceTokens) readRole(ctx context.Context, repositoryID int64, login string, userID int64,
) (repositoryRole, error) {
	endpoint := fmt.Sprintf("%s/repositories/%d/collaborators/%s/permission", w.base, repositoryID,
		urlPathEscape(login))

	status, body, err := w.get(ctx, endpoint, "read the owner's permission")
	if err != nil {
		return repositoryRole{}, err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		// THE LOGIN WAS JUST READ BY ID, so a 404 here is a login renamed, or a
		// repository leaving the installation, between two reads: could-not-tell.
		return repositoryRole{}, fmt.Errorf("%w: GitHub knew user %s a moment ago and not on repository %d now", errNoAnswer,
			boundedText(login), repositoryID)
	default:
		return repositoryRole{}, notAnswered("read "+boundedText(login)+"'s permission", status, body)
	}

	var answer struct {
		Permission string `json:"permission"`
		User       *struct {
			ID          int64 `json:"id"`
			Permissions *struct {
				Push *bool `json:"push"`
			} `json:"permissions"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.User == nil || answer.Permission == "" {
		return repositoryRole{}, fmt.Errorf("%w: the permission's answer was not one billet can read", errNoAnswer)
	}

	// THE ID IS THE PROOF'S SUBJECT, and the login only how GitHub's endpoint is
	// addressed: a login renamed and taken since it was read names someone else.
	if answer.User.ID != userID {
		return repositoryRole{}, fmt.Errorf("%w: the login %s named user %d when it was read and %d now", errNoAnswer,
			boundedText(login), userID, answer.User.ID)
	}

	role := repositoryRole{permission: answer.Permission}
	if p := answer.User.Permissions; p != nil {
		role.push = p.Push
	}

	// THE FLAGS AS WRITTEN, read apart so the write proof's decoding stays its own.
	var raw struct {
		User struct {
			Permissions json.RawMessage `json:"permissions"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return repositoryRole{}, fmt.Errorf("%w: the permission's answer was not one billet can read", errNoAnswer)
	}

	if perms := strings.TrimSpace(string(raw.User.Permissions)); perms == "null" {
		role.nullPermissions = true
	} else if perms != "" {
		var flags struct {
			Push     json.RawMessage `json:"push"`
			Pull     json.RawMessage `json:"pull"`
			Admin    json.RawMessage `json:"admin"`
			Maintain json.RawMessage `json:"maintain"`
			Triage   json.RawMessage `json:"triage"`
		}
		if err := json.Unmarshal(raw.User.Permissions, &flags); err != nil {
			return repositoryRole{}, fmt.Errorf("%w: the permission's answer was not one billet can read", errNoAnswer)
		}

		role.rawPush, role.rawPull, role.rawAdmin = flags.Push, flags.Pull, flags.Admin
		role.rawMaintain, role.rawTriage = flags.Maintain, flags.Triage
	}

	return role, nil
}

// notAnswered is a status that is no answer about access: a redirect, which this
// client never follows, is could-not-tell, and anything else is GitHub's own error,
// classified by Undecided.
func notAnswered(operation string, status int, body []byte) error {
	if status >= 300 && status < 400 {
		return fmt.Errorf("%w: github: %s: HTTP %d, a redirect billet does not follow", errNoAnswer, operation, status)
	}

	if status < 300 {
		return fmt.Errorf("%w: github: %s: HTTP %d, which is not the answer asked for", errNoAnswer, operation,
			status)
	}

	return fmt.Errorf("github: %s: %w", operation, apiErrorWithout(status, body, ""))
}

// get reads one document with the proof's token, refusing an answer that carries
// the token or a JWT this App sent. A token GitHub refuses (401) is forgotten and the
// read asked once more with a new one, since the App kept across calls would
// otherwise present it until it aged out.
func (w WorkspaceTokens) get(ctx context.Context, endpoint, operation string) (int, []byte, error) {
	var (
		status int
		body   []byte
		sent   []string
	)

	for range 2 {
		token, err := w.proof.InstallationToken(ctx)
		if err != nil {
			return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
		}

		bearer := token.Bearer()
		sent = append(sent, bearer)

		status, _, body, err = exchange(ctx, w.client, w.request, http.MethodGet, endpoint, bearer, nil)
		if err != nil {
			return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
		}

		if status != http.StatusUnauthorized {
			break
		}

		w.proof.forget(ctx, bearer)
	}

	// AN EMPTY BODY CARRIES NOTHING, and is the answer a status alone gives.
	// EVERY BEARER THIS READ SENT, not only the last: a second answer could quote the
	// first token, which GitHub has refused and which is still a credential.
	carriesOne := slices.ContainsFunc(sent, func(bearer string) bool { return carries(body, bearer) })
	if len(body) > 0 && (carriesOne || w.proof.carriesCredential(body)) {
		return 0, nil, fmt.Errorf("%w: %s: the answer carried the request's credential, or could not be "+
			"checked for it, so it is not read", errNoAnswer, operation)
	}

	// AN ANSWER THAT SAYS TWO THINGS IS NOT ONE: a field named twice anywhere in a
	// document the proof decides from.
	if status == http.StatusOK && repeatsAKey(body) {
		return 0, nil, fmt.Errorf("%w: %s: the answer names a field twice, or is not one document", errNoAnswer,
			operation)
	}

	return status, body, nil
}

// boundedText keeps a value quoted in an error short and on one line.
func boundedText(s string) string {
	const limit = 100
	if len(s) > limit {
		s = s[:limit] + "…"
	}

	return strconv.Quote(s)
}

const redactedWorkspaceTokens = "github.WorkspaceTokens{workspaces App, credentials:[redacted]}"

// String redacts every credential the App holds.
func (WorkspaceTokens) String() string { return redactedWorkspaceTokens }

// GoString covers %#v.
func (w WorkspaceTokens) GoString() string { return w.String() }

// Format makes every verb safe.
func (w WorkspaceTokens) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, w.String()); err != nil {
		return
	}
}

// MarshalJSON keeps the App's credentials out of anything that serializes it.
func (w WorkspaceTokens) MarshalJSON() ([]byte, error) { return json.Marshal(w.String()) }

// LogValue is the slog-safe rendering.
func (w WorkspaceTokens) LogValue() slog.Value { return slog.StringValue(w.String()) }
