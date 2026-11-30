package agentauth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/deploymentid"
)

// Assumer asks STS for a role's credential. internal/awssts's Client is one; the
// interface keeps this package free of an HTTP client.
type Assumer interface {
	AssumeRole(ctx context.Context, roleARN, sessionName, externalID string,
		duration time.Duration) (awssig.Credentials, time.Time, error)
}

// MintRequest is one Bedrock credential an owner's workspace is to be given.
type MintRequest struct {
	// Deployment is the control plane's deployment identity.
	Deployment string
	Owner      Owner
	// RoleARN is the role the owner named, which trusts this deployment.
	RoleARN string
	// Region is the Bedrock region the credential is for.
	Region string
	// Duration is how long the credential lasts; zero is MaxBedrockDuration.
	Duration time.Duration
	// Now is the time the answer's expiry is judged against; zero is time.Now.
	Now time.Time
}

// expirySkew is how far STS's clock may run from this host's before an expiry is
// refused as not the one asked for.
const expirySkew = 5 * time.Minute

const (
	// MinBedrockDuration is STS's floor for an assumed role's session.
	MinBedrockDuration = 15 * time.Minute
	// MaxBedrockDuration is the longest credential billet asks for. AN HOUR, STS's
	// ceiling for role chaining: a control plane whose own credential is itself an
	// assumed role (an instance's, or an operator's) is refused anything longer, so
	// asking for more would work on one deployment and fail on the next.
	MaxBedrockDuration = time.Hour
)

// roleARNRe is an IAM role's ARN in one of the three partitions billet signs for.
var roleARNRe = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::\d{12}:role/[\w+=,.@/-]{1,512}$`)

// ExternalID is the external id billet presents when it assumes an owner's role.
//
// THE CONFUSED-DEPUTY GUARD. billet assumes roles on behalf of many owners with one
// credential of its own, so a role that trusted that credential alone would answer
// whichever owner named it. The id is derived by billet from the deployment and the
// owner, never chosen by the caller, and the owner's role requires it in its trust
// policy: an owner who names another owner's role presents their own id, which
// that role does not accept.
func ExternalID(deployment string, owner Owner) string {
	return "billet-" + deployment + "-" + strconv.FormatInt(owner.Org, 10) + "-" + strconv.FormatInt(owner.User, 10)
}

// sessionName names the session after the owner, which CloudTrail records on every
// Bedrock call the credential makes. At most 46 characters of STS's 64.
func sessionName(owner Owner) string {
	return "billet-" + strconv.FormatInt(owner.Org, 10) + "-" + strconv.FormatInt(owner.User, 10)
}

// partition is the ARN partition a region belongs to.
func partition(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}

// MintBedrock assumes the owner's role and returns the credential a guest's key
// helper prints.
func MintBedrock(ctx context.Context, sts Assumer, req MintRequest) (ModelCredential, error) {
	if sts == nil {
		return ModelCredential{}, errors.New("agentauth: this control plane has no server.agent_auth.bedrock " +
			"block, so it mints no Bedrock credential")
	}

	if err := deploymentid.Validate(req.Deployment); err != nil {
		return ModelCredential{}, fmt.Errorf("agentauth: %w", err)
	}

	if err := req.Owner.Validate(); err != nil {
		return ModelCredential{}, err
	}

	if !regionRe.MatchString(req.Region) {
		return ModelCredential{}, errors.New("agentauth: the Bedrock region is not an AWS region")
	}

	m := roleARNRe.FindStringSubmatch(req.RoleARN)
	if m == nil {
		return ModelCredential{}, errors.New("agentauth: the role is not an IAM role's ARN")
	}

	if m[1] != partition(req.Region) {
		return ModelCredential{}, fmt.Errorf("agentauth: the role is in the %s partition and the region %s is in %s",
			m[1], req.Region, partition(req.Region))
	}

	duration := req.Duration
	if duration == 0 {
		duration = MaxBedrockDuration
	}

	if duration < MinBedrockDuration || duration > MaxBedrockDuration {
		return ModelCredential{}, fmt.Errorf("agentauth: a Bedrock credential lasts %s to %s, not %s",
			MinBedrockDuration, MaxBedrockDuration, duration)
	}

	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	creds, expires, err := sts.AssumeRole(ctx, req.RoleARN, sessionName(req.Owner),
		ExternalID(req.Deployment, req.Owner), duration)
	if err != nil {
		return ModelCredential{}, fmt.Errorf("agentauth: assume the owner's role: %w", err)
	}

	// AN EXPIRY SOONER THAN STS'S SHORTEST SESSION (LESS THE SKEW), OR LATER THAN
	// ASKED, IS NOT THE ANSWER TO THIS REQUEST: the first could reach a guest dead or
	// about to die, and the second says more than a role's session can last, so
	// either is refused rather than handed on.
	if expires.Before(now.Add(MinBedrockDuration-expirySkew)) || expires.After(now.Add(duration+expirySkew)) {
		return ModelCredential{}, fmt.Errorf("agentauth: STS answered with a credential expiring at %s, and one "+
			"asked for %s at %s expires within that", expires.UTC().Format(time.RFC3339), duration,
			now.UTC().Format(time.RFC3339))
	}

	cred := ModelCredential{Kind: KindBedrock, Bedrock: BedrockCredential{Credentials: creds, Region: req.Region,
		Expiration: expires}}
	if err := cred.Validate(); err != nil {
		return ModelCredential{}, fmt.Errorf("agentauth: STS's answer is not a credential a guest can use: %w", err)
	}

	return cred, nil
}
