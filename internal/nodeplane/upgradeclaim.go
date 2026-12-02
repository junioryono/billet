package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

// upgradeClaims is the claim the plane last wrote to the ledger for each node,
// with the registration epoch it was written under, so a report that changes
// nothing writes nothing (#1256). In memory: a plane that restarted writes each
// node's next report once.
type upgradeClaims struct {
	mu      sync.Mutex
	written map[string]writtenClaim
}

type writtenClaim struct {
	epoch int64
	claim string
}

// RecordUpgradeClaim keeps what node's current process reported about its host's
// upgrade claim, under the registration epoch the plane holds for it, so a
// rollout can show the claim and refuse a retry the host would refuse. A
// superseded process's report is refused, and so is one from a registration
// whose wire does not carry the report; one the ledger's fence says came from a
// registration since replaced is not kept, and the node's next report is.
//
// ONE REPORT AT A TIME, from the cache's reading to its update, so the cache
// never holds a claim the ledger does not: two reports' writes and their cache
// updates cannot cross.
func (p *Plane) RecordUpgradeClaim(ctx context.Context, name, incarnation string, claim upgradeclaim.Claim) error {
	encoded, err := upgradeclaim.Encode(claim)
	if err != nil {
		return err
	}

	p.mu.Lock()

	n, ok := p.nodes[name]
	if !ok {
		p.mu.Unlock()

		return fmt.Errorf("%w: %s", ErrUnregistered, name)
	}

	if err := supersededLocked(n, name, incarnation); err != nil {
		p.mu.Unlock()

		return err
	}

	epoch, wire := n.ledgerEpoch, n.wireVersion

	p.mu.Unlock()

	if wire < nodeapi.VersionUpgradeClaim {
		return fmt.Errorf("%w: node %q registered at wire %d, which does not carry an upgrade claim (%d)",
			ErrRefused, name, wire, nodeapi.VersionUpgradeClaim)
	}

	if p.registrar == nil {
		return nil
	}

	p.claims.mu.Lock()
	defer p.claims.mu.Unlock()

	if p.claims.written[name] == (writtenClaim{epoch: epoch, claim: encoded}) {
		return nil
	}

	// A FENCE THAT DID NOT MATCH IS A REGISTRATION THAT MOVED, this process's own
	// as often as another's, so the answer is to report again, not superseded.
	if err := p.registrar.RecordUpgradeClaim(ctx, name, epoch, encoded); err != nil {
		return fmt.Errorf("nodeplane: could not keep node %q's upgrade claim: %w", name, err)
	}

	if p.claims.written == nil {
		p.claims.written = make(map[string]writtenClaim)
	}

	p.claims.written[name] = writtenClaim{epoch: epoch, claim: encoded}

	return nil
}

// upgradeClaim keeps one report of a node's host's upgrade claim
// (VersionUpgradeClaim).
func (h *handler) upgradeClaim(w http.ResponseWriter, r *http.Request) {
	var req nodeapi.UpgradeClaimRequest
	if !decode(w, r, &req) {
		return
	}

	claim := upgradeclaim.Claim{
		State: upgradeclaim.State(req.State), Kind: upgradeclaim.Kind(req.Kind), Dir: req.Dir,
		Step: req.Step, Failure: req.Failure, RolloutID: req.RolloutID,
		FromVersion: req.FromVersion, ToVersion: req.ToVersion, Reason: req.Reason,
	}

	// A REPORT SAYS SOMETHING: Valid refuses the unknown claim, which is what the
	// ledger holds for a node that has not reported, never what one reports.
	if err := claim.Valid(); err != nil {
		writeErr(w, http.StatusBadRequest, nodeapi.CodeRefused, err.Error())

		return
	}

	node := r.PathValue("node")

	switch err := h.plane.RecordUpgradeClaim(r.Context(), node, r.Header.Get(nodeapi.HeaderIncarnation), claim); {
	case errors.Is(err, ErrSuperseded), errors.Is(err, ErrUnregistered), errors.Is(err, ErrRefused):
		writeStoreErr(w, err)

		return
	case err != nil:
		h.log.Warn("could not keep a node's upgrade claim; its next report is kept instead",
			"node", node, "error", err)

		writeErr(w, http.StatusServiceUnavailable, nodeapi.CodeUnavailable, err.Error())

		return
	}

	w.WriteHeader(http.StatusNoContent)
}
