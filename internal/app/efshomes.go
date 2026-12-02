package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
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
}

// efsHomesLedger is what the EFS homes record: the allocator, or a test's.
type efsHomesLedger interface {
	EFSHomeUID(ctx context.Context, org, user int64, r config.UIDRange) (int64, error)
	ReadEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64) (alloc.EFSHomeAccessPoint, bool,
		error)
	RecordEFSHomeAccessPoint(ctx context.Context, fileSystem string, org, user int64, ap alloc.EFSHomeAccessPoint) error
}

// EFSHomes keeps workspace owners' credential homes on one EFS file system (#1176,
// #1177): at an owner's first workspace it allocates their uid, creates their access
// point and proves it is exactly their home, and for every start and renewal it mints a
// credential scoped to that one access point. It is the control plane's: no node holds
// anything that could create, read or revoke another owner's home.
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

	owner := agentauth.Owner{Org: ws.OrganisationID, User: ws.OwnerID}

	ap, uid, err := h.Ensure(ctx, owner)
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	targets, err := h.mountTargets(ctx)
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	session, err := efshome.SessionName(owner, ws.ID)
	if err != nil {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	}

	cred, err := efshome.Mint(ctx, h.sts, efshome.MintRequest{RoleARN: h.cfg.ClientRoleARN, AccessPointARN: ap.ARN,
		FileSystemID: h.cfg.FileSystemID, SessionName: session, Now: h.now()})
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	return nodeapi.HomeDelivery{
		Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: h.cfg.FileSystemID, Region: h.cfg.Region, AccessPoint: ap.ID, AccessPointARN: ap.ARN,
			MountTargets: targets, UID: uid,
			AccessKeyID:     cred.Credentials.AccessKeyID,
			SecretAccessKey: nodeapi.NewCredential(cred.Credentials.SecretAccessKey),
			SessionToken:    nodeapi.NewCredential(cred.Credentials.SessionToken),
			ExpiresAt:       cred.Expiration,
		},
	}, nil
}

// Ensure is owner's proved access point and uid, made the first time it is asked for.
//
// PROVED, NEVER ASSUMED: an access point recorded in the ledger is described again and
// held to the owner's spec every time, so one changed outside billet is never handed out,
// and one removed outside billet is made again under the owner's client token.
func (h *EFSHomes) Ensure(ctx context.Context, owner agentauth.Owner) (alloc.EFSHomeAccessPoint, int64, error) {
	if err := owner.Validate(); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	}

	uid, err := h.ledger.EFSHomeUID(ctx, owner.Org, owner.User, h.cfg.EffectiveUIDs())

	switch {
	case errors.Is(err, alloc.ErrEFSHomeUIDsExhausted):
		return alloc.EFSHomeAccessPoint{}, 0, fmt.Errorf("%w: %w", workspacectl.ErrHomeRefused, err)
	case err != nil:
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
			// NOT ASKED AGAIN EVERY PASS: an access point's fields never change once it is
			// made, so one that is not the owner's home now never will be, and the start
			// ends until an operator removes it (a home made again is proved afresh).
			if err := spec.Prove(ap); err != nil {
				return alloc.EFSHomeAccessPoint{}, 0, fmt.Errorf("%w: the access point %s recorded as owner %s's "+
					"home is no longer it: %w", workspacectl.ErrHomeRefused, ap.ID, owner, err)
			}

			return alloc.EFSHomeAccessPoint{ID: ap.ID, ARN: ap.ARN}, uid, nil
		case !errors.Is(err, awsefs.ErrAccessPointNotFound):
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
		// REMOVED OUTSIDE BILLET: made again below, and recorded over the old one.
	}

	ap, err := h.create(ctx, owner, spec)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	rec := alloc.EFSHomeAccessPoint{ID: ap.ID, ARN: ap.ARN}
	if err := h.ledger.RecordEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, owner.Org, owner.User, rec); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	return rec, uid, nil
}

// create makes owner's access point and waits until it is available and proved.
func (h *EFSHomes) create(ctx context.Context, owner agentauth.Owner, spec efshome.Spec) (efshome.AccessPoint, error) {
	token := efshome.ClientToken(h.deployment, owner)

	ap, err := h.efs.CreateAccessPoint(ctx, spec, token, map[string]string{
		efshome.TagName: "billet-home-" + efshome.HomeTag(owner), efshome.TagDeployment: h.deployment,
		efshome.TagHome: efshome.HomeTag(owner),
	})

	var api *awsefs.APIError

	switch {
	case errors.As(err, &api) && api.Code == awsefs.ErrAlreadyExists.Code:
		// MADE BEFORE UNDER THIS TOKEN, its answer lost: found by its token, never by a tag
		// anyone may write.
		if ap, err = h.byClientToken(ctx, token, api.AccessPointID); err != nil {
			return efshome.AccessPoint{}, err
		}
	case err != nil:
		return efshome.AccessPoint{}, err
	}

	deadline := h.now().Add(h.settle)

	for ap.LifeCycleState == "creating" && h.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return efshome.AccessPoint{}, ctx.Err()
		case <-time.After(h.poll):
		}

		if ap, err = h.efs.DescribeAccessPoint(ctx, ap.ID); err != nil {
			return efshome.AccessPoint{}, err
		}
	}

	if ap.ClientToken != "" && ap.ClientToken != token {
		return efshome.AccessPoint{}, fmt.Errorf("app: EFS answered access point %s, made under another client "+
			"token, for owner %s's home", ap.ID, owner)
	}

	if err := spec.Prove(ap); err != nil {
		return efshome.AccessPoint{}, fmt.Errorf("app: the access point made for owner %s's home: %w", owner, err)
	}

	return ap, nil
}

// byClientToken is the access point made under token: the one EFS named, or the one on
// the file system carrying the token.
func (h *EFSHomes) byClientToken(ctx context.Context, token, named string) (efshome.AccessPoint, error) {
	if named != "" {
		return h.efs.DescribeAccessPoint(ctx, named)
	}

	aps, err := h.efs.AccessPoints(ctx, h.cfg.FileSystemID)
	if err != nil {
		return efshome.AccessPoint{}, err
	}

	if i := slices.IndexFunc(aps, func(ap efshome.AccessPoint) bool { return ap.ClientToken == token }); i >= 0 {
		return aps[i], nil
	}

	return efshome.AccessPoint{}, errors.New("app: EFS said an access point was made under this home's client " +
		"token and lists none carrying it")
}

// mountTargets are the file system's available mount targets' addresses, sorted, which a
// node's tunnel tries in turn.
func (h *EFSHomes) mountTargets(ctx context.Context) ([]string, error) {
	mts, err := h.efs.MountTargets(ctx, h.cfg.FileSystemID)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, mt := range mts {
		addr, err := netip.ParseAddr(mt.IP)
		if mt.LifeCycleState != "available" || err != nil || !addr.Is4() {
			continue
		}

		out = append(out, addr.String())
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("app: %s has no available mount target with an IPv4 address", h.cfg.FileSystemID)
	}

	slices.Sort(out)

	return out, nil
}
