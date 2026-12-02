package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Scope is which of GitHub's runner scopes a target is.
//
// GitHub has three — repository, organization, enterprise — and billet serves
// the first two. There is no user-account scope: a personal account as a whole
// cannot own runners, only each of its repositories can, which is why a
// personal account is served one repository target at a time.
type Scope string

const (
	ScopeOrganization Scope = "organization"
	ScopeRepository   Scope = "repository"
)

// OwnerType is what kind of account an owner is, in GitHub's own vocabulary.
//
// It decides the manifest form and the settings page: an organization's are
// under /organizations/{org}/settings, a user's under /settings. A repository
// target's owner may be either, so it is asked of GitHub before the browser
// opens rather than guessed.
type OwnerType string

const (
	OwnerUser         OwnerType = "User"
	OwnerOrganization OwnerType = "Organization"
)

// Target is one GitHub owner billet manages runners for: an organization, or
// one repository as owner and name.
//
// A VALUE, NOT A STRING, because the same target crosses two boundaries whose
// spellings differ: the scale-set client's config URL takes the path unescaped
// and the REST API takes each segment escaped. Building both from one value is
// what keeps them naming the same thing.
type Target struct {
	Owner      string
	Repository string
}

// OrganizationTarget names an organization.
func OrganizationTarget(org string) Target { return Target{Owner: org} }

// RepositoryTarget names one repository.
func RepositoryTarget(owner, name string) Target {
	return Target{Owner: owner, Repository: name}
}

// Scope reports whether this is an organization or a repository.
func (t Target) Scope() Scope {
	if t.Repository != "" {
		return ScopeRepository
	}

	return ScopeOrganization
}

// IsZero reports a target naming nothing.
func (t Target) IsZero() bool { return t.Owner == "" }

// Path is the target's GitHub path: `owner` or `owner/name`.
func (t Target) Path() string {
	if t.Repository != "" {
		return t.Owner + "/" + t.Repository
	}

	return t.Owner
}

// String renders the path, so a target in a diagnostic reads as its URL does.
func (t Target) String() string { return t.Path() }

// restPrefix is the REST API prefix every endpoint about this target sits
// under, with each segment escaped.
func (t Target) restPrefix(base string) string {
	if t.Repository != "" {
		return fmt.Sprintf("%s/repos/%s/%s", base, url.PathEscape(t.Owner), url.PathEscape(t.Repository))
	}

	return fmt.Sprintf("%s/orgs/%s", base, url.PathEscape(t.Owner))
}

// installationEndpoint is where the App's installation on this target is read:
// /orgs/{org}/installation, or /repos/{owner}/{repo}/installation.
func (t Target) installationEndpoint(base string) string {
	return t.restPrefix(base) + "/installation"
}

// runnersEndpoint lists this target's self-hosted runners.
func (t Target) runnersEndpoint(base string) string {
	return t.restPrefix(base) + "/actions/runners"
}

// runnerGroupsEndpoint lists an organization's runner groups. A repository has
// none, and every caller refuses before building it.
func (t Target) runnerGroupsEndpoint(base string) string {
	return t.restPrefix(base) + "/actions/runner-groups"
}

// ErrNoRunnerGroups is the refusal for a runner-group question asked of a
// repository target.
//
// A SENTINEL BECAUSE IT IS NOT A FAILURE OF THE REQUEST. Repository runners are
// the repository's own; GitHub offers no group to put them in, nothing to
// restrict, and no endpoint that would answer. `billet check` skips the probe
// for such a target and says so, and a trusted tier under one is refused at
// load, so reaching this at runtime means a caller lost the target's scope.
var ErrNoRunnerGroups = errors.New("github: a repository has no runner groups; runner-group " +
	"policy exists only for an organization target")

// SettingsURL is the page an operator reviews the App's installation on: an
// organization's installations page, or a user's.
func SettingsURL(owner string, ownerType OwnerType) string {
	if ownerType == OwnerUser {
		return webBase + "/settings/installations"
	}

	return fmt.Sprintf("%s/organizations/%s/settings/installations", webBase, url.PathEscape(owner))
}

// ResolveOwnerType asks GitHub whether an owner is a user or an organization.
//
// UNAUTHENTICATED AND PUBLIC: `GET /users/{owner}` answers for any account that
// exists, which is what lets this run before an App exists. It is asked because
// a repository target's owner may be either kind and the manifest form differs;
// an organization target needs no asking. A lookup that fails refuses the
// caller, because nothing has been spent yet and guessing a form GitHub then
// refuses would send the operator through the browser for nothing.
func ResolveOwnerType(ctx context.Context, client *http.Client, owner string) (OwnerType, error) {
	return resolveOwnerTypeAt(ctx, client, apiBase, owner)
}

func resolveOwnerTypeAt(ctx context.Context, client *http.Client, base, owner string) (OwnerType, error) {
	if owner == "" {
		return "", errors.New("github: owner is required to resolve its account type")
	}

	status, body, err := readAccountAt(ctx, client, base, owner, "")
	if err != nil {
		return "", err
	}

	if status == http.StatusNotFound {
		return "", fmt.Errorf("github: no account named %q exists on GitHub, so nothing can own "+
			"the repository this target names", owner)
	}

	if status != http.StatusOK {
		return "", fmt.Errorf("github: look up owner %q: %w", owner, apiError(status, body))
	}

	var account struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &account); err != nil {
		return "", fmt.Errorf("github: decode owner %q: %w", owner, err)
	}

	switch OwnerType(account.Type) {
	case OwnerUser, OwnerOrganization:
		return OwnerType(account.Type), nil
	default:
		return "", fmt.Errorf("github: owner %q has account type %q, which is neither a user nor "+
			"an organization", owner, account.Type)
	}
}

// readAccountAt is one read of `GET /users/{owner}`, the one reader of an account by
// its login: with bearer when one is given, else unauthenticated. It answers the
// status and the body, refusing one past a MiB. With a bearer a redirect is
// answered as its own status, never followed, so the bearer never travels further
// than the URL it was sent to; the unauthenticated read follows one, as it always
// has.
func readAccountAt(ctx context.Context, client *http.Client, base, owner, bearer string) (int, []byte, error) {
	return readAt(ctx, client, fmt.Sprintf("%s/users/%s", base, url.PathEscape(owner)), "owner "+strconv.Quote(owner),
		bearer)
}

// readAt is one GET of endpoint, as readAccountAt describes; what names it in an
// error.
func readAt(ctx context.Context, client *http.Client, endpoint, what, bearer string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return 0, nil, fmt.Errorf("github: build the read of %s: %w", what, err)
	}

	setAPIHeaders(req)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
		if client == nil {
			client = &http.Client{Timeout: requestTimout}
		}
		noRedirects := *client
		noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &noRedirects
	}

	// A READ CARRYING A TOKEN QUOTES NOTHING THE TRANSPORT WROTE, which can repeat a
	// location or a trailer the server chose: only the class of what failed.
	scrub := func(err error) error {
		if bearer == "" {
			return err
		}

		return withoutBearerText(err, bearer)
	}

	resp, err := doWithTimeout(client, req)
	if err != nil {
		return 0, nil, fmt.Errorf("github: look up %s: %w", what, scrub(err))
	}
	defer resp.Body.Close()

	// ONE BYTE PAST THE BOUND IS READ, so an answer cut at the bound is never taken
	// for a whole one.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAccountAnswer+1))
	switch {
	case err != nil:
		return 0, nil, fmt.Errorf("github: read %s: %w", what, scrub(err))
	case len(body) > maxAccountAnswer:
		return 0, nil, fmt.Errorf("%w: github: %s answered more than %d bytes", errNoAnswer, what, maxAccountAnswer)
	}

	return resp.StatusCode, body, nil
}

// maxAccountAnswer bounds an answer about an account or an installation's
// repositories.
const maxAccountAnswer = 1 << 20

// Account is a GitHub account as GitHub named it: its numeric id, its login and
// its type (User or Organization).
type Account struct {
	ID    int64
	Login string
	Type  OwnerType
}

// ErrNoAccount is a login GitHub knows no account by.
var ErrNoAccount = errors.New("github: GitHub knows no account by that login")

// ReadAccount names an account by GitHub's id for it, read by its login with a
// token of the installation that serves it (an application's owner, #1025). A
// login GitHub knows no account by is ErrNoAccount; an answer for another login,
// without a positive id or of another type, and anything GitHub does not answer
// in full, are could-not-tell, which quote nothing GitHub wrote but its error's
// message.
// An empty base is api.github.com, as every client here takes it.
func ReadAccount(ctx context.Context, base string, tokens TokenSource, login string) (Account, error) {
	return readAccount(ctx, nil, orAPIBase(base), tokens, login)
}

// UnprovedAccount is an account GitHub named at a login whose installation could
// not then say which account it serves: what was observed is kept for a caller
// comparing several installations' reads (#1115), and is never a proof.
type UnprovedAccount struct {
	// ID is the account GitHub answered at the login.
	ID  int64
	Err error
}

func (e *UnprovedAccount) Error() string {
	return fmt.Sprintf("github: GitHub names account %d at the login, and the installation could not prove it: %v",
		e.ID, e.Err)
}

func (e *UnprovedAccount) Unwrap() error { return e.Err }

// orAPIBase is base, or api.github.com for none.
func orAPIBase(base string) string {
	if base == "" {
		return apiBase
	}

	return base
}

func readAccount(ctx context.Context, client *http.Client, base string, tokens TokenSource, login string,
) (Account, error) {
	if login == "" || strings.ContainsAny(login, "/?#%") {
		return Account{}, fmt.Errorf("github: %s is not a GitHub login", boundedText(login))
	}

	tok, err := tokens.InstallationToken(ctx)
	if err != nil {
		return Account{}, fmt.Errorf("github: a token to read account %s: %w", boundedText(login), err)
	}

	status, body, err := readAccountAt(ctx, client, base, login, tok.Bearer())
	switch {
	case err != nil:
		return Account{}, fmt.Errorf("%w: %w", errNoAnswer, err)
	case status == http.StatusNotFound:
		return Account{}, fmt.Errorf("%w: %s", ErrNoAccount, boundedText(login))
	case status != http.StatusOK:
		return Account{}, notAnsweredWith("read account "+boundedText(login), status, body, tok.Bearer())
	}

	var account struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	if err := json.Unmarshal(body, &account); err != nil || !uniqueKeys(body) || account.ID <= 0 ||
		!strings.EqualFold(account.Login, login) ||
		(account.Type != string(OwnerUser) && account.Type != string(OwnerOrganization)) {
		return Account{}, fmt.Errorf("%w: GitHub's answer for account %s was not that account", errNoAnswer,
			boundedText(login))
	}

	// THE ACCOUNT AT THE LOGIN IS THE ONE THE INSTALLATION SERVES, proved by the
	// owner of a repository the installation reaches: a login renamed and taken by
	// another account would otherwise record the newcomer as the owner.
	served, err := installationAccount(ctx, client, base, tok.Bearer())
	if err != nil {
		return Account{}, &UnprovedAccount{ID: account.ID, Err: err}
	}
	if served != account.ID {
		return Account{}, fmt.Errorf("%w: GitHub names account %d at %s, and the installation serves account %d; "+
			"the login may have been renamed and taken, so the configuration's owner needs checking",
			ErrNotInstallationAccount, account.ID, boundedText(login), served)
	}

	return Account{ID: account.ID, Login: account.Login, Type: OwnerType(account.Type)}, nil
}

// ErrNotInstallationAccount is an account at a login that is not the one the
// installation serves.
var ErrNotInstallationAccount = errors.New("github: that login is not the account the installation serves")

// installationAccount is GitHub's id for the account an installation token's
// installation serves, read as the owner of the first repository it reaches. An
// installation that reaches none cannot be told, and is could-not-tell.
func installationAccount(ctx context.Context, client *http.Client, base, bearer string) (int64, error) {
	status, body, err := readAt(ctx, client, base+"/installation/repositories?per_page=1",
		"the installation's repositories", bearer)
	switch {
	case err != nil:
		return 0, fmt.Errorf("%w: %w", errNoAnswer, err)
	case status != http.StatusOK:
		return 0, notAnsweredWith("read the installation's repositories", status, body, bearer)
	}

	var page struct {
		Repositories []struct {
			Owner struct {
				ID int64 `json:"id"`
			} `json:"owner"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &page); err != nil || !uniqueKeys(body) || page.Repositories == nil {
		return 0, fmt.Errorf("%w: GitHub's list of the installation's repositories was not one", errNoAnswer)
	}
	if len(page.Repositories) == 0 || page.Repositories[0].Owner.ID <= 0 {
		return 0, fmt.Errorf("%w: the installation reaches no repository, so the account it serves cannot be "+
			"told", errNoAnswer)
	}

	return page.Repositories[0].Owner.ID, nil
}

// notAnsweredWith is notAnswered for a read made with bearer, whose words GitHub
// may repeat: they are taken out of whatever is quoted.
func notAnsweredWith(operation string, status int, body []byte, bearer string) error {
	if status < http.StatusBadRequest {
		return notAnswered(operation, status, nil)
	}

	return fmt.Errorf("github: %s: %w", operation, apiErrorWithout(status, body, bearer))
}
