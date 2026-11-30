package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A workspace's repository token (ADR-017, #512): minted by the target's workspaces
// App, for one repository, only after GitHub says the workspace's owner may write to
// it. The App alone entitles no one: an installation covering a repository says
// nothing about who may use it, so every mint and every renewal proves the owner
// first, and could-not-tell refuses.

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

// mintedPermissions is what a repository token is asked for, and with
// `metadata: read`, which GitHub may add, all it may hold.
var mintedPermissions = map[string]string{"contents": "write", "pull_requests": "write"}

// WorkspaceRequest is whose workspace a token is for and the repository it reaches.
//
// IDS, NOT LOGINS: a login can be renamed and then taken by someone else, and a
// proof keyed by the old login would follow the name to its new holder.
type WorkspaceRequest struct {
	// Repository is owner/name.
	Repository string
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

// Bearer is the credential, for the guest's metadata alone.
func (t RepositoryToken) Bearer() string { return t.token.Bearer() }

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

// NewWorkspaceTokensAt is a target's workspaces App on the REST API at base; empty
// is the real GitHub. It holds key and reads nothing until it is asked.
func NewWorkspaceTokensAt(base string, target Target, appID, installationID int64, key AppKey) WorkspaceTokens {
	if base == "" {
		base = apiBase
	}

	client := newPolicyHTTPClient(defaultPolicyBounds)

	// A REDIRECT IS AN ANSWER, NEVER FOLLOWED: a renamed repository answers 301,
	// and following it would prove access to a repository nobody named.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return WorkspaceTokens{&workspaceTokensState{
		client: client, request: defaultPolicyBounds.request, base: base, target: target, appID: appID,
		installationID: installationID, key: AppKey(append([]byte(nil), key...)),
		proof: newAppKeyTokens(client, defaultPolicyBounds.request, base, appID, installationID, key,
			TokenScope{Permissions: map[string]string{"metadata": "read"}}),
		now: time.Now,
	}}
}

// ProveWriteAccess asks GitHub whether the request's owner may write to its
// repository, through the workspaces App's installation, and answers how it knows.
//
// Every step is a read GitHub answers by id, so a login renamed between two of them
// is caught by the id the second one carries. A refusal is ErrNoWriteAccess,
// ErrNotCovered or ErrOutsideTarget; GitHub unable to answer is an error Undecided
// reads as could-not-tell, which a caller refuses on just the same.
func (w WorkspaceTokens) ProveWriteAccess(ctx context.Context, req WorkspaceRequest) (WriteProof, error) {
	owner, name, err := w.inTarget(req)
	if err != nil {
		return WriteProof{}, err
	}

	repo, err := w.repository(ctx, owner, name, req)
	if err != nil {
		return WriteProof{}, err
	}

	login, err := w.login(ctx, req.UserID)
	if err != nil {
		return WriteProof{}, err
	}

	permission, err := w.permission(ctx, owner, name, login, req.UserID)
	if err != nil {
		return WriteProof{}, err
	}

	return WriteProof{RepositoryID: repo.ID, Repository: repo.FullName, OrgID: req.OrgID, UserID: req.UserID,
		Login: login, Permission: permission}, nil
}

// Mint proves the owner may write and then mints the workspace's token, for the one
// repository the proof read and the two permissions a workspace needs. There is no
// mint without a proof: a renewal is a Mint too.
//
// GitHub's answer is checked before the token is handed out, and a token whose
// answer reaches more than was asked is revoked and refused.
func (w WorkspaceTokens) Mint(ctx context.Context, req WorkspaceRequest) (RepositoryToken, error) {
	proof, err := w.ProveWriteAccess(ctx, req)
	if err != nil {
		return RepositoryToken{}, err
	}

	jwt, err := SignAppJWT(w.appID, w.key, w.now())
	if err != nil {
		return RepositoryToken{}, err
	}

	body, err := json.Marshal(struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}{[]int64{proof.RepositoryID}, mintedPermissions})
	if err != nil {
		return RepositoryToken{}, fmt.Errorf("github: encode the token's scope: %w", err)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", w.base, w.installationID)

	status, _, answer, err := exchange(ctx, w.client, w.request, http.MethodPost, endpoint, jwt, body)
	if err != nil {
		return RepositoryToken{}, fmt.Errorf("github: mint %s's token: %w", proof.Repository, err)
	}

	if status != http.StatusCreated {
		return RepositoryToken{}, fmt.Errorf("github: mint %s's token: %w", proof.Repository,
			apiErrorWithout(status, answer, jwt))
	}

	if carries(answer, jwt) {
		return RepositoryToken{}, errors.New("github: mint a repository token: the answer carried the App's " +
			"JWT, or could not be checked for it, so it is not read")
	}

	var out struct {
		Token        string            `json:"token"`
		ExpiresAt    string            `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Selection    string            `json:"repository_selection"`
		Repositories []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(answer, &out); err != nil || out.Token == "" {
		return RepositoryToken{}, errors.New("github: mint a repository token: the answer was not a token")
	}

	expires, parseErr := time.Parse(time.RFC3339, out.ExpiresAt)
	tok := RepositoryToken{token: NewToken(out.Token, expires, out.Permissions), RepositoryID: proof.RepositoryID,
		Repository: proof.Repository}

	// FROM HERE A TOKEN EXISTS, so every refusal revokes it rather than leaving a
	// credential nobody will use and nobody can find alive for an hour.
	problem := ""

	now := w.now()

	switch {
	case parseErr != nil || !expires.After(now) || expires.After(now.Add(repositoryTokenLife+repositoryTokenSkew)):
		problem = "its expiry is not within the hour a token lasts"
	case len(out.Repositories) != 1 || out.Repositories[0].ID != proof.RepositoryID:
		problem = fmt.Sprintf("it reaches %d repositories, not exactly the one asked for", len(out.Repositories))
	case out.Selection != "" && out.Selection != "selected":
		problem = fmt.Sprintf("its repository selection is %q, not selected", out.Selection)
	default:
		problem = permissionsBeyond(out.Permissions)
	}

	if problem != "" {
		// BEST EFFORT, and the refusal stands whatever it answers: an unrevoked token
		// still dies within the hour.
		_ = w.Revoke(ctx, tok)

		return RepositoryToken{}, fmt.Errorf("github: refused the token GitHub minted for %s, and asked GitHub to "+
			"revoke it: %s", proof.Repository, problem)
	}

	return tok, nil
}

// permissionsBeyond says how a minted token's permissions differ from what was asked,
// or "" when they are exactly that with or without `metadata: read`.
func permissionsBeyond(got map[string]string) string {
	want := maps.Clone(mintedPermissions)

	for name, level := range want {
		if got[name] != level {
			return fmt.Sprintf("it holds %s %q, not %s", name, got[name], level)
		}
	}

	for name, level := range got {
		if _, asked := want[name]; asked || (name == "metadata" && level == "read") {
			continue
		}

		return fmt.Sprintf("it also holds %s: %s, which was not asked for", name, level)
	}

	return ""
}

// Revoke ends a repository token at GitHub, authenticated by the token itself. A
// token GitHub no longer accepts (401, measured 2026-11-30 as the answer to a second
// revocation) is already ended.
func (w WorkspaceTokens) Revoke(ctx context.Context, tok RepositoryToken) error {
	bearer := tok.Bearer()
	if bearer == "" {
		return nil
	}

	status, _, body, err := exchange(ctx, w.client, w.request, http.MethodDelete, w.base+"/installation/token",
		bearer, nil)
	if err != nil {
		return fmt.Errorf("github: revoke %s's token: %w", tok.Repository, err)
	}

	switch status {
	case http.StatusNoContent, http.StatusUnauthorized:
		return nil
	default:
		return fmt.Errorf("github: revoke %s's token: %w", tok.Repository, apiErrorWithout(status, body, bearer))
	}
}

// ResolveWorkspaceRequest names a new workspace's owner and organisation by GitHub's
// ids, read once through the installation: the owner's login to its user id, and the
// repository to its owner's account id. A workspace is recorded with these, and
// every proof after (ProveWriteAccess, Mint) asks by them, never by the login.
func (w WorkspaceTokens) ResolveWorkspaceRequest(ctx context.Context, repository, ownerLogin string,
) (WorkspaceRequest, error) {
	owner, name, err := w.inScope(repository)
	if err != nil {
		return WorkspaceRequest{}, err
	}

	repo, err := w.readRepository(ctx, owner, name, repository)
	if err != nil {
		return WorkspaceRequest{}, err
	}

	if ownerLogin == "" || strings.ContainsAny(ownerLogin, "/?#") {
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
		return WorkspaceRequest{}, fmt.Errorf("github: read user %s: %w", boundedText(ownerLogin),
			apiErrorWithout(status, body, ""))
	}

	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &user); err != nil || user.ID <= 0 || !strings.EqualFold(user.Login, ownerLogin) {
		return WorkspaceRequest{}, fmt.Errorf("%w: GitHub's answer for user %s was not that user", errNoAnswer,
			boundedText(ownerLogin))
	}

	return WorkspaceRequest{Repository: repository, OrgID: repo.Owner.ID, UserID: user.ID}, nil
}

// inTarget refuses a request this App cannot prove anything about, before GitHub is
// asked: a repository outside the target, or ids that are not GitHub's.
func (w WorkspaceTokens) inTarget(req WorkspaceRequest) (string, string, error) {
	owner, name, err := w.inScope(req.Repository)
	if err != nil {
		return "", "", err
	}

	if req.OrgID <= 0 || req.UserID <= 0 {
		return "", "", errors.New("github: a workspace's owner is an organisation and a user, each by a positive id")
	}

	return owner, name, nil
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

// repository reads the repository through the installation, and refuses one that
// is not the request's: another name, another owner, or archived.
func (w WorkspaceTokens) repository(ctx context.Context, owner, name string, req WorkspaceRequest,
) (repositoryRecord, error) {
	repo, err := w.readRepository(ctx, owner, name, req.Repository)
	if err != nil {
		return repositoryRecord{}, err
	}

	switch {
	case repo.Owner.ID != req.OrgID:
		return repositoryRecord{}, fmt.Errorf("%w: %s belongs to account %d, not the workspace's organisation %d",
			ErrOutsideTarget, repo.FullName, repo.Owner.ID, req.OrgID)
	case *repo.Archived:
		return repositoryRecord{}, fmt.Errorf("%w: %s is archived, and nothing can be pushed to it",
			ErrNoWriteAccess, repo.FullName)
	}

	return repo, nil
}

// readRepository reads the repository through the installation and refuses an answer
// that is not the repository asked for.
func (w WorkspaceTokens) readRepository(ctx context.Context, owner, name, repository string,
) (repositoryRecord, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s", w.base, urlPathEscape(owner), urlPathEscape(name))

	status, body, err := w.get(ctx, endpoint, "read the repository")
	if err != nil {
		return repositoryRecord{}, err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return repositoryRecord{}, fmt.Errorf("%w: %s", ErrNotCovered, boundedText(repository))
	default:
		return repositoryRecord{}, fmt.Errorf("github: read the repository %s: %w", boundedText(repository),
			apiErrorWithout(status, body, ""))
	}

	var repo repositoryRecord
	if err := json.Unmarshal(body, &repo); err != nil || repo.ID <= 0 || repo.Owner.ID <= 0 || repo.Archived == nil {
		return repositoryRecord{}, fmt.Errorf("%w: the repository's answer was not one billet can read",
			errNoAnswer)
	}

	// A RENAMED REPOSITORY IS ANSWERED BY ITS NEW NAME through a redirect this client
	// never follows, so a different name here is a different repository.
	if !strings.EqualFold(repo.FullName, repository) {
		return repositoryRecord{}, fmt.Errorf("%w: GitHub answered for %s, not %s", errNoAnswer,
			boundedText(repo.FullName), boundedText(repository))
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
		return "", fmt.Errorf("%w: GitHub knows no user %d", ErrNoWriteAccess, userID)
	default:
		return "", fmt.Errorf("github: read user %d: %w", userID, apiErrorWithout(status, body, ""))
	}

	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	if err := json.Unmarshal(body, &user); err != nil || user.ID != userID || user.Login == "" {
		return "", fmt.Errorf("%w: GitHub's answer for user %d was not that user", errNoAnswer, userID)
	}

	// A WORKSPACE BELONGS TO A PERSON: an organisation or a bot holds no write
	// access of its own to prove.
	if user.Type != "User" {
		return "", fmt.Errorf("%w: account %d is a %s, not a user", ErrNoWriteAccess, userID,
			boundedText(user.Type))
	}

	return user.Login, nil
}

// permission is the user's base role on the repository, admin or write, or a
// refusal.
func (w WorkspaceTokens) permission(ctx context.Context, owner, name, login string, userID int64) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s/permission", w.base, urlPathEscape(owner),
		urlPathEscape(name), urlPathEscape(login))

	status, body, err := w.get(ctx, endpoint, "read the owner's permission")
	if err != nil {
		return "", err
	}

	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", fmt.Errorf("%w: GitHub knows no user %s on %s/%s", ErrNoWriteAccess, boundedText(login),
			owner, name)
	default:
		return "", fmt.Errorf("github: read %s's permission: %w", boundedText(login),
			apiErrorWithout(status, body, ""))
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
	if err := json.Unmarshal(body, &answer); err != nil || answer.User == nil {
		return "", fmt.Errorf("%w: the permission's answer was not one billet can read", errNoAnswer)
	}

	// THE ID IS THE PROOF'S SUBJECT, and the login only how GitHub's endpoint is
	// addressed: a login renamed and taken since it was read names someone else.
	if answer.User.ID != userID {
		return "", fmt.Errorf("%w: the login %s named user %d when it was read and %d now", errNoAnswer,
			boundedText(login), userID, answer.User.ID)
	}

	switch answer.Permission {
	case "admin", "write":
	default:
		return "", fmt.Errorf("%w: user %d holds %q on %s/%s", ErrNoWriteAccess, userID,
			boundedText(answer.Permission), owner, name)
	}

	// TWO FIELDS THAT DISAGREE ARE NOT AN ANSWER: a base role of write whose push
	// flag is false says nothing either way.
	if p := answer.User.Permissions; p != nil && p.Push != nil && !*p.Push {
		return "", fmt.Errorf("%w: user %d's role is %s and its push flag is false", errNoAnswer, userID,
			answer.Permission)
	}

	return answer.Permission, nil
}

// get reads one document with the proof's token, refusing an answer that carries
// the token or a JWT this App sent.
func (w WorkspaceTokens) get(ctx context.Context, endpoint, operation string) (int, []byte, error) {
	token, err := w.proof.InstallationToken(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	bearer := token.Bearer()

	status, _, body, err := exchange(ctx, w.client, w.request, http.MethodGet, endpoint, bearer, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	if carries(body, bearer) || w.proof.carriesJWT(body) {
		return 0, nil, fmt.Errorf("%w: %s: the answer carried the request's credential, or could not be "+
			"checked for it, so it is not read", errNoAnswer, operation)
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
