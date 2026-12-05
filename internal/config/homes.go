package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// HomesConfig is where a deployment's workspace owners' credential homes live
// (#513): one backend for the whole deployment.
type HomesConfig struct {
	// Backend is HomesCephFS, one CephFS volume the control plane provisions (#513,
	// #1157), or HomesEFS, one EFS file system the control plane provisions (#1176).
	// Required.
	Backend string `yaml:"backend"`
	// CephFS is the CephFS volume and the identity the control plane provisions homes
	// with, required for HomesCephFS and refused otherwise.
	CephFS *CephFSHomesConfig `yaml:"cephfs,omitempty"`
	// EFS is the EFS file system and the role a workspace's credential is minted from,
	// required for HomesEFS and refused otherwise.
	EFS *EFSHomesConfig `yaml:"efs,omitempty"`
	// Persist are directories under the home's owner's ~ in a workspace, each a relative
	// path such as .aws/sso, kept in the home beneath HomePersistDir and linked from ~ by
	// the guest's start (#1339), so a tool's sign-in reaches every workspace of the owner.
	// Absent is none. Held to CheckHomePersist.
	Persist []string `yaml:"persist,omitempty"`
}

// The homes backends, as server.workspaces.homes.backend and a node's registration
// name them.
const (
	HomesCephFS = "cephfs"
	HomesEFS    = "efs"
)

// EFSHomesConfig is the deployment's one EFS file system for homes, and the role the
// control plane assumes to mint a workspace's credential for its owner's access point.
//
// THE CONTROL PLANE PROVISIONS, NEVER A NODE: an access point per owner, with a uid
// the ledger allocates, is created here, and a node is handed only a credential that
// reaches its owner's one access point, so no node holds what could create, read or
// revoke another owner's home (#1157).
type EFSHomesConfig struct {
	// Region is the file system's region, which STS and EFS are asked in.
	Region string `yaml:"region"`
	// FileSystemID is the file system, `fs-` and its hex id.
	FileSystemID string `yaml:"file_system_id"`
	// ClientRoleARN is the role a workspace's credential is minted from. It trusts the
	// control plane's own principal alone and allows ClientMount and ClientWrite through
	// an access point; each mint narrows it to one owner's access point by a session
	// policy.
	ClientRoleARN string `yaml:"client_role_arn"`
	// UIDs is the range owners' uids are allocated from, one per owner, never shared and
	// never freed, and billet's own check access point's beside them. Absent is
	// DefaultEFSHomeUIDs.
	UIDs *UIDRange `yaml:"uid_range,omitempty"`
	// EFSEndpoint and STSEndpoint override the regional endpoints, for a VPC interface
	// endpoint.
	EFSEndpoint string `yaml:"efs_endpoint,omitempty"`
	STSEndpoint string `yaml:"sts_endpoint,omitempty"`
}

// UIDRange is an inclusive range of POSIX ids.
type UIDRange struct {
	First int64 `yaml:"first"`
	Last  int64 `yaml:"last"`
}

// Contains reports whether id is in the range.
func (r UIDRange) Contains(id int64) bool { return id >= r.First && id <= r.Last }

// DefaultEFSHomeUIDs is the range owners' uids come from when the config names none.
//
// ABOVE EVERY ID THE GUEST IMAGE MAY HAND OUT ITSELF (guestImageIDs), so a home's files,
// which a guest's NFS client shows under the access point's uid, never appear to be
// owned by a guest's own user or by a container's subordinate id.
var DefaultEFSHomeUIDs = UIDRange{First: 1_000_000_000, Last: 1_999_999_999}

// maxEFSHomeUID is the highest uid billet allocates: below 2^31, so no tool that reads
// a uid as a signed 32-bit integer sees a negative one.
const maxEFSHomeUID = 1<<31 - 1

// guestImageIDs are the ids the guest image's own accounts and subordinate ranges may
// take, which an owner's uid may not: its users and groups below 65536 (Ubuntu 24.04's
// UID_MAX is 60000, nobody 65534), and the subordinate range useradd allocates from,
// SUB_UID_MIN 100000 to SUB_UID_MAX 600100000 plus one SUB_UID_COUNT of 65536 (read
// from Ubuntu 24.04.5's /etc/login.defs, 2026-12-02, which the image build does not
// change).
var guestImageIDs = []UIDRange{{First: 0, Last: 65535}, {First: 100000, Last: 600100000 + 65536 - 1}}

// GuestImageID reports whether id is one the guest image's own accounts or subordinate
// ranges may take, which no home's uid may be.
func GuestImageID(id int64) bool {
	for _, g := range guestImageIDs {
		if g.Contains(id) {
			return true
		}
	}

	return false
}

// MaxEFSHomeUID is the highest uid an owner's home may force: below 2^31.
const MaxEFSHomeUID = maxEFSHomeUID

// EFSCheckUID is the uid billet's own check access point forces (#1184), and no owner's
// home ever may: no uid_range may hold it, the allocator never gives it, and the access
// point judge accepts it on the check's own access point alone. One constant, so a ledger
// restored from any time and the file system never disagree about it. Just above the
// default range, below 2^31, and outside every id the guest image's accounts and
// subordinate ranges may take.
const EFSCheckUID int64 = 2_000_000_000

// fsIDRe is an EFS file system id as AWS writes it.
var fsIDRe = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)

// iamRoleARNRe is an IAM role's ARN, with its partition captured.
var iamRoleARNRe = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::\d{12}:role/[\w+=,.@/-]{1,512}$`)

// AWSPartition is the ARN partition a region belongs to.
func AWSPartition(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}

// HomesBackend is the deployment's credential homes backend, or "" when its workspaces
// have none.
func (c *Config) HomesBackend() string {
	if c == nil || c.Server == nil || c.Server.Workspaces == nil || c.Server.Workspaces.Homes == nil {
		return ""
	}

	return c.Server.Workspaces.Homes.Backend
}

// EffectiveUIDs is the configured range, or the default.
func (e *EFSHomesConfig) EffectiveUIDs() UIDRange {
	if e == nil || e.UIDs == nil {
		return DefaultEFSHomeUIDs
	}

	return *e.UIDs
}

func (h *HomesConfig) normalize() {
	if h == nil {
		return
	}

	h.Backend = strings.TrimSpace(h.Backend)
	h.CephFS.normalize()

	for i, e := range h.Persist {
		h.Persist[i] = strings.TrimSpace(e)
	}

	if h.EFS == nil {
		return
	}

	e := h.EFS
	e.Region = strings.TrimSpace(e.Region)
	e.FileSystemID = strings.TrimSpace(e.FileSystemID)
	e.ClientRoleARN = strings.TrimSpace(e.ClientRoleARN)
	e.EFSEndpoint = strings.TrimSpace(e.EFSEndpoint)
	e.STSEndpoint = strings.TrimSpace(e.STSEndpoint)
}

// validateHomes checks `server.workspaces.homes`.
func (c *Config) validateHomes() []error {
	if c.Server == nil || c.Server.Workspaces == nil || c.Server.Workspaces.Homes == nil {
		return nil
	}

	h := c.Server.Workspaces.Homes

	if err := CheckHomePersist(h.Persist); err != nil {
		return []error{fmt.Errorf("server.workspaces.homes.persist: %w", err)}
	}

	switch h.Backend {
	case HomesEFS:
		switch {
		case h.EFS == nil:
			return []error{errors.New("server.workspaces.homes.backend is efs, and its efs block is missing")}
		case h.CephFS != nil:
			return []error{errors.New("server.workspaces.homes.backend is efs, and a cephfs block is written " +
				"beside it: remove it, or set backend: cephfs")}
		}

		return CheckEFSHomes(*h.EFS)
	case HomesCephFS:
		switch {
		case h.EFS != nil:
			return []error{errors.New("server.workspaces.homes.backend is cephfs, and an efs block is written " +
				"beside it: remove it, or set backend: efs")}
		case h.CephFS == nil:
			return []error{errors.New("server.workspaces.homes.backend is cephfs, and its cephfs block is " +
				"missing: the control plane provisions every home, with the identity it names")}
		}

		// A NODE'S RBD IDENTITY IN THE SAME FILE, the single-host shape, stays apart from
		// this one: neither key may do the other's work.
		rbdUser := ""
		if c.Node != nil && c.Node.Ceph != nil {
			rbdUser = c.Node.Ceph.User
		}

		return CheckCephFSHomes(*h.CephFS, rbdUser)
	default:
		return []error{fmt.Errorf("server.workspaces.homes.backend %q is not a homes backend: %s or %s",
			h.Backend, HomesCephFS, HomesEFS)}
	}
}

// CheckEFSHomes refuses an EFS homes block billet cannot safely act on. Exported, and
// taking a value, so the control plane's homes client checks what it is built from
// whether or not it came through Load.
func CheckEFSHomes(e EFSHomesConfig) []error {
	var errs []error

	if !awsRegionRe.MatchString(e.Region) {
		errs = append(errs, fmt.Errorf("server.workspaces.homes.efs.region %q is not an AWS region such as us-east-1",
			e.Region))
	}

	if !fsIDRe.MatchString(e.FileSystemID) {
		errs = append(errs, fmt.Errorf("server.workspaces.homes.efs.file_system_id %q is not an EFS file system id such "+
			"as fs-0123456789abcdef0", e.FileSystemID))
	}

	switch m := iamRoleARNRe.FindStringSubmatch(e.ClientRoleARN); {
	case m == nil:
		errs = append(errs, fmt.Errorf("server.workspaces.homes.efs.client_role_arn %q is not an IAM role's ARN",
			e.ClientRoleARN))
	case awsRegionRe.MatchString(e.Region) && m[1] != AWSPartition(e.Region):
		errs = append(errs, fmt.Errorf("server.workspaces.homes.efs.client_role_arn is in the %s partition and the region "+
			"%s is in %s", m[1], e.Region, AWSPartition(e.Region)))
	}

	for _, f := range []struct{ field, value string }{
		{"server.workspaces.homes.efs.efs_endpoint", e.EFSEndpoint},
		{"server.workspaces.homes.efs.sts_endpoint", e.STSEndpoint},
	} {
		if err := checkSignedEndpoint(f.field, f.value); err != nil {
			errs = append(errs, err)
		}
	}

	return append(errs, checkUIDRange(e.EffectiveUIDs())...)
}

// checkUIDRange refuses a range an owner's uid could not safely come from.
func checkUIDRange(r UIDRange) []error {
	switch {
	case r.First <= 0 || r.Last > maxEFSHomeUID:
		return []error{fmt.Errorf("server.workspaces.homes.efs.uid_range %d to %d is not inside 1 to %d: an owner's uid "+
			"is never 0, which is root, and stays below 2^31", r.First, r.Last, maxEFSHomeUID)}
	case r.Last < r.First:
		return []error{fmt.Errorf("server.workspaces.homes.efs.uid_range %d to %d holds no uid", r.First, r.Last)}
	case r.Contains(EFSCheckUID):
		return []error{fmt.Errorf("server.workspaces.homes.efs.uid_range %d to %d holds %d, the uid billet's own "+
			"check access point forces, which no owner may have", r.First, r.Last, EFSCheckUID)}
	}

	for _, g := range guestImageIDs {
		if r.First <= g.Last && g.First <= r.Last {
			return []error{fmt.Errorf("server.workspaces.homes.efs.uid_range %d to %d overlaps %d to %d, ids the guest "+
				"image's own accounts or their subordinate ranges may take, so a home's files would appear "+
				"to belong to one of them; the default is %d to %d", r.First, r.Last, g.First, g.Last,
				DefaultEFSHomeUIDs.First, DefaultEFSHomeUIDs.Last)}
		}
	}

	return nil
}
