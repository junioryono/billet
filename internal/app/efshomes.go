package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/awssts"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// efsAPI is what the EFS homes ask EFS: internal/awsefs's Client, or a test's.
type efsAPI interface {
	CreateAccessPoint(ctx context.Context, spec efshome.Spec, clientToken string,
		tags map[string]string) (efshome.AccessPoint, error)
	DescribeAccessPoint(ctx context.Context, id string) (efshome.AccessPoint, error)
	AccessPoints(ctx context.Context, fileSystem string) ([]efshome.AccessPoint, error)
	MountTargets(ctx context.Context, fileSystem string) ([]awsefs.MountTarget, error)
	DescribeFileSystem(ctx context.Context, id string) (awsefs.FileSystem, error)
	FileSystemPolicy(ctx context.Context, id string) (string, error)
}

// efsHomesLedger is what the EFS homes record: the allocator, or a test's.
type efsHomesLedger interface {
	ReadEFSHomeUID(ctx context.Context, org, user int64) (int64, bool, error)
	EFSHomeUIDGiven(ctx context.Context, uid int64) (bool, error)
	EFSHomeUID(ctx context.Context, org, user int64, req alloc.EFSUIDRequest) (int64, error)
	ReadEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64) (alloc.EFSHomeAccessPoint, bool,
		error)
	RecordEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64, ap alloc.EFSHomeAccessPoint) error
}

// fileSystemProofLife is how long a proof of the file system (its policy, encryption and
// mount targets) is used before it is read again: a policy removed after it was proved
// stops new credentials within it.
const fileSystemProofLife = 5 * time.Minute

// EFSHomes keeps workspace owners' credential homes on one EFS file system (#1176,
// #1177): at an owner's first workspace it allocates their uid, creates their access
// point and proves it is exactly their home, and for every start and renewal it mints a
// credential scoped to that one access point, only while the file system itself is
// proved: its own policy denies what billet's does and allows nothing, and it is
// encrypted. It is the control plane's: no node holds anything that could create, read
// or revoke another owner's home.
//
// NOTHING HERE RUNS INSIDE A LEDGER TRANSACTION. The uid's allocation and the access
// point's record are each one write, and every AWS call is between them.
type EFSHomes struct {
	cfg        config.EFSHomesConfig
	deployment string
	ledger     efsHomesLedger
	efs        efsAPI
	sts        efshome.Assumer
	now        func() time.Time
	// settle bounds how long a created access point is waited on to become available,
	// and poll how often it is asked.
	settle, poll time.Duration

	// mu guards the file system's proof, which concurrent starts share, and missing: when
	// each access point a token named was first not found.
	mu      sync.Mutex
	proved  efsProof
	missing map[string]time.Time
	// seq counts the proofs this process made, and mintedUnder is the proof each credential
	// minted under the live one was minted under, by its access key id: every entry goes
	// when the proof does.
	seq         int64
	mintedUnder map[string]int64
}

// efsProof is the file system as last proved: its ARN and its usable mount targets.
type efsProof struct {
	arn     string
	targets []string
	// checks are the access points the judged listing showed at the check's root under
	// one of the check's client tokens: billet's check access point, found without listing
	// again.
	checks []string
	at     time.Time
	// seq names this proof among those this process made, so a home is bound to the one
	// it was minted under.
	seq int64
}

var _ workspacectl.Homes = (*EFSHomes)(nil)

// NewEFSHomes is the EFS homes for cfg, over the control plane's own AWS credential.
func NewEFSHomes(cfg config.EFSHomesConfig, deployment string, ledger efsHomesLedger) (*EFSHomes, error) {
	if errs := config.CheckEFSHomes(cfg); len(errs) > 0 {
		return nil, fmt.Errorf("app: %w", errors.Join(errs...))
	}

	creds := awscreds.Default()

	return &EFSHomes{
		cfg: cfg, deployment: deployment, ledger: ledger,
		efs:    awsefs.New(cfg.Region, cfg.EFSEndpoint, creds, nil),
		sts:    awssts.New(cfg.Region, cfg.STSEndpoint, creds, nil),
		now:    time.Now,
		settle: time.Minute, poll: 2 * time.Second,
	}, nil
}

// Backend is config.HomesEFS.
func (*EFSHomes) Backend() string { return config.HomesEFS }

// RenewAfter is efshome.RenewAfter: half an hour credential's life.
func (*EFSHomes) RenewAfter() time.Duration { return efshome.RenewAfter }

// Home is ws's owner's home with a credential minted now for this workspace.
func (h *EFSHomes) Home(ctx context.Context, ws workspace.Workspace, _ workspace.Compute) (nodeapi.HomeDelivery,
	error,
) {
	// BY GITHUB'S IDS ONLY: a home named after a login would follow the name to whoever
	// takes it next, so an owner the ledger has no ids for has no home.
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: its owner was not recorded by GitHub's ids, and a home is "+
			"kept by them", workspacectl.ErrHomeRefused)
	}

	// THE FILE SYSTEM FIRST: no credential is minted for a file system whose own policy no
	// longer denies what billet's does, whatever its access point says.
	if _, err := h.proveFileSystem(ctx); err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	owner := agentauth.Owner{Org: ws.OrganisationID, User: ws.OwnerID}

	ap, uid, err := h.Ensure(ctx, owner)
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	session, err := efshome.SessionName(owner, ws.ID)
	if err != nil {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	}

	// AGAIN JUST BEFORE THE MINT: the proof may have outlived its life while the access
	// point was made or proved.
	fs, err := h.proveFileSystem(ctx)
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	cred, err := efshome.Mint(ctx, h.sts, efshome.MintRequest{RoleARN: h.cfg.ClientRoleARN, AccessPointARN: ap.ARN,
		FileSystemARN: fs.arn, SessionName: session, Now: h.now()})
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	// THE PROOF IT WAS MINTED UNDER MUST STILL BE THE LIVE ONE once the mint answers: one
	// dropped or lapsed meanwhile sends nothing, and the home is made again.
	h.mu.Lock()
	live := h.proved.seq == fs.seq && !h.proved.at.IsZero() && h.now().Before(h.proved.at.Add(fileSystemProofLife))
	if live {
		if h.mintedUnder == nil {
			h.mintedUnder = map[string]int64{}
		}

		h.mintedUnder[cred.Credentials.AccessKeyID] = fs.seq
	}
	h.mu.Unlock()

	if !live {
		return nodeapi.HomeDelivery{}, fmt.Errorf("app: %s's proof did not outlive the mint of owner %s's home, "+
			"which is made again", h.cfg.FileSystemID, owner)
	}

	return nodeapi.HomeDelivery{
		Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: h.cfg.FileSystemID, Region: h.cfg.Region, AccessPoint: ap.ID, AccessPointARN: ap.ARN,
			MountTargets: slices.Clone(fs.targets), UID: uid,
			AccessKeyID:     cred.Credentials.AccessKeyID,
			SecretAccessKey: nodeapi.NewCredential(cred.Credentials.SecretAccessKey),
			SessionToken:    nodeapi.NewCredential(cred.Credentials.SessionToken),
			ExpiresAt:       cred.Expiration,
		},
	}, nil
}

// Named is ws's EFS home as a destroy names it: its owner and its access point as the
// ledger records it, with no credential. A workspace whose owner was never given an access
// point names none.
func (h *EFSHomes) Named(ctx context.Context, ws workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, false, nil
	}

	home := nodeapi.HomeDelivery{Backend: config.HomesEFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}

	// THE OWNER WHATEVER THE LEDGER RECORDS OF THEIR ACCESS POINT: the node lets go of what
	// it attached to the compute, and the access point only says which it was.
	ap, found, err := h.ledger.ReadEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, ws.OrganisationID, ws.OwnerID)
	if err != nil {
		return nodeapi.HomeDelivery{}, false, err
	}

	if found {
		home.EFS = &nodeapi.EFSHomeDelivery{FileSystem: h.cfg.FileSystemID, Region: h.cfg.Region,
			AccessPoint: ap.ID, AccessPointARN: ap.ARN}
	}

	return home, true, nil
}

// proveFileSystem is the file system as proved within fileSystemProofLife, read and judged
// again past it. A file system that fails is could-not-tell to a start (it waits, and is
// asked again), never a refusal: an operator mends a policy, and the start goes on.
func (h *EFSHomes) proveFileSystem(ctx context.Context) (efsProof, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.proved.at.IsZero() && h.now().Before(h.proved.at.Add(fileSystemProofLife)) {
		return h.proved, nil
	}

	h.proved = efsProof{}

	// STAMPED WHEN IT IS OBSERVED, before the reads, so its life counts from what EFS said.
	observed := h.now()

	fs, err := h.efs.DescribeFileSystem(ctx, h.cfg.FileSystemID)
	if err != nil {
		return efsProof{}, fmt.Errorf("app: could not read %s: %w", h.cfg.FileSystemID, err)
	}

	policy, policyErr := h.efs.FileSystemPolicy(ctx, h.cfg.FileSystemID)
	if errs := JudgeEFSFileSystem(h.cfg, fs, policy, policyErr); len(errs) > 0 {
		return efsProof{}, fmt.Errorf("app: %s is not proved to confine a home to its owner: %w", h.cfg.FileSystemID,
			errors.Join(errs...))
	}

	aps, err := h.efs.AccessPoints(ctx, h.cfg.FileSystemID)
	if err != nil {
		return efsProof{}, fmt.Errorf("app: could not list %s's access points: %w", h.cfg.FileSystemID, err)
	}

	// A SIGHTING IS ONE AS SOON AS THE LISTING ANSWERS, whatever is read after it: a check
	// access point it shows restarts its absence settle (h.mu is held, as found takes it).
	var checks []string

	for _, ap := range aps {
		if ap.RootPath == efshome.CheckRoot && efshome.IsCheckToken(ap.ClientToken, h.deployment, h.cfg.FileSystemID) {
			checks = append(checks, ap.ID)
			delete(h.missing, ap.ID)
		}
	}

	if errs := JudgeEFSAccessPoints(aps, h.deployment, h.cfg.FileSystemID); len(errs) > 0 {
		// THE FIRST FEW AND A COUNT: a file system another deployment filled has thousands,
		// and this is said for every start and renewal it holds.
		shown := errs[:min(len(errs), 5)]

		return efsProof{}, fmt.Errorf("app: %s holds %d access points no home of this deployment's is: %w",
			h.cfg.FileSystemID, len(errs), errors.Join(shown...))
	}

	mts, err := h.efs.MountTargets(ctx, h.cfg.FileSystemID)
	if err != nil {
		return efsProof{}, fmt.Errorf("app: could not list %s's mount targets: %w", h.cfg.FileSystemID, err)
	}

	targets := EFSMountTargetAddrs(mts)
	if len(targets) == 0 {
		return efsProof{}, fmt.Errorf("app: %s has no available mount target with an IPv4 address", h.cfg.FileSystemID)
	}

	h.seq++
	h.proved = efsProof{arn: fs.ARN, targets: targets, checks: checks, at: observed, seq: h.seq}
	h.mintedUnder = nil

	return h.proved, nil
}

// ErrEFSNoOwnARN is a file system EFS described without its own ARN in the configured
// region, against which nothing else of it can be judged.
var ErrEFSNoOwnARN = errors.New("EFS described the file system without its own ARN")

// JudgeEFSFileSystem holds a homes file system as EFS described it to what an owner's home
// rests on: EFS's own ARN for it, in the configured region; encrypted and available; and a
// policy of its own that efshome.JudgePolicy passes. policyErr is the policy's read, and
// awsefs.ErrPolicyNotFound there is EFS's default, which admits any client. It is billet
// check's judgement and every mint's.
func JudgeEFSFileSystem(cfg config.EFSHomesConfig, fs awsefs.FileSystem, policy string, policyErr error) []error {
	// THE ARN THE POLICY IS JUDGED AGAINST IS EFS'S OWN, AND NAMES THIS FILE SYSTEM IN THE
	// CONFIGURED REGION: an answer without one would let a policy on every resource pass for
	// a policy on none, and a credential's session policy names it.
	if !strings.HasPrefix(fs.ARN, "arn:") || !strings.HasSuffix(fs.ARN, ":file-system/"+cfg.FileSystemID) ||
		!strings.Contains(fs.ARN, ":elasticfilesystem:"+cfg.Region+":") {
		return []error{fmt.Errorf("%w: %s in %s", ErrEFSNoOwnARN, cfg.FileSystemID, cfg.Region)}
	}

	var errs []error

	switch {
	case !fs.Encrypted:
		errs = append(errs, fmt.Errorf("%s is not encrypted at rest; a home holds its owner's login and "+
			"conversations, so its file system must be (create it encrypted: EFS cannot encrypt one in place)",
			cfg.FileSystemID))
	case fs.LifeCycleState != "available":
		errs = append(errs, fmt.Errorf("%s is %q, not available", cfg.FileSystemID, fs.LifeCycleState))
	}

	switch {
	case errors.Is(policyErr, awsefs.ErrPolicyNotFound):
		errs = append(errs, fmt.Errorf("%s: %w; write billet's deny-only policy (billet's Terraform module "+
			"homes-efs does)", cfg.FileSystemID, efshome.ErrNoPolicy))
	case policyErr != nil:
		errs = append(errs, fmt.Errorf("could not read %s's policy: %w", cfg.FileSystemID, policyErr))
	default:
		if err := efshome.JudgePolicy(policy, fs.ARN); err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

// JudgeEFSAccessPoints holds every access point on a homes file system to being a home
// billet made: each forces a uid (one that does not mounts as the client's own uid, which
// the access point boundary rests on no client choosing), each carries the deployment's
// tag and its owner's, is rooted at that owner's home, and, with the deployment named,
// was made under one of that owner's own client tokens; so two access points forcing one
// uid are one owner's generations, never two owners. deployment "" (billet check, on a
// host whose identity is absent) requires every access point to carry one deployment's
// tag, whichever, and judges no token.
//
// ONE PROVISIONER A FILE SYSTEM: two deployments allocating uids from ledgers of their
// own could each give the same uid, so a file system holding another's access points is
// refused, not shared.
//
// config.EFSCheckUID IS THE CHECK ACCESS POINT'S ALONE: the one at the check's root forces
// it and nothing else, and no other access point may, whether or not the check's is in the
// same listing, so the check's credential is never any owner's identity.
func JudgeEFSAccessPoints(aps []efshome.AccessPoint, deployment, fileSystem string) []error {
	var errs []error

	named := deployment != ""
	owners := map[int64]agentauth.Owner{}

	for _, ap := range aps {
		tag := ap.Tags[efshome.TagDeployment]
		owner, ok := efshome.ParseHomeTag(ap.Tags[efshome.TagHome])

		// BILLET'S OWN CHECK ACCESS POINT (#1184) is judged as the owner nobody is: rooted at
		// the check's root, forcing config.EFSCheckUID, and with the deployment named, made
		// under one of the check's own tokens.
		if _, homeTagged := ap.Tags[efshome.TagHome]; ap.RootPath == efshome.CheckRoot && !homeTagged {
			switch {
			case ap.PosixUser != nil && ap.PosixUser.UID != config.EFSCheckUID:
				errs = append(errs, fmt.Errorf("access point %s is at billet's check root and forces uid %d, not "+
					"%d, the check's", ap.ID, ap.PosixUser.UID, config.EFSCheckUID))

				continue
			case named && !efshome.IsCheckToken(ap.ClientToken, deployment, fileSystem):
				errs = append(errs, fmt.Errorf("access point %s is at billet's check root and was not made under "+
					"this deployment's check client token", ap.ID))

				continue
			}

			owner, ok = agentauth.Owner{}, true
		}

		switch {
		case ap.PosixUser == nil || ap.PosixUser.UID <= 0:
			errs = append(errs, fmt.Errorf("access point %s forces no uid, so a client through it acts as its "+
				"own", ap.ID))

			continue
		case tag == "" || (deployment != "" && tag != deployment):
			errs = append(errs, fmt.Errorf("access point %s is not this deployment's home (its %s tag is %q): a "+
				"homes file system is one deployment's alone", ap.ID, efshome.TagDeployment, tag))

			continue
		case !ok || (owner != (agentauth.Owner{}) && ap.RootPath != efshome.RootPath(owner)):
			errs = append(errs, fmt.Errorf("access point %s is not rooted at the home its %s tag names",
				ap.ID, efshome.TagHome))

			continue
		case named && owner != (agentauth.Owner{}) && !efshome.TokenOwnedBy(ap.ClientToken, deployment, fileSystem, owner):
			errs = append(errs, fmt.Errorf("access point %s was not made under its owner's client token", ap.ID))

			continue
		case owner != (agentauth.Owner{}) && ap.PosixUser.UID == config.EFSCheckUID:
			errs = append(errs, fmt.Errorf("access point %s forces uid %d, billet's check access point's, which no "+
				"owner may", ap.ID, config.EFSCheckUID))

			continue
		}

		if deployment == "" {
			deployment = tag
		}

		if prev, seen := owners[ap.PosixUser.UID]; seen && prev != owner {
			errs = append(errs, fmt.Errorf("access point %s forces uid %d, which another owner's access point "+
				"forces too", ap.ID, ap.PosixUser.UID))
		}

		owners[ap.PosixUser.UID] = owner
	}

	return errs
}

// EFSMountTargetAddrs are the mount targets a node's tunnel can be sent to: available,
// with an IPv4 address, sorted. billet check and every home use this one choice.
func EFSMountTargetAddrs(mts []awsefs.MountTarget) []string {
	var out []string

	for _, mt := range mts {
		addr, err := netip.ParseAddr(mt.IP)
		if mt.LifeCycleState != "available" || err != nil || !addr.Is4() {
			continue
		}

		out = append(out, addr.String())
	}

	slices.Sort(out)

	return out
}

// Ensure is owner's proved access point and uid, made the first time it is asked for.
//
// PROVED, NEVER ASSUMED: an access point recorded in the ledger is described again and
// held to the owner's spec every time, so one changed outside billet is never handed out,
// and one removed outside billet is made again under the owner's client token. A state
// that passes (creating, updating, deleting) is could-not-tell, and the start waits; only
// an access point whose own fields are not the home refuses it.
func (h *EFSHomes) Ensure(ctx context.Context, owner agentauth.Owner) (alloc.EFSHomeAccessPoint, int64, error) {
	if err := owner.Validate(); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	}

	uid, err := h.uid(ctx, owner)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	spec := efshome.HomeSpec(h.cfg.FileSystemID, owner, uid)

	recorded, found, err := h.ledger.ReadEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, owner.Org, owner.User)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	if found {
		ap, err := h.efs.DescribeAccessPoint(ctx, recorded.ID)

		switch {
		case err == nil:
			h.found(ap.ID)

			if err := h.prove(spec, ap, owner); err != nil {
				return alloc.EFSHomeAccessPoint{}, 0, err
			}

			return alloc.EFSHomeAccessPoint{ID: ap.ID, ARN: ap.ARN}, uid, nil
		case !notFound(err):
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
		// REMOVED OUTSIDE BILLET: made again below, and recorded over the old one.
	}

	// NO OTHER ACCESS POINT ON THIS FILE SYSTEM FORCES THE OWNER'S UID: one given on another
	// file system, or before a ledger was restored, may be forced here by an access point
	// that is not theirs, and two owners would share one identity.
	existing, err := h.uidFreeHere(ctx, owner, uid)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	var ap efshome.AccessPoint

	// ONE MADE BEFORE UNDER THE OWNER'S OWN TOKEN IS THEIRS, and is proved and recorded
	// rather than made again beside it.
	if existing != "" {
		if ap, err = h.efs.DescribeAccessPoint(ctx, existing); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}

		h.found(ap.ID)

		if err := h.prove(spec, ap, owner); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
	} else if ap, err = h.create(ctx, owner, spec); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	rec := alloc.EFSHomeAccessPoint{ID: ap.ID, ARN: ap.ARN}
	if err := h.ledger.RecordEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, owner.Org, owner.User, rec); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	return rec, uid, nil
}

// uid is owner's uid, given the first time against what EFS already holds.
//
// WHAT EFS HOLDS, NOT ONLY WHAT THE LEDGER SAYS: a ledger restored from before an owner
// was given a uid would give it again, while their access point and files survive on the
// file system. So an owner's first uid avoids every uid an access point on the file
// system forces, and is the one an access point made under the owner's own client token
// already forces, if there is one.
func (h *EFSHomes) uid(ctx context.Context, owner agentauth.Owner) (int64, error) {
	uid, known, err := h.ledger.ReadEFSHomeUID(ctx, owner.Org, owner.User)

	switch {
	case err != nil:
		return 0, err
	case known && uid == config.EFSCheckUID:
		// GIVEN UNDER A RANGE main ONCE ACCEPTED, and billet's check access point's now: an
		// access point made at it would be refused by the judge, and with it every home on
		// the file system, so this owner alone is refused until their files move.
		return 0, fmt.Errorf("%w: owner %s was given uid %d, billet's check access point's, so their home is "+
			"refused until their files are moved to a uid of their own", workspacectl.ErrHomeRefused, owner, uid)
	case known:
		return uid, nil
	}

	aps, err := h.listJudged(ctx)
	if err != nil {
		return 0, fmt.Errorf("app: list %s's access points before giving owner %s a uid: %w", h.cfg.FileSystemID,
			owner, err)
	}

	req := alloc.EFSUIDRequest{Range: h.cfg.EffectiveUIDs()}
	preferred := 0

	var survivor efshome.AccessPoint

	for _, ap := range aps {
		owned := efshome.TokenOwnedBy(ap.ClientToken, h.deployment, h.cfg.FileSystemID, owner)

		// ONE UNDER THE OWNER'S TOKEN THAT FORCES NO UID IS NO HOME, and is refused before
		// any uid is given, which would outlive it. listJudged holds such a listing first,
		// as could-not-tell; this is the refusal should a listing ever reach here without.
		if ap.PosixUser == nil {
			if owned {
				return 0, fmt.Errorf("%w: access point %s, made under owner %s's token, forces no uid",
					workspacectl.ErrHomeRefused, ap.ID, owner)
			}

			continue
		}

		req.InUse = append(req.InUse, ap.PosixUser.UID)

		if owned {
			req.Prefer = ap.PosixUser.UID
			survivor = ap
			preferred++
		}
	}

	// A SURVIVOR'S UID IS GIVEN ONLY ONCE THE SURVIVOR IS PROVED THE OWNER'S HOME at it: a
	// uid given now outlives the access point it was read from.
	if preferred == 1 {
		described, err := h.efs.DescribeAccessPoint(ctx, survivor.ID)
		if err != nil {
			return 0, err
		}

		if err := h.prove(efshome.HomeSpec(h.cfg.FileSystemID, owner, req.Prefer), described, owner); err != nil {
			return 0, err
		}
	}

	// MORE THAN ONE UNDER THE OWNER'S TOKENS IS REFUSED BEFORE ANY UID IS GIVEN: which is
	// theirs is the operator's to say, and a uid given now would outlive the answer.
	if preferred > 1 {
		return 0, fmt.Errorf("%w: %s holds %d access points made under owner %s's tokens, and a home is one",
			workspacectl.ErrHomeRefused, h.cfg.FileSystemID, preferred, owner)
	}

	uid, err = h.ledger.EFSHomeUID(ctx, owner.Org, owner.User, req)

	switch {
	case errors.Is(err, alloc.ErrEFSHomeUIDsExhausted), errors.Is(err, alloc.ErrEFSHomeUIDConflict):
		return 0, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	case err != nil:
		return 0, err
	}

	return uid, nil
}

// listJudged is the file system's access points, listed now and held to the same judgement
// as its proof: a listing the judge refuses drops the cached proof, so nothing is minted on
// what was proved before it, and is could-not-tell.
func (h *EFSHomes) listJudged(ctx context.Context) ([]efshome.AccessPoint, error) {
	aps, err := h.efs.AccessPoints(ctx, h.cfg.FileSystemID)
	if err != nil {
		// A LISTING CUT SHORT MAY HAVE SHOWN WHAT THE JUDGE REFUSES before it failed.
		h.dropProof()

		return nil, err
	}

	if errs := JudgeEFSAccessPoints(aps, h.deployment, h.cfg.FileSystemID); len(errs) > 0 {
		h.dropProof()

		return nil, fmt.Errorf("%d access points are no home of this deployment's: %w", len(errs),
			errors.Join(errs[:min(len(errs), 5)]...))
	}

	h.sawChecks(aps)

	return aps, nil
}

// sawChecks restarts the absence settle of every check access point a listing shows,
// whichever listing it is: a sighting in an owner's is one too.
func (h *EFSHomes) sawChecks(aps []efshome.AccessPoint) {
	for _, ap := range aps {
		if ap.RootPath == efshome.CheckRoot && efshome.IsCheckToken(ap.ClientToken, h.deployment, h.cfg.FileSystemID) {
			h.found(ap.ID)
		}
	}
}

// dropProof forgets the file system's proof, so the next mint proves it again.
func (h *EFSHomes) dropProof() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.proved = efsProof{}
	h.mintedUnder = nil
}

// Current is nil while the proof home's own credential was minted under is still this
// process's live proof. It proves nothing again: a proof lapsed, dropped or replaced since
// is an error, and the home is made again, which proves the file system and the access
// point afresh.
func (h *EFSHomes) Current(_ context.Context, home nodeapi.HomeDelivery) error {
	if home.EFS == nil {
		return errors.New("app: the home names no EFS access point")
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	seq, ok := h.mintedUnder[home.EFS.AccessKeyID]

	switch {
	case h.proved.at.IsZero() || !h.now().Before(h.proved.at.Add(fileSystemProofLife)):
		return fmt.Errorf("app: the proof of %s that home was made under has lapsed", h.cfg.FileSystemID)
	case !ok || seq != h.proved.seq:
		return fmt.Errorf("app: %s was proved again since the home on access point %s was made",
			h.cfg.FileSystemID, home.EFS.AccessPoint)
	}

	return nil
}

// uidFreeHere refuses an owner's uid that an access point on the file system not made
// under one of the owner's own tokens forces, and answers the id of the one access point
// made under the owner's tokens, "" for none; more than one is refused.
func (h *EFSHomes) uidFreeHere(ctx context.Context, owner agentauth.Owner, uid int64) (string, error) {
	aps, err := h.listJudged(ctx)
	if err != nil {
		return "", fmt.Errorf("app: list %s's access points before making owner %s's: %w", h.cfg.FileSystemID,
			owner, err)
	}

	var theirs []string

	for _, ap := range aps {
		owned := efshome.TokenOwnedBy(ap.ClientToken, h.deployment, h.cfg.FileSystemID, owner)
		if owned {
			theirs = append(theirs, ap.ID)
		}

		if ap.PosixUser != nil && ap.PosixUser.UID == uid && !owned {
			return "", fmt.Errorf("%w: access point %s on %s already forces owner %s's uid %d, and is not theirs",
				workspacectl.ErrHomeRefused, ap.ID, h.cfg.FileSystemID, owner, uid)
		}
	}

	switch len(theirs) {
	case 0:
		return "", nil
	case 1:
		return theirs[0], nil
	default:
		return "", fmt.Errorf("%w: %s holds %d access points made under owner %s's tokens, and a home is one",
			workspacectl.ErrHomeRefused, h.cfg.FileSystemID, len(theirs), owner)
	}
}

// prove holds an access point EFS described to owner's spec: a state that passes is
// could-not-tell, and anything else not the spec refuses the home.
func (h *EFSHomes) prove(spec efshome.Spec, ap efshome.AccessPoint, owner agentauth.Owner) error {
	// FIRST, AS THE FILE SYSTEM'S JUDGE WOULD HAVE IT, read now, whatever its state: a
	// description that contradicts the proof (its deployment's tag changed, say) drops it,
	// and the start waits until the file system is proved again.
	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{ap}, h.deployment, h.cfg.FileSystemID); len(errs) > 0 {
		h.dropProof()

		return fmt.Errorf("app: owner %s's access point %s is no home of this deployment's: %w", owner, ap.ID,
			errors.Join(errs...))
	}

	// AN ACCESS POINT EFS SAYS FAILED never becomes available: refused, so an operator
	// removes it and the home is made again.
	if ap.LifeCycleState == "error" {
		return fmt.Errorf("%w: owner %s's access point %s is in error; remove it, and the home is made again",
			workspacectl.ErrHomeRefused, owner, ap.ID)
	}

	if ap.LifeCycleState != efshome.LifeCycleAvailable {
		return fmt.Errorf("app: owner %s's access point %s is %q, and is asked again", owner, ap.ID, ap.LifeCycleState)
	}

	// NOT ASKED AGAIN EVERY PASS: an access point's fields never change once it is made,
	// so one that is not the owner's home now never will be, and the start ends until an
	// operator removes it (a home made again is proved afresh).
	if err := spec.Prove(ap); err != nil {
		return fmt.Errorf("%w: the access point %s is not owner %s's home: %w", workspacectl.ErrHomeRefused, ap.ID,
			owner, err)
	}

	return nil
}

// create makes owner's access point, reads it back, and waits until it is available and
// proved, made under one of the owner's own client tokens.
func (h *EFSHomes) create(ctx context.Context, owner agentauth.Owner, spec efshome.Spec) (efshome.AccessPoint, error) {
	for gen := range efshome.MaxTokenGenerations + 1 {
		token := efshome.ClientToken(h.deployment, h.cfg.FileSystemID, owner, gen)

		made, err := h.efs.CreateAccessPoint(ctx, spec, token, map[string]string{
			efshome.TagName: "billet-home-" + efshome.HomeTag(owner), efshome.TagDeployment: h.deployment,
			efshome.TagHome: efshome.HomeTag(owner),
		})

		api, isAPI := errors.AsType[*awsefs.APIError](err)

		fresh := err == nil

		switch {
		case isAPI && api.Status == http.StatusForbidden && api.Code == awsefs.ErrAccessPointLimit.Code:
			return efshome.AccessPoint{}, fmt.Errorf("%w: %s holds as many access points as EFS allows, one an "+
				"owner, so owner %s is given none until the limit is raised", workspacectl.ErrHomeRefused,
				h.cfg.FileSystemID, owner)
		case isAPI && api.Status == http.StatusConflict && api.Code == awsefs.ErrAlreadyExists.Code:
			// MADE BEFORE UNDER THIS TOKEN, its answer lost: EFS names it (measured 2026-12-02,
			// 409 with AccessPointId), or it is found by its token on the file system, never
			// by a tag anyone may write.
			if made, err = h.byClientToken(ctx, token, api.AccessPointID); err != nil {
				return efshome.AccessPoint{}, err
			}
		case err != nil:
			return efshome.AccessPoint{}, err
		}

		// READ BACK ALWAYS: what a create answered is not a description, and the description
		// is what is proved and recorded.
		ap, err := h.efs.DescribeAccessPoint(ctx, made.ID)

		switch {
		case notFound(err) && (fresh || !h.goneLongEnough(made.ID)):
			// JUST MADE, OR NAMED AND NOT YET LONG GONE: not yet visible is not removed, and a
			// generation made past it would be a second access point forcing the owner's uid.
			return efshome.AccessPoint{}, fmt.Errorf("app: access point %s of owner %s is not found yet, and is "+
				"asked again", made.ID, owner)
		case notFound(err):
			// A TOKEN EFS STILL BINDS TO AN ACCESS POINT REMOVED SINCE, gone for longer than any
			// lag: the next generation makes the home again.
			continue
		case err != nil:
			return efshome.AccessPoint{}, err
		}

		h.found(ap.ID)

		return h.settled(ctx, owner, spec, token, ap)
	}

	return efshome.AccessPoint{}, fmt.Errorf("%w: every one of owner %s's %d client tokens names an access point "+
		"removed outside billet", workspacectl.ErrHomeRefused, owner, efshome.MaxTokenGenerations+1)
}

// goneSettle is how long an access point a token names must have been not found before
// the token is taken as one EFS binds to a removed access point.
const goneSettle = 5 * time.Minute

// goneLongEnough reports whether id has been not found for goneSettle, remembering when it
// first was.
func (h *EFSHomes) goneLongEnough(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.missing == nil {
		h.missing = map[string]time.Time{}
	}

	first, seen := h.missing[id]
	if !seen {
		h.missing[id] = h.now()

		return false
	}

	return !h.now().Before(first.Add(goneSettle))
}

// notFound reports whether err is EFS saying, with a 404, that an access point does not
// exist: what is decided from it moves a home to its next token, so nothing else counts.
func notFound(err error) bool {
	api, ok := errors.AsType[*awsefs.APIError](err)

	return ok && api.Status == http.StatusNotFound && api.Code == awsefs.ErrAccessPointNotFound.Code
}

// found forgets that id was ever not found: an absence counts only while it lasts.
func (h *EFSHomes) found(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.missing, id)
}

// settled waits for an access point made under token to become available, and proves it.
func (h *EFSHomes) settled(ctx context.Context, owner agentauth.Owner, spec efshome.Spec, token string,
	ap efshome.AccessPoint,
) (efshome.AccessPoint, error) {
	// A TIMER, NOT THE CLOCK h.now READS: the wait is bounded by time actually passing.
	settled := time.NewTimer(h.settle)
	defer settled.Stop()

	poll := time.NewTimer(h.poll)
	defer poll.Stop()

	var err error

	// EVERY DESCRIPTION IS JUDGED BEFORE ITS STATE IS: one still being made that is already
	// no home of this deployment's drops the proof whether or not its wait ends.
	if err := h.owned(ap, token, owner); err != nil {
		return efshome.AccessPoint{}, err
	}

	for ap.LifeCycleState == "creating" {
		poll.Reset(h.poll)

		select {
		case <-ctx.Done():
			return efshome.AccessPoint{}, ctx.Err()
		case <-settled.C:
			return efshome.AccessPoint{}, fmt.Errorf("app: owner %s's access point %s is still being made, and "+
				"is asked again", owner, ap.ID)
		case <-poll.C:
		}

		if ap, err = h.efs.DescribeAccessPoint(ctx, ap.ID); err != nil {
			return efshome.AccessPoint{}, err
		}

		if err := h.owned(ap, token, owner); err != nil {
			return efshome.AccessPoint{}, err
		}
	}

	if err := h.prove(spec, ap, owner); err != nil {
		return efshome.AccessPoint{}, err
	}

	return ap, nil
}

// owned refuses a description of the access point a create made under token that is not
// that one (THE OWNER'S OWN TOKEN, NAMED: one made under another, or under none, is not the
// one this create made, whatever its fields), and holds one the file system's judge
// refuses; either drops the proof.
func (h *EFSHomes) owned(ap efshome.AccessPoint, token string, owner agentauth.Owner) error {
	if ap.ClientToken != token {
		h.dropProof()

		return fmt.Errorf("%w: EFS answered access point %s, not made under owner %s's client token",
			workspacectl.ErrHomeRefused, ap.ID, owner)
	}

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{ap}, h.deployment, h.cfg.FileSystemID); len(errs) > 0 {
		h.dropProof()

		return fmt.Errorf("app: owner %s's access point %s is no home of this deployment's: %w", owner, ap.ID,
			errors.Join(errs...))
	}

	return nil
}

// byClientToken is the access point made under token: the one EFS named, or the one on
// the file system carrying the token.
func (h *EFSHomes) byClientToken(ctx context.Context, token, named string) (efshome.AccessPoint, error) {
	if named != "" {
		return efshome.AccessPoint{ID: named}, nil
	}

	aps, err := h.listJudged(ctx)
	if err != nil {
		return efshome.AccessPoint{}, err
	}

	if i := slices.IndexFunc(aps, func(ap efshome.AccessPoint) bool { return ap.ClientToken == token }); i >= 0 {
		// A SIGHTING IN A LISTING IS ONE: its absence settle starts again.
		h.found(aps[i].ID)

		return aps[i], nil
	}

	return efshome.AccessPoint{}, errors.New("app: EFS said an access point was made under this home's client " +
		"token and lists none carrying it")
}

// CephFSHomes is the cephfs backend's half on the control plane (#513): a home is
// attached by its node from node.ceph.homes, so a start carries only the backend and the
// owner by GitHub's ids, and nothing lapses.
type CephFSHomes struct{}

var _ workspacectl.Homes = CephFSHomes{}

// Backend is config.HomesCephFS.
func (CephFSHomes) Backend() string { return config.HomesCephFS }

// RenewAfter is zero: a cephfs home's key does not lapse.
func (CephFSHomes) RenewAfter() time.Duration { return 0 }

// Current is always nil: nothing of a cephfs home is proved on the control plane.
func (CephFSHomes) Current(context.Context, nodeapi.HomeDelivery) error { return nil }

// Named is ws's owner's cephfs home, by GitHub's ids, as a destroy names it.
func (CephFSHomes) Named(_ context.Context, ws workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, false, nil
	}

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}, true, nil
}

// Home is ws's owner's cephfs home, by GitHub's ids.
func (CephFSHomes) Home(_ context.Context, ws workspace.Workspace, _ workspace.Compute) (nodeapi.HomeDelivery, error) {
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: its owner was not recorded by GitHub's ids, and a home is "+
			"kept by them", workspacectl.ErrHomeRefused)
	}

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}, nil
}
