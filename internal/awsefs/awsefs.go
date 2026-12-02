// Package awsefs is billet's client for the EFS calls the control plane's credential
// homes need (#1176): create and describe an owner's access point, describe the file
// system and its policy, and list its mount targets. EFS speaks REST with JSON bodies,
// signed by billet's own signer.
//
// IT CREATES AND NEVER DELETES. An owner's home is kept across every workspace of
// theirs and outlives each, so nothing here removes an access point or changes a
// policy; IAMActions is exactly what is called, and the control plane's grant is built
// from it.
//
// A LEAF BESIDE internal/awssts: billet's signer, its credential chain, config's
// partition rule and efshome's words, and nothing that reaches the ledger.
package awsefs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
)

const (
	service    = "elasticfilesystem"
	apiVersion = "/2015-02-01"
	// timeout bounds one call: a single small request.
	timeout = 30 * time.Second
	// maxBody bounds what is read back: a page of access points is at most a hundred of
	// a few hundred bytes each.
	maxBody = 1 << 20
	// maxAttempts bounds how many times a call is issued on a throttle or a 5xx. Every
	// call here is a read or a create under a client token, so asking again is safe.
	maxAttempts = 3
	// maxPages bounds a listing: EFS allows 10,000 access points on a file system
	// (https://docs.aws.amazon.com/efs/latest/APIReference/API_CreateAccessPoint.html,
	// read 2026-12-02), a hundred to a page.
	maxPages = 120
)

// IAMActions is every EFS action this client calls. TagResource is authorized on a
// create that tags (read 2026-12-02, the same page).
func IAMActions() []string {
	return []string{
		"elasticfilesystem:CreateAccessPoint", "elasticfilesystem:DescribeAccessPoints",
		"elasticfilesystem:DescribeFileSystemPolicy", "elasticfilesystem:DescribeFileSystems",
		"elasticfilesystem:DescribeMountTargets", "elasticfilesystem:TagResource",
	}
}

// Endpoint is EFS's regional endpoint.
func Endpoint(region string) string {
	return "https://elasticfilesystem." + region + "." + config.AWSDNSSuffix(region)
}

// ErrRedirected is an answer that was a redirect, which is never followed: a create's
// body would be replayed to wherever it pointed.
var ErrRedirected = errors.New("awsefs: the endpoint answered with a redirect, which is refused")

// APIError is a refusal EFS described: its status, its code and its message, which
// carry no secret (nothing billet sends EFS is one).
type APIError struct {
	Status  int
	Code    string
	Message string
	// AccessPointID is what AccessPointAlreadyExists names, when it does.
	AccessPointID string
}

func (e *APIError) Error() string {
	return "awsefs: " + strconv.Itoa(e.Status) + " " + e.Code + ": " + e.Message
}

// Is lets errors.Is match an APIError by its code alone: a sentinel with only a Code.
func (e *APIError) Is(target error) bool {
	t, ok := target.(*APIError)

	return ok && t.Status == 0 && t.Message == "" && t.Code == e.Code
}

// The refusals a caller decides from.
var (
	ErrPolicyNotFound      = &APIError{Code: "PolicyNotFound"}
	ErrAlreadyExists       = &APIError{Code: "AccessPointAlreadyExists"}
	ErrAccessPointNotFound = &APIError{Code: "AccessPointNotFound"}
	ErrFileSystemNotFound  = &APIError{Code: "FileSystemNotFound"}
	ErrAccessPointLimit    = &APIError{Code: "AccessPointLimitExceeded"}
)

// Client calls EFS in one region.
//
//nolint:recvcheck // The redaction methods take a value receiver, as awskms.Client's do; the calls need the pointer.
type Client struct {
	http     *http.Client
	endpoint string
	region   string
	creds    awscreds.Source
	clock    func() time.Time
	sleep    func(context.Context, time.Duration) error
}

// New builds a client for region; an empty endpoint is the regional one.
func New(region, endpoint string, creds awscreds.Source, httpClient *http.Client) *Client {
	if creds == nil {
		creds = awscreds.Default()
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	hc := *httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirected }

	if endpoint == "" {
		endpoint = Endpoint(region)
	}

	return &Client{http: &hc, endpoint: strings.TrimRight(endpoint, "/"), region: region, creds: creds,
		clock: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// String names the client by its endpoint: it holds a credential source, which a
// rendering would otherwise walk into.
func (c Client) String() string { return "awsefs.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// LogValue is the slog-safe rendering.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// call sends one request and decodes a 2xx answer into out (nil for none).
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var payload []byte

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("awsefs: encode the request: %w", err)
		}

		payload = b
	}

	target := c.endpoint + apiVersion + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var lastErr error

	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := c.sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
				return err
			}
		}

		status, answer, apiErr, err := c.once(ctx, method, target, payload)
		if err != nil {
			return err
		}

		if status >= 200 && status < 300 {
			if out == nil {
				return nil
			}

			if err := json.Unmarshal(answer, out); err != nil {
				return errors.New("awsefs: the answer is not what EFS answers")
			}

			return nil
		}

		if status < 500 && status != http.StatusTooManyRequests && apiErr.Code != "ThrottlingException" {
			return apiErr
		}

		lastErr = apiErr
	}

	return lastErr
}

// once is one signed request: its status, and its body or, for a refusal, the refusal
// decoded and rid of the caller's own credential.
func (c *Client) once(ctx context.Context, method, target string, payload []byte) (int, []byte, *APIError, error) {
	creds, err := c.creds.Credentials(ctx)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("awsefs: aws credentials: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("awsefs: build the request: %w", err)
	}

	req.ContentLength = int64(len(payload))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if err := awssig.Sign(req, payload, creds, c.region, service, c.clock()); err != nil {
		return 0, nil, nil, fmt.Errorf("awsefs: sign: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirected) {
			return 0, nil, nil, ErrRedirected
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, nil, fmt.Errorf("awsefs: %w", ctx.Err())
		}

		return 0, nil, nil, errors.New("awsefs: the request failed before EFS answered")
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, errors.New("awsefs: the answer could not be read")
	}

	if len(answer) > maxBody {
		return 0, nil, nil, fmt.Errorf("awsefs: the answer is over %d bytes", maxBody)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, answer, nil, nil
	}

	// A REFUSAL IS QUOTED, so it is rid of the caller's own credential, which whatever
	// answered could have echoed back from the request: in its bytes, and again once
	// decoded, since JSON may spell a token's '/' or '+' escaped.
	apiErr := decodeError(resp.StatusCode, ScrubCredentials(answer, creds))
	apiErr.Code = bounded(string(ScrubCredentials([]byte(apiErr.Code), creds)), 64)
	apiErr.Message = bounded(string(ScrubCredentials([]byte(apiErr.Message), creds)), 512)

	// AN ID IS KEPT ONLY IF IT IS ONE: it is asked about and printed after.
	if !accessPointIDRe.MatchString(apiErr.AccessPointID) {
		apiErr.AccessPointID = ""
	}

	return resp.StatusCode, nil, apiErr, nil
}

// decodeError reads EFS's refusal: {"ErrorCode", "Message"} in its body. Its caller scrubs
// the code and the message of the caller's credential and then cuts each to a refusal's
// length, since whatever answered wrote them: cut first, a token across the cut would
// leave a prefix no scrub matches.
func decodeError(status int, body []byte) *APIError {
	var doc struct {
		ErrorCode     string `json:"ErrorCode"`
		Code          string `json:"code"`
		Message       string `json:"Message"`
		LowerMessage  string `json:"message"`
		AccessPointID string `json:"AccessPointId"`
	}

	// AN ANSWER THAT IS NOT JSON is an error with its status and no code, which refuses.
	if err := json.Unmarshal(body, &doc); err != nil {
		doc.ErrorCode, doc.Code, doc.Message, doc.LowerMessage, doc.AccessPointID = "", "", "", "", ""
	}

	e := &APIError{Status: status, Code: first(doc.ErrorCode, doc.Code), Message: first(doc.Message, doc.LowerMessage),
		AccessPointID: doc.AccessPointID}
	if e.Code == "" {
		e.Code = "Unknown"
	}

	return e
}

func first(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

func bounded(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}

		return r
	}, s)

	if len(s) > most {
		return s[:most] + "..."
	}

	return s
}

// accessPointIDRe is an access point's id as EFS writes it.
var accessPointIDRe = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)

// The wire shapes.

type posixUser struct {
	UID           int64   `json:"Uid"`
	GID           int64   `json:"Gid"`
	SecondaryGIDs []int64 `json:"SecondaryGids,omitempty"`
}

type creationInfo struct {
	OwnerUID    int64  `json:"OwnerUid"`
	OwnerGID    int64  `json:"OwnerGid"`
	Permissions string `json:"Permissions"`
}

type rootDirectory struct {
	Path         string        `json:"Path"`
	CreationInfo *creationInfo `json:"CreationInfo,omitempty"`
}

type tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type accessPoint struct {
	AccessPointID  string         `json:"AccessPointId"`
	AccessPointARN string         `json:"AccessPointArn"`
	ClientToken    string         `json:"ClientToken"`
	FileSystemID   string         `json:"FileSystemId"`
	LifeCycleState string         `json:"LifeCycleState"`
	PosixUser      *posixUser     `json:"PosixUser"`
	RootDirectory  *rootDirectory `json:"RootDirectory"`
	Tags           []tag          `json:"Tags"`
}

func (a accessPoint) words() efshome.AccessPoint {
	out := efshome.AccessPoint{ID: a.AccessPointID, ARN: a.AccessPointARN, FileSystemID: a.FileSystemID,
		ClientToken: a.ClientToken, LifeCycleState: a.LifeCycleState, Tags: map[string]string{}}

	if a.PosixUser != nil {
		out.PosixUser = &efshome.PosixUser{UID: a.PosixUser.UID, GID: a.PosixUser.GID,
			SecondaryGIDs: a.PosixUser.SecondaryGIDs}
	}

	if a.RootDirectory != nil {
		out.RootPath = a.RootDirectory.Path
		if ci := a.RootDirectory.CreationInfo; ci != nil {
			out.CreationInfo = &efshome.CreationInfo{OwnerUID: ci.OwnerUID, OwnerGID: ci.OwnerGID,
				Permissions: ci.Permissions}
		}
	}

	for _, t := range a.Tags {
		out.Tags[t.Key] = t.Value
	}

	return out
}

// CreateAccessPoint creates spec's access point under clientToken with tags, and
// answers what EFS described. A create EFS answers as already made under the token is
// ErrAlreadyExists, carrying the access point's id when EFS names it.
func (c *Client) CreateAccessPoint(ctx context.Context, spec efshome.Spec, clientToken string,
	tags map[string]string,
) (efshome.AccessPoint, error) {
	if err := spec.Validate(); err != nil {
		return efshome.AccessPoint{}, err
	}

	if clientToken == "" || len(clientToken) > 64 {
		return efshome.AccessPoint{}, errors.New("awsefs: a client token is 1 to 64 characters")
	}

	req := struct {
		ClientToken   string        `json:"ClientToken"`
		FileSystemID  string        `json:"FileSystemId"`
		PosixUser     posixUser     `json:"PosixUser"`
		RootDirectory rootDirectory `json:"RootDirectory"`
		Tags          []tag         `json:"Tags,omitempty"`
	}{
		ClientToken: clientToken, FileSystemID: spec.FileSystemID,
		PosixUser: posixUser{UID: spec.UID, GID: spec.UID},
		RootDirectory: rootDirectory{Path: spec.Root, CreationInfo: &creationInfo{OwnerUID: spec.UID,
			OwnerGID: spec.UID, Permissions: efshome.HomeMode}},
	}

	for _, k := range slices.Sorted(maps.Keys(tags)) {
		req.Tags = append(req.Tags, tag{Key: k, Value: tags[k]})
	}

	var out accessPoint
	if err := c.call(ctx, http.MethodPost, "/access-points", nil, req, &out); err != nil {
		return efshome.AccessPoint{}, err
	}

	return out.words(), nil
}

// DescribeAccessPoint describes one access point by its id.
func (c *Client) DescribeAccessPoint(ctx context.Context, id string) (efshome.AccessPoint, error) {
	var out struct {
		AccessPoints []accessPoint `json:"AccessPoints"`
	}
	if err := c.call(ctx, http.MethodGet, "/access-points", url.Values{"AccessPointId": {id}}, nil, &out); err != nil {
		return efshome.AccessPoint{}, err
	}

	if len(out.AccessPoints) != 1 || out.AccessPoints[0].AccessPointID != id {
		return efshome.AccessPoint{}, fmt.Errorf("awsefs: EFS answered %d access points for %s", len(out.AccessPoints), id)
	}

	return out.AccessPoints[0].words(), nil
}

// AccessPoints lists every access point on a file system.
func (c *Client) AccessPoints(ctx context.Context, fileSystem string) ([]efshome.AccessPoint, error) {
	var all []efshome.AccessPoint

	token := ""

	for range maxPages {
		q := url.Values{"FileSystemId": {fileSystem}, "MaxResults": {"100"}}
		if token != "" {
			q.Set("NextToken", token)
		}

		var out struct {
			AccessPoints *[]accessPoint `json:"AccessPoints"`
			NextToken    string         `json:"NextToken"`
		}
		if err := c.call(ctx, http.MethodGet, "/access-points", q, nil, &out); err != nil {
			return nil, err
		}

		// A PAGE WITHOUT ITS LIST IS NOT AN EMPTY ONE: a listing that says nothing is
		// could-not-tell, since what it decides (which uids EFS already forces) is
		// decided wrongly by an empty one.
		if out.AccessPoints == nil {
			return nil, fmt.Errorf("awsefs: a page of %s's access points carried no list", fileSystem)
		}

		for _, ap := range *out.AccessPoints {
			if ap.FileSystemID != fileSystem || ap.AccessPointID == "" {
				return nil, fmt.Errorf("awsefs: a page of %s's access points named one of another file system",
					fileSystem)
			}

			all = append(all, ap.words())
		}

		if out.NextToken == "" {
			return all, nil
		}

		token = out.NextToken
	}

	return nil, fmt.Errorf("awsefs: the access points of %s run past %d pages", fileSystem, maxPages)
}

// FileSystem is a file system in the fields billet decides from.
type FileSystem struct {
	ID             string
	ARN            string
	Encrypted      bool
	LifeCycleState string
	OwnerID        string
}

// DescribeFileSystem describes one file system.
func (c *Client) DescribeFileSystem(ctx context.Context, id string) (FileSystem, error) {
	var out struct {
		FileSystems []struct {
			FileSystemID   string `json:"FileSystemId"`
			FileSystemARN  string `json:"FileSystemArn"`
			Encrypted      bool   `json:"Encrypted"`
			LifeCycleState string `json:"LifeCycleState"`
			OwnerID        string `json:"OwnerId"`
		} `json:"FileSystems"`
	}
	if err := c.call(ctx, http.MethodGet, "/file-systems", url.Values{"FileSystemId": {id}}, nil, &out); err != nil {
		return FileSystem{}, err
	}

	if len(out.FileSystems) != 1 || out.FileSystems[0].FileSystemID != id {
		return FileSystem{}, fmt.Errorf("awsefs: EFS answered %d file systems for %s", len(out.FileSystems), id)
	}

	fs := out.FileSystems[0]

	return FileSystem{ID: fs.FileSystemID, ARN: fs.FileSystemARN, Encrypted: fs.Encrypted,
		LifeCycleState: fs.LifeCycleState, OwnerID: fs.OwnerID}, nil
}

// FileSystemPolicy is the file system's own policy. A file system with none is
// ErrPolicyNotFound, which is EFS's default policy: every client that reaches a mount
// target.
func (c *Client) FileSystemPolicy(ctx context.Context, id string) (string, error) {
	var out struct {
		Policy string `json:"Policy"`
	}
	if err := c.call(ctx, http.MethodGet, "/file-systems/"+url.PathEscape(id)+"/policy", nil, nil, &out); err != nil {
		return "", err
	}

	return out.Policy, nil
}

// MountTarget is one mount target, by where a client reaches it.
type MountTarget struct {
	ID               string
	IP               string
	AvailabilityZone string
	LifeCycleState   string
}

// MountTargets lists the file system's mount targets.
func (c *Client) MountTargets(ctx context.Context, fileSystem string) ([]MountTarget, error) {
	var all []MountTarget

	marker := ""

	for range maxPages {
		q := url.Values{"FileSystemId": {fileSystem}, "MaxItems": {"100"}}
		if marker != "" {
			q.Set("Marker", marker)
		}

		var out struct {
			MountTargets *[]struct {
				MountTargetID        string `json:"MountTargetId"`
				FileSystemID         string `json:"FileSystemId"`
				IPAddress            string `json:"IpAddress"`
				AvailabilityZoneName string `json:"AvailabilityZoneName"`
				LifeCycleState       string `json:"LifeCycleState"`
			} `json:"MountTargets"`
			NextMarker string `json:"NextMarker"`
		}
		if err := c.call(ctx, http.MethodGet, "/mount-targets", q, nil, &out); err != nil {
			return nil, err
		}

		// A PAGE WITHOUT ITS LIST, OR NAMING ANOTHER FILE SYSTEM'S TARGET, IS COULD-NOT-TELL:
		// a node is sent to what this answers.
		if out.MountTargets == nil {
			return nil, fmt.Errorf("awsefs: a page of %s's mount targets carried no list", fileSystem)
		}

		for _, mt := range *out.MountTargets {
			if mt.FileSystemID != fileSystem {
				return nil, fmt.Errorf("awsefs: a page of %s's mount targets named one of another file system",
					fileSystem)
			}

			all = append(all, MountTarget{ID: mt.MountTargetID, IP: mt.IPAddress,
				AvailabilityZone: mt.AvailabilityZoneName, LifeCycleState: mt.LifeCycleState})
		}

		if out.NextMarker == "" {
			return all, nil
		}

		marker = out.NextMarker
	}

	return nil, fmt.Errorf("awsefs: the mount targets of %s run past %d pages", fileSystem, maxPages)
}

// ScrubCredentials is body with every occurrence of creds' secret and session token
// replaced: what an AWS endpoint answered, before a refusal of it is quoted.
func ScrubCredentials(body []byte, creds awssig.Credentials) []byte {
	for _, secret := range []string{creds.SessionToken, creds.SecretAccessKey} {
		if len(secret) >= 8 {
			body = bytes.ReplaceAll(body, []byte(secret), []byte("[redacted]"))
		}
	}

	return body
}
