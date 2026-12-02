// Package efshome is the words billet keeps a workspace owner's credential home on
// EFS in (#513, #1176, #1177): the access point an owner's home is, and the proof that
// one AWS described is that and nothing wider; the deny-only file-system policy every
// home rests on, and its judge; and the credential the control plane mints a
// workspace's node, narrowed by a session policy to its owner's one access point.
//
// ISOLATION RESTS ON ENFORCED OWNERSHIP, NOT ON THE ACCESS POINT'S ROOT. An access
// point forces every NFS request through it to its uid and gid and starts the client at
// its root, and AWS documents that the root is not a hard boundary for a client holding
// a file handle from elsewhere
// (https://docs.aws.amazon.com/efs/latest/ug/enforce-root-directory-access-point.html,
// read 2026-12-01). So each owner's uid is theirs alone, the root is 0700 and that
// uid's, nothing is given ClientRootAccess, and the file-system policy refuses a client
// that is not on an access point; which #1179's measurements stand on.
//
// A LEAF: the standard library, config's ranges and partitions, agentauth's owner and
// awssig's credential. The control plane's client (internal/awsefs), its composition
// (internal/app) and the node's tunnel import it; it holds no HTTP client.
package efshome

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
)

// HomesRoot is the directory every owner's home is under, on the file system.
const HomesRoot = "/homes"

// CheckRoot is the root of billet's own check access point (#1184): an empty 0700
// directory owned by the uid reserved for it (config.EFSCheckUID, which this leaf does not
// import), which no owner is ever given, and which a node's probe mounts read-only.
// A '.' starts it, which no owner's org id does.
const CheckRoot = HomesRoot + "/.check"

// HomeMode is the permissions an owner's root is created with, and the only ones
// accepted back: the owner's alone.
const HomeMode = "0700"

// RootPath is an owner's home's root on the file system: by ids, never logins, for the
// reason agentauth.Owner gives.
func RootPath(owner agentauth.Owner) string {
	return HomesRoot + "/" + strconv.FormatInt(owner.Org, 10) + "/" + strconv.FormatInt(owner.User, 10)
}

// Tags billet writes on an access point it creates, so an operator reading the
// console knows whose it is and which deployment made it. The ledger, not a tag, is
// how billet finds one again: EFS lists access points by file system or id only.
const (
	TagName       = "Name"
	TagDeployment = "billet:deployment"
	TagHome       = "billet:home"
)

// ClientToken is the idempotency token an owner's access point is created with: the
// same for every create of that owner's home in this deployment on this file system, so
// a create retried after a lost answer is answered with the one already made. At most
// EFS's 64.
//
// THE FILE SYSTEM IS IN IT, so a deployment that moves its homes to another file system
// makes each owner a new access point there rather than be named the old one. AND A
// GENERATION: a token EFS still binds to an access point removed outside billet names one
// that no longer exists, and the next generation makes the home again (TokenOwnedBy reads
// every generation as the owner's).
func ClientToken(deployment, fileSystem string, owner agentauth.Owner, generation int) string {
	sum := sha256.Sum256([]byte("billet-efs-home\x00" + deployment + "\x00" + fileSystem + "\x00" +
		strconv.FormatInt(owner.Org, 10) + "\x00" + strconv.FormatInt(owner.User, 10)))

	token := "billet-" + hex.EncodeToString(sum[:20])
	if generation > 0 {
		token += "-" + strconv.Itoa(generation)
	}

	return token
}

// TokenOwnedBy reports whether token is one of owner's client tokens on fileSystem, of any
// generation.
func TokenOwnedBy(token, deployment, fileSystem string, owner agentauth.Owner) bool {
	base := ClientToken(deployment, fileSystem, owner, 0)
	if token == base {
		return true
	}

	gen, ok := strings.CutPrefix(token, base+"-")
	if !ok {
		return false
	}

	n, err := strconv.Atoi(gen)

	return err == nil && n > 0 && n <= MaxTokenGenerations && strconv.Itoa(n) == gen
}

// MaxTokenGenerations bounds how many times an owner's home is made again after being
// removed outside billet before a start is refused for it.
const MaxTokenGenerations = 8

// CheckClientToken is ClientToken for the check access point, at generation 0.
func CheckClientToken(deployment, fileSystem string) string {
	return CheckClientTokenAt(deployment, fileSystem, 0)
}

// CheckClientTokenAt is the check access point's client token at a generation, for the
// same reason an owner's has them: a token EFS still binds to a check access point removed
// outside billet names one that no longer exists.
func CheckClientTokenAt(deployment, fileSystem string, generation int) string {
	sum := sha256.Sum256([]byte("billet-efs-check\x00" + deployment + "\x00" + fileSystem))

	token := "billet-" + hex.EncodeToString(sum[:20])
	if generation > 0 {
		token += "-" + strconv.Itoa(generation)
	}

	return token
}

// IsCheckToken reports whether token is one of the check access point's client tokens on
// fileSystem, of any generation.
func IsCheckToken(token, deployment, fileSystem string) bool {
	base := CheckClientToken(deployment, fileSystem)
	if token == base {
		return true
	}

	gen, ok := strings.CutPrefix(token, base+"-")
	if !ok {
		return false
	}

	n, err := strconv.Atoi(gen)

	return err == nil && n > 0 && n <= MaxTokenGenerations && strconv.Itoa(n) == gen
}

// HomeTag is the billet:home tag's value: the owner's ids.
func HomeTag(owner agentauth.Owner) string {
	return strconv.FormatInt(owner.Org, 10) + "-" + strconv.FormatInt(owner.User, 10)
}

// ParseHomeTag reads HomeTag's value back, and false for one it would not have written.
func ParseHomeTag(tag string) (agentauth.Owner, bool) {
	org, user, ok := strings.Cut(tag, "-")
	if !ok {
		return agentauth.Owner{}, false
	}

	o, errOrg := strconv.ParseInt(org, 10, 64)
	u, errUser := strconv.ParseInt(user, 10, 64)
	owner := agentauth.Owner{Org: o, User: u}

	if errOrg != nil || errUser != nil || owner.Validate() != nil || HomeTag(owner) != tag {
		return agentauth.Owner{}, false
	}

	return owner, true
}

// PosixUser is the identity an access point forces on every request through it.
type PosixUser struct {
	UID           int64
	GID           int64
	SecondaryGIDs []int64
}

// CreationInfo is how EFS creates an access point's root when it does not exist.
type CreationInfo struct {
	OwnerUID    int64
	OwnerGID    int64
	Permissions string
}

// AccessPoint is an access point as EFS describes it, in the fields billet decides
// from.
type AccessPoint struct {
	ID             string
	ARN            string
	FileSystemID   string
	ClientToken    string
	LifeCycleState string
	PosixUser      *PosixUser
	RootPath       string
	CreationInfo   *CreationInfo
	Tags           map[string]string
}

// LifeCycleAvailable is the state an access point serves clients in.
const LifeCycleAvailable = "available"

var (
	accessPointIDRe = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
	// accessPointARNRe is an access point's ARN, with its file system's region, account
	// and id captured: what a session policy names, and what a mount presents.
	accessPointARNRe = regexp.MustCompile(
		`^arn:(aws|aws-cn|aws-us-gov):elasticfilesystem:([a-z0-9-]+):(\d{12}):access-point/(fsap-[0-9a-f]{8,40})$`)
	fileSystemARNRe = regexp.MustCompile(
		`^arn:(aws|aws-cn|aws-us-gov):elasticfilesystem:([a-z0-9-]+):(\d{12}):file-system/(fs-[0-9a-f]{8,40})$`)
)

// Spec is the access point an owner's home is, or the check's: the uid forced on
// every request, the root, and how EFS makes the root.
type Spec struct {
	FileSystemID string
	UID          int64
	Root         string
}

// HomeSpec is owner's home with uid, on fileSystem.
func HomeSpec(fileSystem string, owner agentauth.Owner, uid int64) Spec {
	return Spec{FileSystemID: fileSystem, UID: uid, Root: RootPath(owner)}
}

// CheckSpec is billet's check access point, at the uid reserved for it.
func CheckSpec(fileSystem string, uid int64) Spec {
	return Spec{FileSystemID: fileSystem, UID: uid, Root: CheckRoot}
}

// Validate refuses a spec no access point should be made to.
func (s Spec) Validate() error {
	switch {
	case s.UID <= 0:
		return fmt.Errorf("efshome: an access point's uid is %d, and a home's is never root or below", s.UID)
	case s.Root != CheckRoot && !homeRootRe.MatchString(s.Root):
		return fmt.Errorf("efshome: %q is not a home's root", s.Root)
	case !fileSystemIDRe.MatchString(s.FileSystemID):
		return fmt.Errorf("efshome: %q is not a file system id", s.FileSystemID)
	}

	return nil
}

var (
	homeRootRe      = regexp.MustCompile(`^/homes/[1-9]\d{0,18}/[1-9]\d{0,18}$`)
	fileSystemIDRe  = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	errNotThisPoint = errors.New("efshome: the access point is not the one this home is")
)

// Prove accepts an access point EFS described only if it is exactly s: on its file
// system, available, forcing s's uid with the gid equal to it and no secondary group,
// rooted at s's root, which EFS creates owned by that uid and gid with 0700.
//
// EXACTLY, NOT AT LEAST. A secondary group, a wider mode, another root or another
// owner widens what the access point's credential reaches, and a reader that checked
// only for what it asked would hand it out. Its errors name the field, never a tag.
func (s Spec) Prove(ap AccessPoint) error {
	if err := s.Validate(); err != nil {
		return err
	}

	switch {
	case !accessPointIDRe.MatchString(ap.ID):
		return fmt.Errorf("%w: its id %q is not an access point's", errNotThisPoint, ap.ID)
	case ap.FileSystemID != s.FileSystemID:
		return fmt.Errorf("%w: it is on %s, not %s", errNotThisPoint, ap.FileSystemID, s.FileSystemID)
	case !arnNamesAccessPoint(ap.ARN, ap.ID):
		// ITS ARN IS WHAT EVERY CREDENTIAL'S SESSION POLICY NAMES, so an access point
		// described without one naming it is not one a home can be minted for.
		return fmt.Errorf("%w: its ARN does not name it", errNotThisPoint)
	case ap.LifeCycleState != LifeCycleAvailable:
		return fmt.Errorf("efshome: the access point %s is %q, not available", ap.ID, ap.LifeCycleState)
	case ap.PosixUser == nil:
		return fmt.Errorf("%w: %s forces no uid, so a client's own would be used", errNotThisPoint, ap.ID)
	case ap.PosixUser.UID != s.UID || ap.PosixUser.GID != s.UID:
		return fmt.Errorf("%w: %s forces uid %d gid %d, not %d", errNotThisPoint, ap.ID, ap.PosixUser.UID,
			ap.PosixUser.GID, s.UID)
	case len(ap.PosixUser.SecondaryGIDs) > 0:
		return fmt.Errorf("%w: %s adds secondary groups %v", errNotThisPoint, ap.ID, ap.PosixUser.SecondaryGIDs)
	case ap.RootPath != s.Root:
		return fmt.Errorf("%w: %s is rooted at %q, not %q", errNotThisPoint, ap.ID, ap.RootPath, s.Root)
	case ap.CreationInfo == nil:
		return fmt.Errorf("%w: %s says nothing of how its root is created", errNotThisPoint, ap.ID)
	case ap.CreationInfo.OwnerUID != s.UID || ap.CreationInfo.OwnerGID != s.UID ||
		ap.CreationInfo.Permissions != HomeMode:
		return fmt.Errorf("%w: %s creates its root as %d:%d %s, not %d:%d %s", errNotThisPoint, ap.ID,
			ap.CreationInfo.OwnerUID, ap.CreationInfo.OwnerGID, ap.CreationInfo.Permissions, s.UID, s.UID, HomeMode)
	}

	return nil
}

// arnNamesAccessPoint reports whether arn is the access point id's.
func arnNamesAccessPoint(arn, id string) bool {
	m := accessPointARNRe.FindStringSubmatch(arn)

	return len(m) > 4 && m[4] == id
}
