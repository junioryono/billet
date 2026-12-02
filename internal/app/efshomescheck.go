package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/awsefs"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/nodeapi"
)

// BILLET'S OWN CHECK ACCESS POINT (#1184): an empty 0700 directory at efshome.CheckRoot,
// forcing config.EFSCheckUID, a uid no uid_range may hold, no owner is ever given and the
// judge accepts on no other access point. Every node that attaches EFS homes is asked to
// prove its tunnel under a credential that may mount it and write nothing.
//
// NOTHING OF IT IS IN THE LEDGER: it is found in each judged listing by its root and its
// client token, so a ledger restored from any time has nothing to disagree with EFS about.

// Probe is what a node's tunnel is proved with: billet's check access point, made and
// proved as an owner's home is, the file system's mount targets, and a credential minted
// for it alone that may mount and never write.
//
// NOT RECORDED AS ANY HOME'S CREDENTIAL: Current never takes it for one, and it is sent to
// no guest.
func (h *EFSHomes) Probe(ctx context.Context) (*nodeapi.HomeProbe, error) {
	proof, err := h.proveFileSystem(ctx)
	if err != nil {
		return nil, err
	}

	// NO OWNER HOLDS THE CHECK'S UID: a range main once accepted may have given it, and the
	// check's credential would then be that owner's identity wherever their files survive.
	if given, err := h.ledger.EFSHomeUIDGiven(ctx, config.EFSCheckUID); err != nil || given {
		if err == nil {
			err = fmt.Errorf("app: the ledger gives uid %d, billet's check access point's, to an owner, so no "+
				"probe is minted until that owner's files are moved to a uid of their own", config.EFSCheckUID)
		}

		return nil, err
	}

	ap, err := h.ensureCheck(ctx, proof.checks)
	if err != nil {
		return nil, err
	}

	// AGAIN JUST BEFORE THE MINT, as a home's is.
	fs, err := h.proveFileSystem(ctx)
	if err != nil {
		return nil, err
	}

	// THE LISTING JUST BEFORE THE MINT SHOWS THIS CHECK ACCESS POINT ALONE: one a lagging
	// listing hid is the operator's to tell apart, as two in the first listing are, and a
	// listing that does not show it yet is asked again by the next pass.
	switch {
	case len(fs.checks) == 0:
		h.dropProof()

		return nil, fmt.Errorf("app: %s does not list billet's check access point %s yet, and is asked again",
			h.cfg.FileSystemID, ap.ID)
	case len(fs.checks) > 1 || fs.checks[0] != ap.ID:
		return nil, fmt.Errorf("app: %s lists access points %v at billet's check root under its client tokens, "+
			"and which is billet's is the operator's to say", h.cfg.FileSystemID, fs.checks)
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
		MountTargets: slices.Clone(fs.targets), UID: config.EFSCheckUID,
		AccessKeyID:     cred.Credentials.AccessKeyID,
		SecretAccessKey: nodeapi.NewCredential(cred.Credentials.SecretAccessKey),
		SessionToken:    nodeapi.NewCredential(cred.Credentials.SessionToken),
		ExpiresAt:       cred.Expiration,
	}}, nil
}

// ensureCheck is billet's check access point: the one the file system's judged listing
// showed (own, from its proof) at the check's root under one of this deployment's check
// client tokens, or, with none, one made under the first of those tokens that names none
// removed; read back, waited on until available and proved. Two are the operator's to
// tell apart. Nothing is listed again: at EFS's ten thousand access points a listing is
// a hundred pages.
func (h *EFSHomes) ensureCheck(ctx context.Context, own []string) (efshome.AccessPoint, error) {
	for _, id := range own {
		// A SIGHTING IN A LISTING IS ONE: its absence settle starts again.
		h.found(id)
	}

	spec := efshome.CheckSpec(h.cfg.FileSystemID, config.EFSCheckUID)

	var (
		ap  efshome.AccessPoint
		err error
	)

	switch len(own) {
	case 0:
		ap, err = h.createCheck(ctx, spec)
	case 1:
		ap, err = h.settledCheck(ctx, own[0])
		if notFound(err) {
			// LISTED, AND GONE SINCE: the proof that listed it goes, and the next probe
			// lists again.
			h.dropProof()
		}
	default:
		return efshome.AccessPoint{}, fmt.Errorf("app: %d access points at billet's check root were made under its "+
			"client tokens, and which is billet's is the operator's to say", len(own))
	}

	if err != nil {
		return efshome.AccessPoint{}, err
	}

	if err := h.proveCheck(spec, ap); err != nil {
		return efshome.AccessPoint{}, err
	}

	return ap, nil
}

// createCheck makes billet's check access point under the first of its client tokens that
// names none removed, read back and waited on; the file system's proof is dropped once it
// is made, so the mint after it lists everything again.
func (h *EFSHomes) createCheck(ctx context.Context, spec efshome.Spec) (efshome.AccessPoint, error) {
	defer h.dropProof()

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

// proveCheck holds a description to billet's check access point: made under one of this
// deployment's check tokens, judged as the file system's judge judges it, available, and
// exactly the check's spec. Anything else drops the file system's proof and refuses the
// probe.
func (h *EFSHomes) proveCheck(spec efshome.Spec, ap efshome.AccessPoint) error {
	if !efshome.IsCheckToken(ap.ClientToken, h.deployment, h.cfg.FileSystemID) {
		h.dropProof()

		return fmt.Errorf("app: access point %s is not billet's check access point: it was not made under this "+
			"deployment's check token", ap.ID)
	}

	if errs := JudgeEFSAccessPoints([]efshome.AccessPoint{ap}, h.deployment, h.cfg.FileSystemID); len(errs) > 0 {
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
func (*CephFSHomes) Probe(context.Context) (*nodeapi.HomeProbe, error) {
	return nil, nil //nolint:nilnil // no probe is a state, not an error
}
