// Package awssts asks STS two things: which AWS account a credential is in, and for a
// role's short-lived credential.
//
// WHOAMI EXISTS FOR A REFUSAL. `billet acceptance` stands up a
// deployment that launches real compute and then destroys everything it finds
// belonging to itself, and the instruction an operator gives it is "do that in
// account N". Without asking, "account N" is a comment: the command would run
// against whatever credential happened to be in the environment, which on a
// developer's machine is routinely the wrong one.
//
// ASSUMEROLE EXISTS FOR A WORKSPACE'S AGENT (#513). The control plane assumes a role
// a workspace's owner named, with an external id internal/agentauth derives, and the
// credential that comes back is the one the agent's key helper prints for Bedrock; and
// it assumes the deployment's EFS homes client role under a session policy naming one
// owner's access point, for that owner's workspace's node (#1177).
//
// A LEAF BESIDE internal/awssig, for the reason internal/awsquota is one: the
// provider packages are siblings that may not import each other, and this is not
// a compute backend at all.
package awssts

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	service = "sts"
	// version is the STS API version both calls have always been under.
	version = "2011-06-15"
	// timeout bounds one call. It is a single unpaginated request against a
	// service with no work to do, and it runs in front of everything else an
	// acceptance run does — so a hang here is a run that never starts and never
	// says why.
	timeout = 15 * time.Second
	// maxBody bounds what is read back. The response is a few hundred bytes; the
	// bound is here because a signed request to a host an operator's region string
	// chose is not a host billet controls.
	maxBody = 64 << 10
)

// ErrNoAccount is what a caller gets when the response carried no account.
//
// SEPARATE FROM A TRANSPORT FAILURE, because the two mean opposite things to a
// refusal: "I could not ask" must never read as "the account does not match".
var ErrNoAccount = errors.New("awssts: the response carried no account id")

// Identity is who a credential belongs to.
type Identity struct {
	// Account is the twelve-digit account id — the only field billet compares.
	Account string
	// ARN and UserID are reported, never matched. An acceptance run prints them
	// so a person reading a log can see WHICH principal did the work, which is
	// the question that follows "was it the right account".
	ARN    string
	UserID string
}

// Endpoint returns the STS endpoint and signing region for an AWS region.
//
// REGIONAL RATHER THAN GLOBAL, deliberately. The global endpoint
// (sts.amazonaws.com) exists and works, and using it would mean a GovCloud or
// China credential signing against a host in the commercial partition — which
// fails, and fails with an authentication error rather than anything that names
// the partition. A regional endpoint is derived from the region billet was
// already told to use.
func Endpoint(region string) (string, string) {
	if strings.HasPrefix(region, "cn-") {
		return "https://sts." + region + ".amazonaws.com.cn/", region
	}

	return "https://sts." + region + ".amazonaws.com/", region
}

// Client calls GetCallerIdentity.
type Client struct {
	http     *http.Client
	endpoint string
	region   string
	creds    awscreds.Source

	// clock is the signing time, behind a seam so a test can pin a signature.
	// Nil means time.Now.
	clock func() time.Time
}

func (c *Client) now() time.Time {
	if c.clock == nil {
		return time.Now()
	}

	return c.clock()
}

// New builds a client for one region. An empty endpoint takes the regional one.
func New(region, endpoint string, creds awscreds.Source, httpClient *http.Client) *Client {
	if creds == nil {
		creds = awscreds.Default()
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	// A REDIRECT IS REFUSED, never followed: it would replay the signed request, its
	// session token among it, to wherever it pointed.
	hc := *httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirected }
	httpClient = &hc

	signRegion := region
	if endpoint == "" {
		endpoint, signRegion = Endpoint(region)
	}

	return &Client{http: httpClient, endpoint: endpoint, region: signRegion, creds: creds}
}

// Whoami answers who this credential is.
//
// THREE ANSWERS, NOT TWO. A successful call with an account, a call that could
// not be made, and a call that answered without one — the last is ErrNoAccount,
// so a caller comparing accounts can refuse rather than compare against "".
func (c *Client) Whoami(ctx context.Context) (Identity, error) {
	creds, err := c.creds.Credentials(ctx)
	if err != nil {
		return Identity{}, fmt.Errorf("awssts: aws credentials: %w", err)
	}

	form := url.Values{"Action": {"GetCallerIdentity"}, "Version": {version}}
	body := []byte(form.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, strings.NewReader(string(body)))
	if err != nil {
		return Identity{}, fmt.Errorf("awssts: build request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.ContentLength = int64(len(body))

	if err := awssig.Sign(req, body, creds, c.region, service, c.now()); err != nil {
		return Identity{}, fmt.Errorf("awssts: sign: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return Identity{}, transportFailure(err)
	}

	defer func() { _ = resp.Body.Close() }()

	payload, err := readBounded(resp.Body)
	if err != nil {
		return Identity{}, fmt.Errorf("awssts: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		payload = scrub(payload, creds)

		// THE STATUS AND THE SERVICE'S OWN WORDS, because the two most likely
		// failures — an expired credential and a credential with no permission —
		// are indistinguishable from the status alone and an operator needs to
		// know which. The body of an STS error carries no secret; the REQUEST
		// carries the signature, and that is not rendered.
		return Identity{}, fmt.Errorf("awssts: GetCallerIdentity: %s: %s",
			statusText(resp.StatusCode), strings.TrimSpace(string(payload)))
	}

	var doc struct {
		Result struct {
			Account string `xml:"Account"`
			ARN     string `xml:"Arn"`
			UserID  string `xml:"UserId"`
		} `xml:"GetCallerIdentityResult"`
	}
	if err := xml.Unmarshal(payload, &doc); err != nil {
		return Identity{}, fmt.Errorf("awssts: parse response: %w", err)
	}

	if strings.TrimSpace(doc.Result.Account) == "" {
		return Identity{}, ErrNoAccount
	}

	return Identity{
		Account: doc.Result.Account,
		ARN:     doc.Result.ARN,
		UserID:  doc.Result.UserID,
	}, nil
}

// AssumeRole asks for a role's credential, presenting externalID, for duration.
//
// THE ANSWER CARRIES A SECRET, so nothing of a successful response is ever quoted:
// a refusal quotes STS's error body, which carries none, and a success that cannot
// be read says only that. The credential comes back in awssig.Credentials, which
// redacts itself.
func (c *Client) AssumeRole(ctx context.Context, roleARN, sessionName, externalID string,
	duration time.Duration,
) (awssig.Credentials, time.Time, error) {
	return c.assume(ctx, roleARN, sessionName, externalID, "", duration)
}

// AssumeRoleWithPolicy is AssumeRole narrowed by a session policy: the credential may
// do only what both the role's own policies and policy allow, which is how one role
// mints a credential for one workspace owner's EFS access point and no other (#1177).
//
// THE POLICY IS REQUIRED. An empty one would return the role's whole grant, which is
// every owner's home, so it is refused here rather than sent.
func (c *Client) AssumeRoleWithPolicy(ctx context.Context, roleARN, sessionName, policy string,
	duration time.Duration,
) (awssig.Credentials, time.Time, error) {
	if strings.TrimSpace(policy) == "" {
		return awssig.Credentials{}, time.Time{}, errors.New("awssts: a session policy is required, and an " +
			"empty one would hand out the role's whole grant")
	}

	return c.assume(ctx, roleARN, sessionName, "", policy, duration)
}

func (c *Client) assume(ctx context.Context, roleARN, sessionName, externalID, policy string,
	duration time.Duration,
) (awssig.Credentials, time.Time, error) {
	creds, err := c.creds.Credentials(ctx)
	if err != nil {
		return awssig.Credentials{}, time.Time{}, fmt.Errorf("awssts: aws credentials: %w", err)
	}

	form := url.Values{
		"Action":          {"AssumeRole"},
		"Version":         {version},
		"RoleArn":         {roleARN},
		"RoleSessionName": {sessionName},
		"DurationSeconds": {strconv.FormatInt(int64(duration/time.Second), 10)},
	}
	if externalID != "" {
		form.Set("ExternalId", externalID)
	}

	if policy != "" {
		form.Set("Policy", policy)
	}

	body := []byte(form.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return awssig.Credentials{}, time.Time{}, fmt.Errorf("awssts: build request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.ContentLength = int64(len(body))

	if err := awssig.Sign(req, body, creds, c.region, service, c.now()); err != nil {
		return awssig.Credentials{}, time.Time{}, fmt.Errorf("awssts: sign: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return awssig.Credentials{}, time.Time{}, transportFailure(err)
	}

	defer func() { _ = resp.Body.Close() }()

	payload, err := readBounded(resp.Body)
	if err != nil {
		return awssig.Credentials{}, time.Time{}, fmt.Errorf("awssts: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// RID OF THE CALLER'S OWN CREDENTIAL, which whatever answered could have echoed.
		return awssig.Credentials{}, time.Time{}, fmt.Errorf("awssts: AssumeRole: %s: %s",
			statusText(resp.StatusCode), strings.TrimSpace(string(scrub(payload, creds))))
	}

	var doc struct {
		Result struct {
			Credentials struct {
				AccessKeyID     string `xml:"AccessKeyId"`
				SecretAccessKey string `xml:"SecretAccessKey"`
				SessionToken    string `xml:"SessionToken"`
				Expiration      string `xml:"Expiration"`
			} `xml:"Credentials"`
		} `xml:"AssumeRoleResult"`
	}
	if err := xml.Unmarshal(payload, &doc); err != nil {
		return awssig.Credentials{}, time.Time{}, errors.New("awssts: AssumeRole answered 200 with a body " +
			"that is not its response")
	}

	got := doc.Result.Credentials

	expires, err := time.Parse(time.RFC3339, strings.TrimSpace(got.Expiration))
	if err != nil || got.AccessKeyID == "" || got.SecretAccessKey == "" || got.SessionToken == "" {
		return awssig.Credentials{}, time.Time{}, ErrNoCredential
	}

	return awssig.Credentials{AccessKeyID: got.AccessKeyID, SecretAccessKey: got.SecretAccessKey,
		SessionToken: got.SessionToken}, expires, nil
}

// errRedirected is an answer that was a redirect, which is never followed.
var errRedirected = errors.New("awssts: the endpoint answered with a redirect, which is refused")

// ErrNoCredential is a 200 from AssumeRole that carried no whole credential, kept
// apart from a refusal for the reason ErrNoAccount is.
var ErrNoCredential = errors.New("awssts: AssumeRole answered without a whole credential")

// scrub is body with the caller's secret and session token replaced, before a refusal
// quotes it.
func scrub(body []byte, creds awssig.Credentials) []byte {
	for _, secret := range []string{creds.SessionToken, creds.SecretAccessKey} {
		if len(secret) >= 8 {
			body = bytes.ReplaceAll(body, []byte(secret), []byte("[redacted]"))
		}
	}

	return body
}

// statusText is a status as billet names it, never the reason phrase whatever answered
// wrote, which could carry anything it echoed.
func statusText(code int) string {
	return strconv.Itoa(code) + " " + http.StatusText(code)
}

// transportFailure is a request that failed before STS answered, in fixed words: what the
// HTTP client says can quote a redirect's Location, which whatever answered chose. A
// cancellation and an elapsed deadline keep their sentinels.
func transportFailure(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("awssts: the request was cancelled: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("awssts: the request ran out of time: %w", context.DeadlineExceeded)
	case errors.Is(err, errRedirected):
		return errRedirected
	}

	// THE KIND OF FAILURE, NEVER WHERE: a name that did not resolve and a connection that
	// failed say so, without the URL or anything an answer chose.
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr != nil {
		return errors.New("awssts: STS's host did not resolve")
	}

	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr != nil {
		return fmt.Errorf("awssts: the %s to STS failed before it answered", opErr.Op)
	}

	return errors.New("awssts: the request failed before STS answered")
}

// readBounded reads an answer of at most maxBody, refusing a longer one whole rather than
// cut it: a cut could leave part of an echoed credential no scrub matches.
func readBounded(body io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		// FIXED WORDS: the reader's error can quote a line the answer sent (a malformed
		// trailer's), which could carry anything it echoed.
		// THE SENTINEL ALONE, never the error that carries it, which can quote the line.
		switch {
		case errors.Is(err, context.Canceled):
			return nil, fmt.Errorf("awssts: reading the answer was cancelled: %w", context.Canceled)
		case errors.Is(err, context.DeadlineExceeded):
			return nil, fmt.Errorf("awssts: reading the answer ran out of time: %w", context.DeadlineExceeded)
		default:
			return nil, errors.New("awssts: the answer could not be read")
		}
	}

	if len(payload) > maxBody {
		return nil, fmt.Errorf("awssts: the answer is over %d bytes", maxBody)
	}

	return payload, nil
}
