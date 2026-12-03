package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// RunnerGroupPolicyClient reads the GitHub-side state needed to protect pools.
// Its implementation is hidden so credential-bearing values cannot be copied
// out and rendered without the redaction methods below.
type RunnerGroupPolicyClient interface {
	ValidateTrustedRunnerGroup(ctx context.Context, groupID int, wantWorkflows []string) error
	// ValidateRunnerGroupReach asks only whether a group can be assigned a job
	// at all. It is the half of the trusted validation that applies to EVERY
	// tier, including an untrusted one, which lives in the default group and was
	// asked nothing.
	ValidateRunnerGroupReach(ctx context.Context, groupID int) error
	// ValidatePrivatePool proves GitHub keeps every public repository out of the
	// pool: for an organization, that group groupID does not allow public
	// repositories; for a repository target, that the repository is not public
	// (groupID is ignored). It is what lets a docker tier take untrusted work.
	ValidatePrivatePool(ctx context.Context, groupID int) error
	InspectScaleSetRunner(ctx context.Context, runnerName string, runnerID int64) (RunnerRecovery, error)
	// FindRunnerGroupID resolves a name so a caller holding only the App
	// credentials can validate a group, which is what lets `billet check` reach
	// the same verdict the server does without an Actions-tenant client.
	FindRunnerGroupID(ctx context.Context, name string) (int, bool, error)
}

// RunnerRecovery reports whether an exact legacy scale-set registration exists
// and is still busy. A zero value means it is absent.
type RunnerRecovery struct {
	RunnerID int64
	Present  bool
	Busy     bool
	// Online is GitHub's `status`: whether the runner holds a connection it could
	// be given a job over. Meaningful only when Present.
	Online bool
}

type runnerGroupPolicyClient struct {
	client         *http.Client
	request        time.Duration
	base           string
	target         Target
	appID          int64
	installationID int64

	// tokens is where this client's installation tokens come from, nil when it
	// was built with no credential.
	tokens TokenSource

	// rest is the installation's REST budget as GitHub last stated it, and who
	// is told of each request; see restbudget.go.
	rest restAccount
}

// policyBounds limits every request the policy client makes. The policy is read
// before every JIT mint, so a request nothing bounds holds its target's
// registrations for as long as the connection stays silent.
type policyBounds struct {
	dial, tlsHandshake, responseHeader time.Duration
	// request is the context bound on one exchange and overall the HTTP
	// client's, each end to end with the body included. Either alone would do;
	// both are set so a request reaching the client by some other path is
	// bounded too.
	request, overall time.Duration
	// pingAfter and pingTimeout close a silent HTTP/2 connection rather than
	// reusing it, as the scale-set client does (#205).
	pingAfter, pingTimeout time.Duration
}

var defaultPolicyBounds = policyBounds{
	dial:           10 * time.Second,
	tlsHandshake:   10 * time.Second,
	responseHeader: 20 * time.Second,
	request:        requestTimout,
	overall:        requestTimout,
	pingAfter:      30 * time.Second,
	pingTimeout:    15 * time.Second,
}

// maxPolicyResponse is the largest body the policy client reads. A longer one
// is not read as an answer: a prefix of it can be a valid document that says
// something the whole does not.
const maxPolicyResponse = 1 << 20

// errNoAnswer marks a policy request GitHub did not answer whole: a body that
// stalled or broke mid-read, a body past maxPolicyResponse, or a wait for the
// token exchange the caller abandoned. Undecided reads it as could-not-tell.
var errNoAnswer = errors.New("github: GitHub did not answer in full")

// errNotSent marks a request that could not be built, which drew on no budget.
var errNotSent = errors.New("github: the request was not sent")

// ErrNotSent marks a request that never left: it could not be built, or no
// installation token could be had for it. Nothing it asked for can have happened.
var ErrNotSent = errNotSent

// NewRunnerGroupPolicyClientAt builds the policy client for one target on the
// REST API at base, on an HTTP client of its own.
//
// AN EMPTY BASE MEANS THE REAL GITHUB, which is what every production caller
// passes and what no test ever did.
//
// `cmd/billet`'s githubAPIBase is a var whose zero value selects the default, so
// a test can point it at a fake; VerifyAppAt honours that and this did not. The
// result was a URL with no scheme or host — `Post "/app/installations/…"` — so
// the runner-group check FAILED on every real deployment and passed in every
// test, because the tests are the only callers that set a base.
//
// That check exists because a misconfigured runner group was the first failure
// two operators hit on a fresh host, and it could not have caught one.
//
// A REPOSITORY TARGET GETS A CLIENT TOO, because runner recovery
// (InspectScaleSetRunner) lists the target's runners, which a repository has;
// every runner-group question on such a client answers ErrNoRunnerGroups.
func NewRunnerGroupPolicyClientAt(base string, target Target, appID, installationID int64,
	privateKey []byte,
) RunnerGroupPolicyClient {
	if base == "" {
		base = apiBase
	}

	return newRunnerGroupPolicyClient(defaultPolicyBounds, base, target, appID, installationID, privateKey)
}

// NewRunnerGroupPolicyClientWith is the policy client on tokens a source hands it,
// for a deployment holding no App key of its own. An empty base means the real
// GitHub.
func NewRunnerGroupPolicyClientWith(base string, target Target, appID, installationID int64,
	tokens TokenSource,
) RunnerGroupPolicyClient {
	if base == "" {
		base = apiBase
	}

	c := newRunnerGroupPolicyClient(defaultPolicyBounds, base, target, appID, installationID, nil)
	c.tokens = tokens

	return c
}

func newRunnerGroupPolicyClient(bounds policyBounds, base string, target Target, appID,
	installationID int64, privateKey []byte,
) *runnerGroupPolicyClient {
	c := &runnerGroupPolicyClient{client: newPolicyHTTPClient(bounds), request: bounds.request,
		base: base, target: target, appID: appID, installationID: installationID}
	c.client.CheckRedirect = c.rest.redirected

	// ON THE CLIENT'S OWN CONNECTIONS, so a token exchange reuses the socket its
	// reads hold and the redirect rule above covers it too; and NARROWED TO A
	// REPOSITORY TARGET'S ONE REPOSITORY, whatever else its App is installed on.
	if len(privateKey) > 0 {
		c.tokens = newAppKeyTokens(c.client, c.request, base, appID, installationID, privateKey,
			RepositoryScope(target))
	}

	return c
}

// newPolicyHTTPClient builds a client and transport of the policy client's own,
// so it shares neither the process-wide default transport nor another target's
// connections.
func newPolicyHTTPClient(b policyBounds) *http.Client {
	return &http.Client{
		Timeout: b.overall,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           policyDialer(b).DialContext,
			TLSHandshakeTimeout:   b.tlsHandshake,
			ResponseHeaderTimeout: b.responseHeader,
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          10,
			ForceAttemptHTTP2:     true,
			HTTP2:                 &http.HTTP2Config{SendPingTimeout: b.pingAfter, PingTimeout: b.pingTimeout},
		},
	}
}

func policyDialer(b policyBounds) *net.Dialer {
	return &net.Dialer{Timeout: b.dial, KeepAlive: 30 * time.Second}
}

// exchange sends one request under the per-request bound and returns the
// status, the headers and the whole body. A transport failure comes back as the
// client's *url.Error, with no status, and a body not read whole as errNoAnswer,
// both undecided; the status and headers of an answer whose body broke off are
// still returned, because they state the budget the request drew on.
func (c *runnerGroupPolicyClient) exchange(ctx context.Context, method, endpoint, bearer string,
) (int, http.Header, []byte, error) {
	return exchange(ctx, c.client, c.request, method, endpoint, bearer, nil)
}

// exchange is one request on client under request's bound, with a JSON body when
// one is given.
func exchange(ctx context.Context, client *http.Client, request time.Duration, method, endpoint, bearer string,
	sent []byte,
) (int, http.Header, []byte, error) {
	return exchangeAccept(ctx, client, request, method, endpoint, bearer, sent, "")
}

// exchangeAccept is exchange asking for the media type accept, empty for GitHub's JSON.
func exchangeAccept(ctx context.Context, client *http.Client, request time.Duration, method, endpoint, bearer string,
	sent []byte, accept string,
) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, request)
	defer cancel()

	var content io.Reader = http.NoBody
	if len(sent) > 0 {
		content = bytes.NewReader(sent)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, content)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: build request: %w", errNotSent, err)
	}

	setAPIHeaders(req)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	if len(sent) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		// A REDIRECT THE CLIENT REFUSED TO FOLLOW is still an answer, the only
		// error the client returns one with, its body already closed.
		if resp != nil {
			return resp.StatusCode, resp.Header, nil, withoutBearerText(err, bearer)
		}

		return 0, nil, nil, withoutBearerText(err, bearer)
	}
	defer resp.Body.Close()

	// WHAT ARRIVED IS RETURNED WITH THE ERROR when the body breaks off or runs over:
	// never an answer to read, but a mint must find a token in it to revoke one that
	// was issued. A caller that reads a body checks the error first.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPolicyResponse+1))
	if err != nil {
		// A TRAILER THE CLIENT COULD NOT PARSE is quoted in its error, so the
		// bearer is replaced here as in a transport error.
		return resp.StatusCode, resp.Header, body, fmt.Errorf("%w: the response broke off: %w", errNoAnswer,
			withoutBearerText(err, bearer))
	}

	if len(body) > maxPolicyResponse {
		return resp.StatusCode, resp.Header, body, fmt.Errorf("%w: the response exceeds %d bytes", errNoAnswer,
			maxPolicyResponse)
	}

	return resp.StatusCode, resp.Header, body, nil
}

// get reads one document with the installation token, refusing any status but
// 200 with GitHub's own error.
func (c *runnerGroupPolicyClient) get(ctx context.Context, token, endpoint, operation string,
) ([]byte, error) {
	status, header, body, err := c.exchange(withRESTOperation(ctx, operation), http.MethodGet, endpoint, token)
	if !errors.Is(err, errNotSent) {
		c.rest.answered(operation, status, header, time.Now())
	}
	if err != nil {
		return nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("github: %s: %w", operation, apiErrorWithout(status, body, token))
	}
	// AN ANSWER THAT CARRIES THE TOKEN IS NOT READ AT ALL: every string in it
	// can reach an operator's output, as a job's name or inside an error about a
	// field that did not parse, and no redaction of one path covers the next.
	if carries(body, token) || c.carriesAJWT(body) {
		return nil, fmt.Errorf("github: %s: the answer carried the request's credential, or could not "+
			"be checked for it, so it is not read", operation)
	}

	return body, nil
}

// sentJWTRetention is how long a sent JWT is remembered: as long as GitHub could
// still accept it, backdated as it is signed, with a minute's skew.
const sentJWTRetention = appJWTLifetime + appJWTBackdate + time.Minute

// maxSentCredentials bounds the memory of the credentials a source remembers. A JWT
// is signed at most once a second and a token is minted far less often, so the
// retention windows hold fewer than this.
const maxSentCredentials = 1024

// carriesAJWT reports whether a body holds a JWT this client's own source sent. A
// source with no key signed none.
func (c *runnerGroupPolicyClient) carriesAJWT(body []byte) bool {
	source, ok := c.tokens.(appKeyTokens)

	return ok && source.carriesCredential(body)
}

// carries reports whether a body holds bearer, as it was sent or in any JSON
// string once decoded, where an escape can hide it from a byte search.
func carries(body []byte, bearer string) bool { return carriesAny(body, []string{bearer}) }

// carriesAny reports whether a body holds any of bearers, in one scan of it. With
// none to look for, it carries none.
func carriesAny(body []byte, bearers []string) bool {
	bearers = slices.DeleteFunc(slices.Clone(bearers), func(b string) bool { return b == "" })
	if len(bearers) == 0 {
		return false
	}
	for _, bearer := range bearers {
		if bytes.Contains(body, []byte(bearer)) {
			return true
		}
	}
	// EVERY STRING TOKEN IS SCANNED AS THE DECODER MEETS IT, keys included, never
	// a decoded value: decoding into a map keeps only the last of two equal keys,
	// while a typed decode after this keeps what the first one set. A body that
	// cannot be scanned to its end is treated as carrying the bearer, since the
	// typed decode ignores what it does not know and failing open would let an
	// escaped bearer through. Numbers stay text, so a huge one is not a failure.
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	depth, values := 0, 0
	for {
		tok, err := dec.Token()
		// THE END IS THE END ONLY OUTSIDE EVERY VALUE, and only after one: the
		// decoder answers io.EOF inside an object cut short as well.
		if errors.Is(err, io.EOF) {
			return depth != 0 || values == 0
		}
		if err != nil {
			return true
		}
		switch tok := tok.(type) {
		case json.Delim:
			if tok == '{' || tok == '[' {
				depth++
			} else {
				depth--
			}
		case string:
			for _, bearer := range bearers {
				if strings.Contains(tok, bearer) {
					return true
				}
			}
		}
		if depth == 0 {
			values++
		}
	}
}

// bearerScrubbed is a transport error whose text named the bearer, rendered
// without it. It unwraps to the original, so Undecided still reads the
// *url.Error, and its own text is what any wrapper prints.
type bearerScrubbed struct {
	err  error
	text string
}

func (e *bearerScrubbed) Error() string { return e.text }
func (e *bearerScrubbed) Unwrap() error { return e.err }

// withoutBearerText is a transport or body-read error described by its class
// rather than its text, because its text can carry what the server sent: a
// redirect's Location the client could not follow, a trailer it could not
// parse, a host name a redirect chose, a certificate's names. A server can
// put the bearer there in any encoding, so no replacement of the bearer is
// enough; the text is not shown at all. What is shown is the class, from
// billet's own words and the error's Go type, and the error unwraps to the
// original, so Undecided and errors.Is still read it.
func withoutBearerText(err error, _ string) error {
	return &bearerScrubbed{err: err, text: "the request failed: " + transportClass(err)}
}

// fixedTransportTexts are net/http's own words for the bounds it enforces,
// which no server chooses any part of, and which say which bound ended a
// request.
var fixedTransportTexts = []string{
	"net/http: timeout awaiting response headers",
	"net/http: TLS handshake timeout",
	"net/http: request canceled",
	"net/http: request canceled while waiting for connection",
}

// transportClass names what kind of failure err is, in words no server chose.
func transportClass(err error) string {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if slices.Contains(fixedTransportTexts, e.Error()) {
			return e.Error()
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "context canceled"
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return "timed out"
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns != nil {
		return "a host name did not resolve"
	}
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return "the connection failed (" + op.Op + ")"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "the answer broke off"
	}
	inner := err
	if u, ok := errors.AsType[*url.Error](err); ok && u.Err != nil {
		inner = u.Err
	}

	return fmt.Sprintf("%T, whose detail is not shown because it can carry the server's text", inner)
}

// apiErrorWithout is apiError for a request that carried bearer, keeping of
// the body only what can be shown without it, because apiError keeps GitHub's
// message and an operator command prints it: a server that echoed the
// Authorization header would otherwise put the credential in the output.
//
// ONLY A DECODED JSON STRING IS KEPT. GitHub answers an error with a JSON
// object whose `message` is a string; that string, decoded and with the bearer
// replaced, is the message. Any other body (not a JSON object, or one with no
// string message) is described by its length and not shown, since text that
// was never decoded can hold the bearer in an escape (`i`) that no
// replacement sees, and a cut through it leaves a prefix none matches.
func apiErrorWithout(status int, body []byte, bearer string) error {
	message := fmt.Sprintf("an answer that is not GitHub's error shape (%d bytes, not shown)", len(body))
	var fields map[string]any
	if json.Unmarshal(body, &fields) == nil {
		if decoded, ok := fields["message"].(string); ok && decoded != "" {
			message = decoded
		}
	}
	if bearer != "" {
		message = strings.ReplaceAll(message, bearer, "[redacted]")
	}
	// THROUGH apiError, so a throttle is still read from the message.
	shown, err := json.Marshal(map[string]string{"message": message})
	if err != nil {
		return &APIError{Status: status, Message: message}
	}

	return apiError(status, shown)
}

// configured reports whether this client can authenticate at all.
func (c *runnerGroupPolicyClient) configured() bool {
	return c != nil && !c.target.IsZero() && c.appID > 0 && c.installationID > 0 && c.tokens != nil
}

// groupsOrRefuse is the guard every runner-group method starts with: a
// repository target has no groups to ask about.
func (c *runnerGroupPolicyClient) groupsOrRefuse() error {
	if c.target.Scope() == ScopeRepository {
		return fmt.Errorf("%w (target %s)", ErrNoRunnerGroups, c.target)
	}

	return nil
}

// ErrRunnerGroupNotFound reports that no runner group carries a given name.
var ErrRunnerGroupNotFound = errors.New("github: runner group not found")

// ValidateTrustedRunnerGroup requires GitHub's exact workflow restriction.
func (c *runnerGroupPolicyClient) ValidateTrustedRunnerGroup(ctx context.Context, groupID int,
	wantWorkflows []string,
) error {
	if !c.configured() {
		return fmt.Errorf("github: trusted runner-group validation is not configured")
	}
	if err := c.groupsOrRefuse(); err != nil {
		return err
	}
	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/%d", c.target.runnerGroupsEndpoint(c.base), groupID)
	body, err := c.get(ctx, token, endpoint, "get runner-group policy")
	if err != nil {
		return err
	}
	var policy struct {
		RestrictedToWorkflows bool     `json:"restricted_to_workflows"`
		SelectedWorkflows     []string `json:"selected_workflows"`
		Visibility            string   `json:"visibility"`
	}
	if err := json.Unmarshal(body, &policy); err != nil {
		return fmt.Errorf("github: decode runner-group policy: %w", err)
	}
	if !policy.RestrictedToWorkflows {
		return fmt.Errorf("github: runner group %d is not restricted to selected workflows", groupID)
	}

	// THE REACH RULE IS THE SAME ONE EVERY TIER NEEDS, so it is asked here
	// through the function an untrusted tier's check calls too, with the token
	// and the visibility this request already fetched rather than fetching them
	// twice.
	if err := c.checkRunnerGroupReach(ctx, token, groupID, policy.Visibility); err != nil {
		return err
	}

	want := slices.Clone(wantWorkflows)
	got := slices.Clone(policy.SelectedWorkflows)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return fmt.Errorf("github: runner group %d allows workflows %v, want exactly %v", groupID,
			got, want)
	}
	return nil
}

// ValidateRunnerGroupReach asks whether a group can be assigned a job at all,
// and nothing else about its policy.
//
// THIS IS THE HALF EVERY TIER NEEDS. An untrusted tier lives in the default
// group, which the trusted validation refuses outright and therefore never
// examines, so `billet check` asked nothing about it: the acceptance lane's
// third run sat queued for its whole window against a default group that
// granted no repository, with every surface reporting healthy.
func (c *runnerGroupPolicyClient) ValidateRunnerGroupReach(ctx context.Context, groupID int) error {
	if !c.configured() {
		return fmt.Errorf("github: runner-group validation is not configured")
	}

	if err := c.groupsOrRefuse(); err != nil {
		return err
	}

	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}

	visibility, err := c.runnerGroupVisibility(ctx, token, groupID)
	if err != nil {
		return err
	}

	return c.checkRunnerGroupReach(ctx, token, groupID, visibility)
}

// checkRunnerGroupReach is the rule itself, taking a visibility its caller has
// already read so the trusted path does not fetch the group twice.
//
// A GROUP THAT GRANTS NO REPOSITORY ROUTES NOTHING, AND SAYS SO NOWHERE.
//
// With visibility "selected" and an empty repository list, GitHub silently never
// assigns a job: the scale set registers, the listener advertises, and every
// surface reports healthy while the job queues forever with no runner group
// attached. Measured twice on a real organization — once at the cost of an hour,
// and again by the acceptance lane, which waited out its whole window against
// the DEFAULT group in exactly this state.
//
// The assertion is deliberately just "not empty" rather than matching a
// workflow's repository against the grant. Empty is unambiguous and cannot
// produce a false refusal; per-workflow matching would have to parse the
// owner/repo out of every selected_workflows entry and would refuse a working
// deployment the day that format admits a shape this does not expect.
//
// It is easy to reach by accident: a REST PATCH that sets visibility to
// "selected" without re-sending selected_repository_ids clears the list.
func (c *runnerGroupPolicyClient) checkRunnerGroupReach(
	ctx context.Context, token string, groupID int, visibility string,
) error {
	if !strings.EqualFold(visibility, "selected") {
		return nil
	}

	granted, err := c.runnerGroupRepositories(ctx, token, groupID)
	if err != nil {
		return err
	}

	if granted == 0 {
		return fmt.Errorf("github: runner group %d is visible to selected repositories and "+
			"grants none, so GitHub can never assign it a job", groupID)
	}

	return nil
}

// ValidatePrivatePool refuses unless GitHub itself keeps public repositories
// out of the pool a tier's runners join.
//
// A SHARED KERNEL IS ACCEPTED ONLY FOR CODE FROM PRIVATE REPOSITORIES, and the
// proof is GitHub's setting, read before every registration, never the job's
// event or a repository list in billet.yaml: a fork's pull request against a
// public repository is anyone's code. An answer that does not carry the field
// cannot tell, and could-not-tell refuses (ADR-034).
func (c *runnerGroupPolicyClient) ValidatePrivatePool(ctx context.Context, groupID int) error {
	if !c.configured() {
		return fmt.Errorf("github: private-pool validation is not configured")
	}

	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}

	if c.target.Scope() == ScopeRepository {
		body, err := c.get(ctx, token, c.target.restPrefix(c.base), "get repository visibility")
		if err != nil {
			return err
		}

		var repo struct {
			Private    *bool  `json:"private"`
			Visibility string `json:"visibility"`
		}
		if err := json.Unmarshal(body, &repo); err != nil {
			return fmt.Errorf("github: decode repository: %w", err)
		}

		switch {
		case repo.Private == nil:
			return fmt.Errorf("github: repository %s did not say whether it is private, so billet "+
				"cannot tell whether a public repository could reach a shared kernel", c.target)
		case !*repo.Private || strings.EqualFold(repo.Visibility, "public"):
			return fmt.Errorf("github: repository %s is public, and anyone's pull request against it "+
				"would run in a container sharing this host's kernel", c.target)
		}

		return nil
	}

	endpoint := fmt.Sprintf("%s/%d", c.target.runnerGroupsEndpoint(c.base), groupID)

	body, err := c.get(ctx, token, endpoint, "get runner group")
	if err != nil {
		return err
	}

	var group struct {
		AllowsPublicRepositories *bool `json:"allows_public_repositories"`
	}
	if err := json.Unmarshal(body, &group); err != nil {
		return fmt.Errorf("github: decode runner group: %w", err)
	}

	switch {
	case group.AllowsPublicRepositories == nil:
		return fmt.Errorf("github: runner group %d did not say whether it allows public repositories, "+
			"so billet cannot tell whether a public repository could reach a shared kernel", groupID)
	case *group.AllowsPublicRepositories:
		return fmt.Errorf("github: runner group %d allows public repositories, and anyone's pull "+
			"request against one would run in a container sharing this host's kernel; untick "+
			"\"Allow public repositories\" on the group", groupID)
	}

	return nil
}

// runnerGroupVisibility reads one group's visibility, for the callers that need
// the reach rule without the trusted policy around it.
func (c *runnerGroupPolicyClient) runnerGroupVisibility(
	ctx context.Context, token string, groupID int,
) (string, error) {
	endpoint := fmt.Sprintf("%s/%d", c.target.runnerGroupsEndpoint(c.base), groupID)

	body, err := c.get(ctx, token, endpoint, "get runner group")
	if err != nil {
		return "", err
	}

	var group struct {
		Visibility string `json:"visibility"`
	}
	if err := json.Unmarshal(body, &group); err != nil {
		return "", fmt.Errorf("github: decode runner group: %w", err)
	}

	return group.Visibility, nil
}

// InspectScaleSetRunner reads the state of a registration whose name, id and
// scale-set membership were independently established through the Actions
// service. Ambiguous identities and explicit non-ephemeral records are refused.
func (c *runnerGroupPolicyClient) InspectScaleSetRunner(
	ctx context.Context, runnerName string, runnerID int64,
) (RunnerRecovery, error) {
	if !c.configured() {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery is not configured")
	}
	if runnerName == "" {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery needs a name")
	}
	if runnerID <= 0 {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery needs a valid id")
	}
	token, err := c.installationToken(ctx)
	if err != nil {
		return RunnerRecovery{}, err
	}
	query := url.Values{"name": {runnerName}, "per_page": {"100"}}
	endpoint := c.target.runnersEndpoint(c.base) + "?" + query.Encode()
	body, err := c.get(ctx, token, endpoint, "list runners for recovery")
	if err != nil {
		return RunnerRecovery{}, err
	}
	type runnerRecord struct {
		ID        *int64  `json:"id"`
		Name      *string `json:"name"`
		Status    *string `json:"status"`
		Busy      *bool   `json:"busy"`
		Ephemeral *bool   `json:"ephemeral"`
	}
	var listed struct {
		TotalCount *int            `json:"total_count"`
		Runners    *[]runnerRecord `json:"runners"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		return RunnerRecovery{}, fmt.Errorf("github: decode runners for recovery: %w", err)
	}
	if listed.TotalCount == nil || listed.Runners == nil {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery response was incomplete")
	}
	if *listed.TotalCount < 0 || *listed.TotalCount != len(*listed.Runners) {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery response was incomplete: total_count=%d runners=%d",
			*listed.TotalCount, len(*listed.Runners))
	}
	var exact []runnerRecord
	for _, runner := range *listed.Runners {
		if runner.Name == nil {
			return RunnerRecovery{}, fmt.Errorf("github: runner recovery response contained an incomplete runner")
		}
		if *runner.Name == runnerName {
			exact = append(exact, runner)
		}
	}
	if len(exact) == 0 {
		return RunnerRecovery{}, nil
	}
	if len(exact) != 1 {
		return RunnerRecovery{}, fmt.Errorf("github: found %d runners named %q; refusing ambiguous recovery",
			len(exact), runnerName)
	}
	runner := exact[0]
	if runner.ID == nil || runner.Status == nil || runner.Busy == nil {
		return RunnerRecovery{}, fmt.Errorf("github: runner recovery response contained an incomplete exact runner")
	}
	if *runner.ID != runnerID {
		return RunnerRecovery{}, fmt.Errorf("github: runner %q now has id %d, not the scale-set id %d; refusing replacement identity",
			runnerName, *runner.ID, runnerID)
	}
	if runner.Ephemeral != nil && !*runner.Ephemeral {
		return RunnerRecovery{}, fmt.Errorf("github: runner %q is not ephemeral; refusing recovery",
			runnerName)
	}
	if *runner.Status != "online" && *runner.Status != "offline" {
		return RunnerRecovery{}, fmt.Errorf("github: runner %q has unexpected status %q",
			runnerName, *runner.Status)
	}
	if *runner.Busy {
		if *runner.Status != "online" {
			return RunnerRecovery{}, fmt.Errorf("github: runner %q is busy but %s; refusing recovery",
				runnerName, *runner.Status)
		}
		return RunnerRecovery{RunnerID: *runner.ID, Present: true, Busy: true, Online: true}, nil
	}
	return RunnerRecovery{RunnerID: *runner.ID, Present: true, Online: *runner.Status == "online"}, nil
}

func (c *runnerGroupPolicyClient) installationToken(ctx context.Context) (string, error) {
	token, err := c.tokens.InstallationToken(ctx)
	if err != nil {
		return "", err //nolint:wrapcheck // the source's error names the operation, and Undecided reads it through.
	}

	return token.Bearer(), nil
}

func (c *runnerGroupPolicyClient) String() string {
	if c == nil {
		return "github.RunnerGroupPolicyClient<nil>"
	}
	return fmt.Sprintf("github.RunnerGroupPolicyClient{base:%q target:%q app_id:%d installation_id:%d credentials:[redacted]}",
		c.base, c.target.Path(), c.appID, c.installationID)
}

func (c *runnerGroupPolicyClient) GoString() string { return c.String() }

func (c *runnerGroupPolicyClient) Format(f fmt.State, _ rune) {
	if _, err := f.Write([]byte(c.String())); err != nil {
		return
	}
}

func (c *runnerGroupPolicyClient) MarshalJSON() ([]byte, error) {
	if c == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		Base           string `json:"base"`
		Target         string `json:"target"`
		AppID          int64  `json:"app_id"`
		InstallationID int64  `json:"installation_id"`
		Credentials    string `json:"credentials"`
	}{c.base, c.target.Path(), c.appID, c.installationID, "[redacted]"})
}

func (c *runnerGroupPolicyClient) LogValue() slog.Value {
	if c == nil {
		return slog.StringValue("github.RunnerGroupPolicyClient<nil>")
	}
	return slog.GroupValue(
		slog.String("base", c.base), slog.String("target", c.target.Path()),
		slog.Int64("app_id", c.appID), slog.Int64("installation_id", c.installationID),
		slog.String("credentials", "[redacted]"),
	)
}

// runnerGroupRepositories counts the repositories a selected-visibility runner
// group grants. The count is all the caller needs: zero is the failure, and the
// identities behind a non-zero answer are the operator's business.
func (c *runnerGroupPolicyClient) runnerGroupRepositories(
	ctx context.Context, token string, groupID int,
) (int, error) {
	endpoint := fmt.Sprintf("%s/%d/repositories", c.target.runnerGroupsEndpoint(c.base), groupID)

	body, err := c.get(ctx, token, endpoint, "get runner-group repositories")
	if err != nil {
		return 0, err
	}

	var listed struct {
		TotalCount int `json:"total_count"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		return 0, fmt.Errorf("github: decode runner-group repositories: %w", err)
	}

	return listed.TotalCount, nil
}

// FindRunnerGroupID resolves a runner group's name to its id, and reports
// whether it is the default group.
//
// The policy client already speaks the organization REST API with an
// installation token, so this needs nothing an operator command does not
// already have — which is the point: `billet check` can validate a trusted
// tier's group without constructing the Actions-tenant client the server uses.
//
// Returns ErrRunnerGroupNotFound when no group carries the name, because "the
// group does not exist" and "the lookup failed" are different facts and only
// one of them is the operator's to fix.
func (c *runnerGroupPolicyClient) FindRunnerGroupID(ctx context.Context, name string) (int, bool, error) {
	if !c.configured() {
		return 0, false, fmt.Errorf("github: runner-group lookup is not configured")
	}

	if err := c.groupsOrRefuse(); err != nil {
		return 0, false, err
	}

	token, err := c.installationToken(ctx)
	if err != nil {
		return 0, false, err
	}

	endpoint := c.target.runnerGroupsEndpoint(c.base) + "?per_page=100"

	body, err := c.get(ctx, token, endpoint, "list runner groups")
	if err != nil {
		return 0, false, err
	}

	var listed struct {
		RunnerGroups []struct {
			ID      int    `json:"id"`
			Name    string `json:"name"`
			Default bool   `json:"default"`
		} `json:"runner_groups"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		return 0, false, fmt.Errorf("github: decode runner groups: %w", err)
	}

	// AN EMPTY NAME IS THE DEFAULT GROUP, which is where a tier that names none
	// lands — GitHub assigns its scale set there. Resolving it by name would
	// depend on the group being called "Default", which is only its name until
	// somebody renames it; the listing marks it, so the mark is what this reads.
	for _, g := range listed.RunnerGroups {
		if name == "" && g.Default {
			return g.ID, true, nil
		}

		if name != "" && g.Name == name {
			return g.ID, g.Default, nil
		}
	}

	if name == "" {
		return 0, false, fmt.Errorf("%w: this organization lists no default runner group, "+
			"which is where a tier naming none would land", ErrRunnerGroupNotFound)
	}

	return 0, false, fmt.Errorf("%w: %q", ErrRunnerGroupNotFound, name)
}
