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

	// THE PROOF IT WAS MINTED UNDER MUST STILL BE THE LIVE ONE once the mint answers, as a
	// home's must; and it is recorded nowhere, so Current never takes it for a home's.
	h.mu.Lock()
	live := h.proved.seq == fs.seq && !h.proved.at.IsZero() && h.now().Before(h.proved.at.Add(fileSystemProofLife))
	h.mu.Unlock()

	if !live {
		return nil, fmt.Errorf("app: %s's proof did not outlive the mint of the probe's credential, which is "+
			"made again", h.cfg.FileSystemID)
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

// adoptCheckUID is the uid the ledger records for billet's check access point, read before
// a listing is judged: and when it records none (a ledger restored from before the check
// access point was made), the uid the one access point at the check's root made under this
// deployment's check token forces, given to the check as an owner's survivor's is, so the
// judge does not refuse billet's own access point and every home with it. 0 for none.
func (h *EFSHomes) adoptCheckUID(ctx context.Context, aps []efshome.AccessPoint) (int64, error) {
	uid, known, err := h.ledger.ReadEFSHomeUID(ctx, 0, 0)
	if err != nil || known {
		return uid, err
	}

	req := alloc.EFSUIDRequest{Range: h.cfg.EffectiveUIDs()}
	survivors := 0

	var survivor efshome.AccessPoint

	for _, ap := range aps {
		if ap.PosixUser == nil {
			continue
		}

		req.InUse = append(req.InUse, ap.PosixUser.UID)

		if ap.RootPath == efshome.CheckRoot && efshome.IsCheckToken(ap.ClientToken, h.deployment, h.cfg.FileSystemID) {
			survivor = ap
			survivors++
		}
	}

	// NONE: nothing to adopt, and the judge refuses any access point at the check root.
	// MORE THAN ONE: which is billet's is the operator's to say.
	if survivors != 1 {
		return 0, nil
	}

	// PROVED BILLET'S CHECK ACCESS POINT BEFORE ITS UID IS RECORDED, which outlives it.
	// Anything less adopts nothing, and the judge refuses it as could-not-tell until an
	// operator removes it.
	uid = survivor.PosixUser.UID
	if !h.provedCheckSurvivor(aps, survivor, uid) {
		return 0, nil
	}

	req.Prefer = uid

	return h.ledger.EFSCheckUID(ctx, req)
}

// provedCheckSurvivor reports whether survivor is billet's check access point at uid: the
// check's spec exactly (available included), and the whole listing judged at that uid
// (this deployment's tag included).
func (h *EFSHomes) provedCheckSurvivor(aps []efshome.AccessPoint, survivor efshome.AccessPoint, uid int64) bool {
	return uid > 0 && efshome.CheckSpec(h.cfg.FileSystemID, uid).Prove(survivor) == nil &&
		len(JudgeEFSAccessPoints(aps, h.deployment, h.cfg.FileSystemID, uid)) == 0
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
		if found {
			h.found(ap.ID)
		}
	}

	if !found {
		if ap, err = h.createCheck(ctx, spec, uid); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}

		if err := h.listedAlone(ctx, ap.ID, uid); err != nil {
			return alloc.EFSHomeAccessPoint{}, 0, err
		}
	}

	if err := h.proveCheck(spec, uid, ap); err != nil {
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

// createCheck makes billet's check access point under the first of its client tokens that
// names none removed, read back and waited on.
//
// NO OTHER ACCESS POINT FORCES ITS UID, read now, before it is made: a uid the ledger gave
// the check on another file system, or before a ledger was restored, may be forced here by
// an owner's home, and the check's credential would act as that owner. And the file
// system's proof is dropped once it is made, so the mint after it lists everything again.
func (h *EFSHomes) createCheck(ctx context.Context, spec efshome.Spec, uid int64) (efshome.AccessPoint, error) {
	aps, err := h.listJudged(ctx)
	if err != nil {
		return efshome.AccessPoint{}, fmt.Errorf("app: list %s's access points before making billet's check "+
			"access point: %w", h.cfg.FileSystemID, err)
	}

	var own []string

	for _, ap := range aps {
		switch {
		case ap.PosixUser == nil || ap.PosixUser.UID != uid:
		case ap.RootPath == efshome.CheckRoot && efshome.IsCheckToken(ap.ClientToken, h.deployment,
			h.cfg.FileSystemID):
			own = append(own, ap.ID)
		default:
			return efshome.AccessPoint{}, fmt.Errorf("app: access point %s already forces uid %d, the one the "+
				"ledger records for billet's check access point, so none is made", ap.ID, uid)
		}
	}

	defer h.dropProof()

	// ONE MADE BEFORE UNDER A CHECK TOKEN, at the check's root and its uid, is billet's own
	// (a ledger restored from before it was recorded), and is proved and recorded rather
	// than made again beside it. Two are the operator's to tell apart.
	switch len(own) {
	case 0:
	case 1:
		return h.settledCheck(ctx, own[0])
	default:
		return efshome.AccessPoint{}, fmt.Errorf("app: %d access points at billet's check root force uid %d, and "+
			"which is billet's is the operator's to say", len(own), uid)
	}

	for gen := range efshome.MaxTokenGenerations + 1 {
		token := efshome.CheckClientTokenAt(h.deployment, h.cfg.FileSystemID, gen)

		made, err := h.efs.CreateAccessPoint(ctx, spec, token, map[string]string{
			efshome.TagName: "billet-homes-check", efshome.TagDeployment: h.deployment,
		})

		api, isAPI := errors.AsType[*awsefs.APIError](err)
		fresh := err == nil

		switch {
		case isAPI && api.Status == http.StatusConflict && api.Code == awsefs.ErrAlreadyExists.Code:
			if made, err = h.byClientToken(ctx, token, api.AccessPointID); err != nil {
				return efshome.AccessPoint{}, err
			}
		case err != nil:
			return efshome.AccessPoint{}, err
		}

		// READ BACK ALWAYS, and waited on while it is being made.
		ap, err := h.settledCheck(ctx, made.ID)

		switch {
		case notFound(err) && (fresh || !h.goneLongEnough(made.ID)):
			// JUST MADE, OR NAMED AND NOT YET LONG GONE: not yet visible is not removed.
			return efshome.AccessPoint{}, fmt.Errorf("app: billet's check access point %s is not found yet, and is "+
				"asked again", made.ID)
		case notFound(err):
			// A TOKEN EFS STILL BINDS TO A CHECK ACCESS POINT REMOVED SINCE: the next
			// generation makes it again.
			continue
		case err != nil:
			return efshome.AccessPoint{}, err
		}

		if ap.ClientToken != token {
			return efshome.AccessPoint{}, fmt.Errorf("app: access point %s, named for the check's client token, "+
				"was not made under it", ap.ID)
		}

		return ap, nil
	}

	return efshome.AccessPoint{}, fmt.Errorf("app: every one of billet's %d check client tokens names an access "+
		"point removed outside billet", efshome.MaxTokenGenerations+1)
}

// listedAlone holds a check access point just made or adopted to a listing made now: it is
// there, and nothing else forces its uid. A listing that does not show it yet is asked
// again, so nothing is minted on one that never saw it beside another at its uid.
func (h *EFSHomes) listedAlone(ctx context.Context, id string, uid int64) error {
	aps, err := h.listJudged(ctx)
	if err != nil {
		return fmt.Errorf("app: list %s's access points after making billet's check access point: %w",
			h.cfg.FileSystemID, err)
	}

	seen := false

	for _, ap := range aps {
		switch {
		case ap.PosixUser == nil || ap.PosixUser.UID != uid:
		case ap.ID == id:
			seen = true
		default:
			h.dropProof()

			return fmt.Errorf("app: access point %s forces uid %d too, the one billet's check access point %s "+
				"forces", ap.ID, uid, id)
		}
	}

	if !seen {
		h.dropProof()

		return fmt.Errorf("app: billet's check access point %s is not listed yet, and is asked again", id)
	}

	return nil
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

		h.found(ap.ID)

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
func (h *EFSHomes) proveCheck(spec efshome.Spec, uid int64, ap efshome.AccessPoint) error {
	if !efshome.IsCheckToken(ap.ClientToken, h.deployment, h.cfg.FileSystemID) {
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
