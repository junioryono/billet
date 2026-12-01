package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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

// Format renders [redacted] under every verb, fmt's diagnostics included.
func (c UserCredential) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "[redacted]"); err != nil {
		return
	}
}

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
type UserAuth struct { //nolint:recvcheck // the redacting renderers are value receivers so a UserAuth formatted by value redacts too; its other methods are the client's
	clientID string
	secret   ClientSecret
	web, api string
	client   *http.Client
	request  time.Duration
}

// String, GoString and Format render nothing of the App's client secret: fmt
// does not call the secret's own renderers through an unexported field.
func (UserAuth) String() string   { return "[redacted]" }
func (UserAuth) GoString() string { return "[redacted]" }
func (UserAuth) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "[redacted]"); err != nil {
		return
	}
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

// String, GoString and Format render nothing of an answer's tokens.
func (tokenAnswer) String() string   { return "[redacted]" }
func (tokenAnswer) GoString() string { return "[redacted]" }

// LogValue and MarshalJSON render nothing of an answer's tokens either: a log line
// or a serialised answer is as far from a person's eyes as fmt.
func (tokenAnswer) LogValue() slog.Value         { return slog.StringValue("[redacted]") }
func (tokenAnswer) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (tokenAnswer) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "[redacted]"); err != nil {
		return
	}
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
	if decodeErr == nil && !uniqueKeys(body) {
		decodeErr = errors.New("the token answer names a member twice")
	}
	switch {
	case resp.StatusCode == http.StatusBadRequest && decodeErr == nil && a.Error != "":
	case resp.StatusCode != http.StatusOK:
		// NOT GITHUB'S BODY, which can echo what was sent: the status alone.
		return UserToken{}, fmt.Errorf("github: the token request answered %d", resp.StatusCode)
	case decodeErr != nil:
		return UserToken{}, fmt.Errorf("%w: the token answer is not JSON", errNoAnswer)
	}

	switch {
	case a.Error != "" && refusals(refused)[a.Error] == resp.StatusCode && a.AccessToken == "" &&
		a.RefreshToken == "":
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
// 2026-11-29 (the sign-in record): bad_refresh_token on a 200, whose description
// reads "incorrect or expired". What a refresh answers after the person revoked
// the App's authorisation is not measured yet; until it is, any other answer is
// could-not-tell, since a refresh refused ends the person's sessions and every
// grant they approved. exchangeRefusals are the exchange's: invalid_grant on a
// 400, measured for a wrong PKCE verifier. Any other word an exchange gets is
// could-not-tell too, until it is measured.
var (
	refreshRefusals  = map[string]int{"bad_refresh_token": http.StatusOK}
	exchangeRefusals = map[string]int{"invalid_grant": http.StatusBadRequest}
)

// refusals is the words that refuse a token request answered with refused, each
// with the status GitHub was measured to give it: a word on another status, or
// beside a token, is not the refusal measured.
func refusals(refused error) map[string]int {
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
	if err := json.Unmarshal(body, &got); err != nil || !uniqueKeys(body) || got.Login == "" || got.ID <= 0 {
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

	total := -1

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
			Installations *[]struct {
				ID int64 `json:"id"`
			} `json:"installations"`
		}
		// AN ANSWER WITHOUT ITS LIST, or whose total moved between pages, is not a
		// list GitHub gave whole: could-not-tell, never an empty one.
		if err := json.Unmarshal(body, &got); err != nil || !uniqueKeys(body) || got.TotalCount == nil ||
			got.Installations == nil ||
			(total >= 0 && *got.TotalCount != total) {
			return nil, fmt.Errorf("%w: GitHub's list of the person's installations is not one", errNoAnswer)
		}
		total = *got.TotalCount
		for _, i := range *got.Installations {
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
		if done, err := listEnded(len(*got.Installations), len(installations), total); done {
			if err != nil {
				return nil, err
			}

			break
		}
	}

	var repos []string

	// ONE REPOSITORY ONCE across the whole read, without regard to case, as GitHub
	// compares names, and judged as each page arrives: listed twice, the pages or
	// the installations overlap, and a count that reaches its total may still have
	// missed one.
	seen := map[string]bool{}
	for _, id := range installations {
		listed, err := u.installationRepositories(ctx, t, id, seen)
		if err != nil {
			return nil, err
		}
		repos = append(repos, listed...)
	}

	return repos, nil
}

// repositoryName is the shape of a repository's full name, and no claim about
// which characters GitHub allows in one: an owner and a name, neither empty, each
// of printable ASCII other than a space and a slash, so nothing a later step trims
// or folds (Unicode's spaces and case folds included) makes a malformed answer read
// as a served repository. Neither part is . or .. either (validName).
var repositoryName = regexp.MustCompile(`^[\x21-\x2e\x30-\x7e]+/[\x21-\x2e\x30-\x7e]+$`)

// validName is a repository's full name of repositoryName's shape whose parts are
// not . or ..: a path segment, never a repository.
func validName(full string) bool {
	if !repositoryName.MatchString(full) {
		return false
	}
	owner, name, _ := strings.Cut(full, "/")

	return owner != "." && owner != ".." && name != "." && name != ".."
}

// uniqueKeys says body is a JSON object in which no object, at any depth, names a
// member twice, case aside, and every member's name is ASCII, so Go's decoder,
// which folds Unicode's cases, reads no two into one field: an answer that does is
// contradictory, and nothing is decided from it.
func uniqueKeys(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	if !uniqueWithin(dec, json.Delim('{'), 1) {
		return false
	}
	_, err := dec.Token()

	return errors.Is(err, io.EOF)
}

// maxAnswerDepth bounds how deep uniqueWithin follows an answer: GitHub's are two
// or three objects deep.
const maxAnswerDepth = 16

// uniqueWithin reads the rest of the object or array open began, to its close.
func uniqueWithin(dec *json.Decoder, open json.Delim, depth int) bool {
	if depth > maxAnswerDepth {
		return false
	}

	seen := map[string]bool{}
	for dec.More() {
		if open == json.Delim('{') {
			tok, err := dec.Token()
			key, ok := tok.(string)
			if err != nil || !ok || !isASCII(key) || seen[strings.ToLower(key)] {
				return false
			}
			seen[strings.ToLower(key)] = true
		}

		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if d, ok := tok.(json.Delim); ok && !uniqueWithin(dec, d, depth+1) {
			return false
		}
	}
	_, err := dec.Token()

	return err == nil
}

// isASCII says s is ASCII alone.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

// installationRepositories is the repositories of one installation the person
// may see, whole.
func (u *UserAuth) installationRepositories(ctx context.Context, t UserToken, id int64, seen map[string]bool,
) ([]string, error) {
	var repos []string

	total := -1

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
			Repositories *[]struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if err := json.Unmarshal(body, &got); err != nil || !uniqueKeys(body) || got.TotalCount == nil ||
			got.Repositories == nil ||
			(total >= 0 && *got.TotalCount != total) {
			return nil, fmt.Errorf("%w: GitHub's list of an installation's repositories is not one", errNoAnswer)
		}
		total = *got.TotalCount
		for _, r := range *got.Repositories {
			if !validName(r.FullName) {
				return nil, fmt.Errorf("%w: GitHub listed a repository that is not owner/name", errNoAnswer)
			}
			key := strings.ToLower(r.FullName)
			if seen[key] {
				return nil, fmt.Errorf("%w: GitHub listed one repository twice", errNoAnswer)
			}
			seen[key] = true
			repos = append(repos, r.FullName)
		}
		if done, err := listEnded(len(*got.Repositories), len(repos), total); done {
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
