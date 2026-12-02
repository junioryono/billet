package efshome

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
)

// Assumer asks STS for a role's credential under a session policy. internal/awssts's
// Client is one; the interface keeps this package free of an HTTP client.
type Assumer interface {
	AssumeRoleWithPolicy(ctx context.Context, roleARN, sessionName, policy string,
		duration time.Duration) (awssig.Credentials, time.Time, error)
}

const (
	// CredentialDuration is how long a workspace's credential lasts: an hour, STS's
	// ceiling when the caller is itself a role (role chaining), which a control plane
	// on an instance or behind SSO is.
	CredentialDuration = time.Hour
	// RenewAfter is how long after its mint a credential is minted again and delivered:
	// half its life, so a renewal that fails has the other half to be asked again in.
	RenewAfter = 30 * time.Minute
	// expirySkew is how far STS's clock may run from this host's before an expiry is
	// refused as not the one asked for.
	expirySkew = 5 * time.Minute
	// minUsefulLife is the least an answer may have left: a credential that would die
	// before the next renewal is not the answer to this request.
	minUsefulLife = RenewAfter + expirySkew
)

// stsSessionNameMax is STS's limit on a role session's name.
const stsSessionNameMax = 64

// minWorkspaceChars is the least of a workspace's id a session name keeps.
const minWorkspaceChars = 8

// workspaceIDRe is a workspace's id: lower-case hex, as alloc mints one.
var workspaceIDRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// SessionName names a workspace's credential's session after its owner and the
// workspace, which CloudTrail records on every mount it makes: billet-<org>-<user>-
// <workspace>. The owner's ids are kept whole, and the workspace's id cut to what fits
// STS's 64 characters, keeping at least minWorkspaceChars of it.
func SessionName(owner agentauth.Owner, workspaceID string) (string, error) {
	if err := owner.Validate(); err != nil {
		return "", err
	}

	if !workspaceIDRe.MatchString(workspaceID) {
		return "", errors.New("efshome: a workspace id is lower-case hex")
	}

	head := "billet-" + strconv.FormatInt(owner.Org, 10) + "-" + strconv.FormatInt(owner.User, 10) + "-"

	room := stsSessionNameMax - len(head)
	if room < minWorkspaceChars {
		return "", fmt.Errorf("efshome: the owner's ids leave %d characters of STS's %d for the workspace",
			room, stsSessionNameMax)
	}

	return head + workspaceID[:min(room, len(workspaceID))], nil
}

// CheckSessionName is the check credential's session name.
const CheckSessionName = "billet-homes-check"

// MintRequest is one credential a node is to be given.
type MintRequest struct {
	// RoleARN is the deployment's homes client role.
	RoleARN string
	// AccessPointARN is the one access point the credential may mount through, and
	// FileSystemARN its file system's own ARN, as EFS describes it: the session policy's
	// resource, which the access point must share a partition, region and account with.
	AccessPointARN string
	FileSystemARN  string
	// SessionName is SessionName's, or CheckSessionName.
	SessionName string
	// ReadOnly mints a credential that may mount and not write: the check's.
	ReadOnly bool
	// Now is the time the answer's expiry is judged against; zero is time.Now.
	Now time.Time
}

// Credential is a workspace's EFS credential: what the node's tunnel signs its client
// certificate with. It renders redacted everywhere: awssig.Credentials does, and so
// does every method here.
//
// THE KEYS ARE HELD BY POINTER: fmt prints what it was given with every method off for a
// verb it refuses (%p, %w, %t), following no pointer below the top, so a Credential
// rendered that way shows an address where the keys would be.
type Credential struct {
	Credentials *awssig.Credentials
	Expiration  time.Time
}

// RenewBy is when this credential is minted again.
func (c Credential) RenewBy(minted time.Time) time.Time { return minted.Add(RenewAfter) }

func (c Credential) redacted() string {
	keys := "none"
	if c.Credentials != nil {
		keys = c.Credentials.String()
	}

	return "efshome.Credential{" + keys + ", expires " + c.Expiration.UTC().Format(time.RFC3339) + "}"
}

// String covers %v and %s.
func (c Credential) String() string { return c.redacted() }

// GoString covers %#v.
func (c Credential) GoString() string { return c.redacted() }

// Format catches every other verb.
func (c Credential) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, c.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing it.
func (c Credential) MarshalJSON() ([]byte, error) { return json.Marshal(c.redacted()) }

// LogValue is the slog-safe rendering.
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.redacted()) }

// Mint assumes the homes client role under a session policy naming the request's one
// access point, for CredentialDuration.
//
// THE SESSION POLICY IS THE OWNER'S BOUNDARY. The role may mount any access point on
// the file system, so every credential it hands a node is narrowed to one; a mint
// that could not build that policy sends nothing.
func Mint(ctx context.Context, sts Assumer, req MintRequest) (Credential, error) {
	if sts == nil {
		return Credential{}, errors.New("efshome: this control plane has no server.homes.efs block, so it mints " +
			"no home's credential")
	}

	if m := roleARNRe.FindStringSubmatch(req.RoleARN); m == nil {
		return Credential{}, errors.New("efshome: the client role is not an IAM role's ARN")
	}

	if req.SessionName == "" || len(req.SessionName) > stsSessionNameMax {
		return Credential{}, errors.New("efshome: a session name is 1 to 64 characters")
	}

	if !accessPointARNRe.MatchString(req.AccessPointARN) {
		return Credential{}, errors.New("efshome: not an access point's ARN")
	}

	if roleARNRe.FindStringSubmatch(req.RoleARN)[1] != accessPointARNRe.FindStringSubmatch(req.AccessPointARN)[1] {
		return Credential{}, errors.New("efshome: the client role and the access point are in different partitions")
	}

	// THE FILE SYSTEM'S OWN ARN, never one derived from the access point's: SessionPolicy
	// then holds the two to one partition, region and account, which derivation would
	// make agree by construction.
	policy, err := SessionPolicy(req.FileSystemARN, req.AccessPointARN, req.ReadOnly)
	if err != nil {
		return Credential{}, err
	}

	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	creds, expires, err := sts.AssumeRoleWithPolicy(ctx, req.RoleARN, req.SessionName, policy, CredentialDuration)
	if err != nil {
		return Credential{}, fmt.Errorf("efshome: assume the homes client role: %w", err)
	}

	// AN EXPIRY BEFORE THE NEXT RENEWAL, OR LATER THAN ASKED, IS NOT THE ANSWER TO THIS
	// REQUEST: the first would leave the node's tunnel without a credential before a new
	// one arrives, and the second says more than an hour's session can last.
	if expires.Before(now.Add(minUsefulLife)) || expires.After(now.Add(CredentialDuration+expirySkew)) {
		return Credential{}, fmt.Errorf("efshome: STS answered with a credential expiring at %s, and one asked "+
			"for %s at %s expires within that", expires.UTC().Format(time.RFC3339), CredentialDuration,
			now.UTC().Format(time.RFC3339))
	}

	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" || creds.SessionToken == "" {
		return Credential{}, errors.New("efshome: STS answered without a whole credential")
	}

	return Credential{Credentials: &creds, Expiration: expires}, nil
}

// roleARNRe is an IAM role's ARN, its partition captured.
var roleARNRe = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::\d{12}:role/[\w+=,.@/-]{1,512}$`)
