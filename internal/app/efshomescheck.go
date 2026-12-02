package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/awsefs"

	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
)

// BILLET'S OWN CHECK ACCESS POINT (#1184): an empty 0700 directory at efshome.CheckRoot,
// forcing a uid the ledger gave it as the owner nobody is (organisation 0, user 0), which
// no owner is ever given. Every node that attaches EFS homes is asked to prove its tunnel
// under a credential that may mount it and write nothing.

// Probe is what a node's tunnel is proved with: billet's check access point, made and
// proved as an owner's home is, the file system's mount targets, and a credential minted
// for it alone that may mount and never write.
//
// NOT RECORDED AS ANY HOME'S CREDENTIAL: Current never takes it for one, and it is sent to
// no guest.
func (h *EFSHomes) Probe(ctx context.Context) (*nodeapi.HomeProbe, error) {
	if _, err := h.proveFileSystem(ctx); err != nil {
		return nil, err
	}

	ap, uid, err := h.ensureCheck(ctx)
	if err != nil {
		return nil, err
	}

	// AGAIN JUST BEFORE THE MINT, as a home's is.
	fs, err := h.proveFileSystem(ctx)
	if err != nil {
		return nil, err
	}

	cred, err := efshome.Mint(ctx, h.sts, efshome.MintRequest{RoleARN: h.cfg.ClientRoleARN, AccessPointARN: ap.ARN,
		FileSystemARN: fs.arn, SessionName: efshome.CheckSessionName, ReadOnly: true, Now: h.now()})
	if err != nil {
		return nil, err
	}

	return &nodeapi.HomeProbe{EFS: &nodeapi.EFSHomeDelivery{
		FileSystem: h.cfg.FileSystemID, Region: h.cfg.Region, AccessPoint: ap.ID, AccessPointARN: ap.ARN,
		MountTargets: slices.Clone(fs.targets), UID: uid,
		AccessKeyID:     cred.Credentials.AccessKeyID,
		SecretAccessKey: nodeapi.NewCredential(cred.Credentials.SecretAccessKey),
		SessionToken:    nodeapi.NewCredential(cred.Credentials.SessionToken),
		ExpiresAt:       cred.Expiration,
	}}, nil
}

// checkUID is the check access point's uid, given the first time against what EFS
// already holds, as an owner's is.
func (h *EFSHomes) checkUID(ctx context.Context) (int64, error) {
	if uid, known, err := h.ledger.ReadEFSHomeUID(ctx, 0, 0); err != nil || known {
		return uid, err
	}

	aps, err := h.listJudged(ctx)
	if err != nil {
		return 0, fmt.Errorf("app: list %s's access points before giving billet's check access point a uid: %w",
			h.cfg.FileSystemID, err)
	}

	req := alloc.EFSUIDRequest{Range: h.cfg.EffectiveUIDs()}

	for _, ap := range aps {
		if ap.PosixUser != nil {
			req.InUse = append(req.InUse, ap.PosixUser.UID)
		}
	}

	return h.ledger.EFSCheckUID(ctx, req)
}

// ensureCheck is billet's check access point, made under the deployment's check client
// token when there is none, read back, waited on until available, proved and recorded.
func (h *EFSHomes) ensureCheck(ctx context.Context) (alloc.EFSHomeAccessPoint, int64, error) {
	uid, err := h.checkUID(ctx)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	spec := efshome.CheckSpec(h.cfg.FileSystemID, uid)
	token := efshome.CheckClientToken(h.deployment, h.cfg.FileSystemID)

	recorded, found, err := h.ledger.ReadEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, 0, 0)
	if err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	var ap efshome.AccessPoint

	if found {
		ap, err = h.efs.DescribeAccessPoint(ctx, recorded.ID)
		if err != nil && !notFound(err) {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}

		// REMOVED OUTSIDE BILLET: made again below, under the same token, and recorded over.
		found = err == nil
	}

	if !found {
		made, err := h.efs.CreateAccessPoint(ctx, spec, token, map[string]string{
			efshome.TagName: "billet-homes-check", efshome.TagDeployment: h.deployment,
		})

		api, isAPI := errors.AsType[*awsefs.APIError](err)

		switch {
		case isAPI && api.Status == http.StatusConflict && api.Code == awsefs.ErrAlreadyExists.Code:
			if made, err = h.byClientToken(ctx, token, api.AccessPointID); err != nil {
				return alloc.EFSHomeAccessPoint{}, 0, err
			}
		case err != nil:
			return alloc.EFSHomeAccessPoint{}, 0, err
		}

		// READ BACK ALWAYS, and waited on while it is being made.
		if ap, err = h.settledCheck(ctx, made.ID); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
	}

	if err := h.proveCheck(spec, token, uid, ap); err != nil {
		return alloc.EFSHomeAccessPoint{}, 0, err
	}

	rec := alloc.EFSHomeAccessPoint{ID: ap.ID, ARN: ap.ARN}
	if !found || recorded != rec {
		if err := h.ledger.RecordEFSHomeAccessPoint(ctx, h.cfg.FileSystemID, 0, 0, rec); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
	}

	return rec, uid, nil
}

// settledCheck is the check access point id described once it is no longer being made,
// within the wait an owner's home is given.
func (h *EFSHomes) settledCheck(ctx context.Context, id string) (efshome.AccessPoint, error) {
	settled := time.NewTimer(h.settle)
	defer settled.Stop()

	for {
		ap, err := h.efs.DescribeAccessPoint(ctx, id)
		if err != nil {
			return efshome.AccessPoint{}, err
		}

		if ap.LifeCycleState != "creating" {
			return ap, nil
		}

		poll := time.NewTimer(h.poll)

		select {
		case <-ctx.Done():
			poll.Stop()

			return efshome.AccessPoint{}, ctx.Err()
		case <-settled.C:
			poll.Stop()

			return efshome.AccessPoint{}, fmt.Errorf("app: billet's check access point %s is still being made, and "+
				"is asked again", id)
		case <-poll.C:
		}
	}
}

// proveCheck holds a description to billet's check access point: made under this
// deployment's check token, judged as the file system's judge judges it at the uid the
// ledger gave it, available, and exactly the check's spec. Anything else drops the file
// system's proof and refuses the probe.
func (h *EFSHomes) proveCheck(spec efshome.Spec, token string, uid int64, ap efshome.AccessPoint) error {
	if ap.ClientToken != token {
		h.dropProof()

		return fmt.Errorf("app: access point %s is not billet's check access point: it was not made under this "+
			"deployment's check token", ap.ID)
	}

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{ap}, h.deployment, h.cfg.FileSystemID, uid); len(errs) > 0 {
		h.dropProof()

		return fmt.Errorf("app: billet's check access point %s is no access point of this deployment's: %w", ap.ID,
			errors.Join(errs...))
	}

	if ap.LifeCycleState != efshome.LifeCycleAvailable {
		return fmt.Errorf("app: billet's check access point %s is %q", ap.ID, ap.LifeCycleState)
	}

	if err := spec.Prove(ap); err != nil {
		return fmt.Errorf("app: access point %s is not billet's check access point: %w", ap.ID, err)
	}

	return nil
}

// Probe is nothing for a cephfs home: its node proves its own cluster.
func (CephFSHomes) Probe(context.Context) (*nodeapi.HomeProbe, error) {
	return nil, nil //nolint:nilnil // no probe is a state, not an error
}
