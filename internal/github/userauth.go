package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A person signs in to the control plane's edge with the deployment's sign-in
// App (ADR-036): an App with no permissions beyond metadata, installed on every
// owner or repository the deployment serves, whose user authorisation answers
// which of those repositories the person may see. This file is that App's user
// half: the authorisation code exchange, the refresh, and the reads made with
// the person's own token. It holds no App key: a user token needs the client id
// and secret alone.

// UserCredential is a token GitHub issued to a person: an access token or a
// refresh token. It renders as [redacted] on every path but Reveal.
type UserCredential string

// Reveal is the token itself, for the one request that sends it.
func (c UserCredential) Reveal() string { return string(c) }

// String, GoString, LogValue and MarshalText keep the token out of every
// rendering, on value receivers.
func (c UserCredential) String() string { return "[redacted]" }

// GoString is %#v.
func (c UserCredential) GoString() string { return "[redacted]" }

// LogValue is slog's.
func (c UserCredential) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// MarshalText is what encoding/json writes.
func (c UserCredential) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// ClientSecret is the sign-in App's client secret.
type ClientSecret = UserCredential

// UserToken is a person's tokens. A zero ExpiresAt is an access token GitHub
// said nothing about the expiry of; a zero RefreshExpiresAt one with no refresh.
type UserToken struct {
	Access           UserCredential
	Refresh          UserCredential
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
}

// SignInUser is who a token is for.
type SignInUser struct {
	Login string
	ID    int64
	Name  string
}

// The answers a sign-in read gives that are not could-not-tell.
var (
	// ErrSignInRefused is GitHub refusing the authorisation itself: a code that is
	// spent, wrong or not this App's, or a verifier that does not match.
	ErrSignInRefused = errors.New("github: GitHub refused the sign-in")
	// ErrSignInAgain is GitHub refusing a token it once issued: revoked, expired
	// past its refresh, or the App's authorisation withdrawn. The person signs in
	// again; it is never read as having lost access to anything in particular.
	ErrSignInAgain = errors.New("github: GitHub no longer accepts this person's token")
	// ErrNoRefreshToken is a token that cannot be refreshed because this process
	// holds no refresh token for it: the session signs in again, and nothing is
	// said of the person, since GitHub was not asked.
	ErrNoRefreshToken = errors.New("github: this session holds no refresh token")
	// ErrTooManyRepositories is a person who sees more repositories through the
	// sign-in App than one read takes. A partial list would be a scope that
	// silently left some out, so it is refused rather than truncated.
	ErrTooManyRepositories = errors.New("github: the person sees more repositories than billet reads at once")
)

// The bounds of a person's reads: pages of 100, at most this many of each.
const (
	maxInstallationPages = 10
	maxRepositoryPages   = 100
	signInPage           = 100
)

// UserAuth is the sign-in App's user authorisation, on an HTTP client of its
// own that follows no redirect.
type UserAuth struct {
	clientID string
	secret   ClientSecret
	web, api string
	client   *http.Client
	request  time.Duration
}

// NewUserAuth is the sign-in App's user authorisation on github.com.
func NewUserAuth(clientID string, secret ClientSecret) *UserAuth {
	return NewUserAuthAt(webBase, apiBase, clientID, secret)
}

// NewUserAuthAt is NewUserAuth against another web and API host, for a test's
// stand-in.
func NewUserAuthAt(web, api, clientID string, secret ClientSecret) *UserAuth {
	client := newPolicyHTTPClient(defaultPolicyBounds)
	// NO REDIRECT IS FOLLOWED: a token or a client secret must reach the host it
	// was meant for, and a redirect is GitHub's answer, never a second request.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &UserAuth{clientID: clientID, secret: secret, web: strings.TrimRight(web, "/"),
		api: strings.TrimRight(api, "/"), client: client, request: defaultPolicyBounds.request}
}

// AuthorizeURL is where a browser is sent to sign in: GitHub's authorisation
// page for the sign-in App, which comes back to redirect with state, and with a
// PKCE challenge the exchange must answer.
func (u *UserAuth) AuthorizeURL(redirect, state, challenge string) string {
	q := url.Values{}
	q.Set("client_id", u.clientID)
	q.Set("redirect_uri", redirect)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("allow_signup", "false")

	return u.web + "/login/oauth/authorize?" + q.Encode()
}

// Exchange trades an authorisation code for the person's tokens. A code GitHub
// refuses is ErrSignInRefused; anything else that fails is could-not-tell.
func (u *UserAuth) Exchange(ctx context.Context, code, redirect, verifier string, now time.Time) (UserToken, error) {
	form := url.Values{}
	form.Set("client_id", u.clientID)
	form.Set("client_secret", u.secret.Reveal())
	form.Set("code", code)
	form.Set("redirect_uri", redirect)
	form.Set("code_verifier", verifier)

	return u.token(ctx, form, now, ErrSignInRefused)
}

// Refresh trades a refresh token for new tokens. One GitHub refuses is
// ErrSignInAgain; anything else that fails is could-not-tell.
func (u *UserAuth) Refresh(ctx context.Context, t UserToken, now time.Time) (UserToken, error) {
	if t.Refresh == "" {
		return UserToken{}, ErrNoRefreshToken
	}

	form := url.Values{}
	form.Set("client_id", u.clientID)
	form.Set("client_secret", u.secret.Reveal())
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", t.Refresh.Reveal())

	return u.token(ctx, form, now, ErrSignInAgain)
}

// tokenAnswer is GitHub's answer to a token request: the tokens, or an error
// word with a 200 status, which is how GitHub refuses one.
type tokenAnswer struct {
	AccessToken           string `json:"access_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	TokenType             string `json:"token_type"`
	Error                 string `json:"error"`
}

// token posts one token request. refused is what an answer naming an error is.
func (u *UserAuth) token(ctx context.Context, form url.Values, now time.Time, refused error) (UserToken, error) {
	ctx, cancel := context.WithTimeout(ctx, u.request)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.web+"/login/oauth/access_token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return UserToken{}, fmt.Errorf("github: build the token request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "billet")

	resp, err := u.client.Do(req)
	if err != nil {
		return UserToken{}, fmt.Errorf("github: the token request failed: %s", transportClass(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPolicyResponse+1))
	switch {
	case err != nil:
		return UserToken{}, fmt.Errorf("%w: the token answer broke off", errNoAnswer)
	case len(body) > maxPolicyResponse:
		return UserToken{}, fmt.Errorf("%w: the token answer exceeds %d bytes", errNoAnswer, maxPolicyResponse)
	}

	// GITHUB REFUSES A TOKEN REQUEST TWO WAYS, measured 2026-11-29 (the sign-in
	// record): a code exchanged with the wrong PKCE verifier answers 400 with
	// {"error":"invalid_grant"}, and a spent refresh token answers 200 with
	// {"error":"bad_refresh_token"}. Either is a refusal; any other status, or a
	// 400 without an error word, is could-not-tell.
	var a tokenAnswer
	decodeErr := json.Unmarshal(body, &a)
	switch {
	case resp.StatusCode == http.StatusBadRequest && decodeErr == nil && a.Error != "":
	case resp.StatusCode != http.StatusOK:
		// NOT GITHUB'S BODY, which can echo what was sent: the status alone.
		return UserToken{}, fmt.Errorf("github: the token request answered %d", resp.StatusCode)
	case decodeErr != nil:
		return UserToken{}, fmt.Errorf("%w: the token answer is not JSON", errNoAnswer)
	}

	switch {
	case a.Error != "" && refusals(refused)[a.Error]:
		// THE ERROR WORD ALONE, one of the few named below; its description is not
		// repeated.
		return UserToken{}, fmt.Errorf("%w: %s", refused, strconv.Quote(a.Error))
	case a.Error != "":
		// ANY OTHER WORD IS NOT THE PERSON REFUSED, and is not repeated, since it is
		// GitHub's text: an App's credentials or settings GitHub does not take say
		// nothing of what the person may do, and on a refresh a refusal would end
		// their sessions and every grant they approved.
		return UserToken{}, fmt.Errorf("%w: GitHub refused the token request for a reason that is not the "+
			"person's", errNoAnswer)
	case a.AccessToken == "" || !strings.EqualFold(a.TokenType, "bearer"):
		return UserToken{}, fmt.Errorf("%w: the token answer carries no bearer token", errNoAnswer)
	}

	t := UserToken{Access: UserCredential(a.AccessToken), Refresh: UserCredential(a.RefreshToken)}
	if a.ExpiresIn > 0 {
		t.ExpiresAt = now.Add(time.Duration(a.ExpiresIn) * time.Second)
	}
	if a.RefreshTokenExpiresIn > 0 && a.RefreshToken != "" {
		t.RefreshExpiresAt = now.Add(time.Duration(a.RefreshTokenExpiresIn) * time.Second)
	}

	return t, nil
}

// refreshRefusals are the refresh errors that refuse the person, as measured on
// 2026-11-29 (the sign-in record): bad_refresh_token, whose description reads
// "incorrect or expired". What a refresh answers after the person revoked the
// App's authorisation is not measured yet; until it is, any other word is
// could-not-tell, since a refresh refused ends the person's sessions and every
// grant they approved. exchangeRefusals are the exchange's: invalid_grant,
// measured for a wrong PKCE verifier, and bad_verification_code, GitHub's word for
// a code that is wrong or spent, which refuses that sign-in alone.
var (
	refreshRefusals  = map[string]bool{"bad_refresh_token": true}
	exchangeRefusals = map[string]bool{"invalid_grant": true, "bad_verification_code": true}
)

// refusals is the words that refuse a token request answered with refused.
func refusals(refused error) map[string]bool {
	if errors.Is(refused, ErrSignInAgain) {
		return refreshRefusals
	}

	return exchangeRefusals
}

// User is who a token is for. A token GitHub refuses is ErrSignInAgain.
func (u *UserAuth) User(ctx context.Context, t UserToken) (SignInUser, error) {
	body, err := u.get(ctx, t, u.api+"/user")
	if err != nil {
		return SignInUser{}, err
	}

	var got struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.Login == "" || got.ID <= 0 {
		return SignInUser{}, fmt.Errorf("%w: GitHub's answer for the signed-in user names nobody", errNoAnswer)
	}

	return SignInUser(got), nil
}

// VisibleRepositories is every repository, owner/name, that the person may see
// through the sign-in App's installations: GitHub's own intersection of what
// the App is installed on and what the person has access to. Read whole or not
// at all: a page that fails, or more than one read takes, is an error, never a
// shorter list.
func (u *UserAuth) VisibleRepositories(ctx context.Context, t UserToken) ([]string, error) {
	var installations []int64

	for page := 1; ; page++ {
		if page > maxInstallationPages {
			return nil, ErrTooManyRepositories
		}

		body, err := u.get(ctx, t, fmt.Sprintf("%s/user/installations?per_page=%d&page=%d", u.api, signInPage, page))
		if err != nil {
			return nil, err
		}

		var got struct {
			TotalCount    *int `json:"total_count"`
			Installations []struct {
				ID int64 `json:"id"`
			} `json:"installations"`
		}
		if err := json.Unmarshal(body, &got); err != nil || got.TotalCount == nil {
			return nil, fmt.Errorf("%w: GitHub's list of the person's installations is not one", errNoAnswer)
		}
		for _, i := range got.Installations {
			if i.ID <= 0 {
				return nil, fmt.Errorf("%w: GitHub listed an installation with no id", errNoAnswer)
			}
			// LISTED TWICE, the pages overlap, and a count that reaches the total may
			// still have missed one: could-not-tell, never a shorter list.
			if slices.Contains(installations, i.ID) {
				return nil, fmt.Errorf("%w: GitHub listed one installation twice", errNoAnswer)
			}
			installations = append(installations, i.ID)
		}
		if done, err := listEnded(len(got.Installations), len(installations), *got.TotalCount); done {
			if err != nil {
				return nil, err
			}

			break
		}
	}

	var repos []string

	for _, id := range installations {
		seen, err := u.installationRepositories(ctx, t, id)
		if err != nil {
			return nil, err
		}
		repos = append(repos, seen...)
	}

	return repos, nil
}

// installationRepositories is the repositories of one installation the person
// may see, whole.
func (u *UserAuth) installationRepositories(ctx context.Context, t UserToken, id int64) ([]string, error) {
	var repos []string

	for page := 1; ; page++ {
		if page > maxRepositoryPages {
			return nil, ErrTooManyRepositories
		}

		body, err := u.get(ctx, t, fmt.Sprintf("%s/user/installations/%d/repositories?per_page=%d&page=%d",
			u.api, id, signInPage, page))
		if err != nil {
			return nil, err
		}

		var got struct {
			TotalCount   *int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if err := json.Unmarshal(body, &got); err != nil || got.TotalCount == nil {
			return nil, fmt.Errorf("%w: GitHub's list of an installation's repositories is not one", errNoAnswer)
		}
		for _, r := range got.Repositories {
			owner, name, ok := strings.Cut(r.FullName, "/")
			if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
				return nil, fmt.Errorf("%w: GitHub listed a repository that is not owner/name", errNoAnswer)
			}
			if slices.ContainsFunc(repos, func(seen string) bool { return strings.EqualFold(seen, r.FullName) }) {
				return nil, fmt.Errorf("%w: GitHub listed one repository twice", errNoAnswer)
			}
			repos = append(repos, r.FullName)
		}
		if done, err := listEnded(len(got.Repositories), len(repos), *got.TotalCount); done {
			return repos, err
		}
	}
}

// listEnded says a paged list is over after a page of n, with read items in all
// and GitHub's stated total: over when the page was short or the total is
// reached. A list that ended with other than the total it stated is not read as
// complete: a short or contradictory answer is could-not-tell, never a shorter
// scope.
func listEnded(n, read, total int) (bool, error) {
	switch {
	case read > total:
		return true, fmt.Errorf("%w: GitHub listed more than the total it stated", errNoAnswer)
	case read == total:
		return true, nil
	case n < signInPage:
		return true, fmt.Errorf("%w: GitHub's list ended short of the total it stated", errNoAnswer)
	}

	return false, nil
}

// get reads one document with the person's token. 401 is ErrSignInAgain; any
// other status but 200, and any failure, is could-not-tell, with GitHub's
// message (never its body) and the token kept out of it.
func (u *UserAuth) get(ctx context.Context, t UserToken, endpoint string) ([]byte, error) {
	if t.Access == "" {
		return nil, ErrSignInAgain
	}

	status, _, body, err := exchange(ctx, u.client, u.request, http.MethodGet, endpoint, t.Access.Reveal(), nil)
	switch {
	case err != nil:
		return nil, fmt.Errorf("github: read %s: %w", pathOf(endpoint), err)
	case status == http.StatusUnauthorized:
		return nil, ErrSignInAgain
	case status != http.StatusOK:
		return nil, fmt.Errorf("github: read %s: %w", pathOf(endpoint), apiErrorWithout(status, body, t.Access.Reveal()))
	case carries(body, t.Access.Reveal()):
		return nil, fmt.Errorf("github: read %s: the answer carried the person's token, so it is not read",
			pathOf(endpoint))
	}

	return body, nil
}

// pathOf is an endpoint's path, which is all an error names of it.
func pathOf(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Path
	}

	return "an endpoint"
}
