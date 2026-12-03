package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	// heldAskBound bounds one golden_held: a poll waiting in the queue of a node busy with
	// another build's capture, or of one that stopped polling, costs a pass this long and
	// never the pass, whose renewals of running workspaces' tokens wait behind it.
	heldAskBound = 8 * time.Second
	// buildMintsMax bounds the tokens this process mints for one build, for liveness only: a
	// guest that takes none of them refuses at its hold for its token.
	buildMintsMax = 3
)

// buildTokens is what this process minted for one golden build, by builder compute, and
// which of them GitHub proved ended, by fingerprint (agentauth.TokenFingerprint).
//
// NOT WHAT DECIDES A CAPTURE. The build's node records every token before it is pushed to
// the guest, whichever control plane minted it, and a capture is asked, and taken, only
// clearing every one it records: revoked here with proof, or past its expiry as GitHub gave
// it. What this process forgets, by a restart or a failover, costs a wait, never a token
// live in a golden.
type buildTokens struct {
	minted  []github.RepositoryToken
	revoked map[string]bool
	// tokenHeld is the node's word, at its last answer, that the guest holds a token.
	tokenHeld bool
}

// applicationOf is a golden's recorded application as the node wire carries it.
func applicationOf(g workspace.Golden) *nodeapi.GoldenApplication {
	return &nodeapi.GoldenApplication{Declaration: g.Application, Commit: g.ApplicationCommit,
		Digest: g.ApplicationDigest, Repository: g.Scope, RepositoryID: g.RepositoryID}
}

// buildTokenDelivery is a build's token as golden_held carries it.
func buildTokenDelivery(tok github.RepositoryToken) nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: tok.Repository,
		Token: nodeapi.NewCredential(tok.Bearer()), ExpiresAt: tok.ExpiresAt()}
}

// launchApplicationBuild is the launch of a golden build that brings its application up:
// refused, failing the golden, where nothing mints its token or its host's process could
// not build one.
func (c *Controller) launchApplicationBuild(ctx context.Context, g workspace.Golden, b workspace.Compute) error {
	if c.access == nil {
		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"it declares an application, and nothing here mints the token its build clones with")
	}

	if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok && target.Wire < nodeapi.VersionApplicationGolden {
		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, fmt.Sprintf("its host's node process "+
			"speaks wire %d, below the %d an application's build needs", target.Wire,
			nodeapi.VersionApplicationGolden))
	}

	_, _, err := c.StartAt(ctx, b, nodeapi.CommandGoldenBuild, nodeapi.WorkspaceCommand{
		Image: g.Image, VCPU: g.VCPU, Memory: g.Memory, Application: applicationOf(g),
	}, nodeapi.VersionApplicationGolden)

	return err
}

// errRepositoryMoved is a build's token minted for a repository other than the one its
// golden was admitted for: the name now names another.
var errRepositoryMoved = errors.New("the repository its golden was admitted for is not the one its name names now")

// heldAndCleared carries an application's build from its launch to its capture (#518): its
// guest is asked where it is, handed a token while it holds none, and, once it is at its
// hold claiming the application it was admitted for, every token this process minted for
// it is revoked, each proved ended at GitHub. It answers the fingerprints a capture clears:
// every token the build's node recorded pushed, each revoked here or past its expiry. A
// guest unfit fails the golden. Nothing here is capture.
//
// A CAPTURE IS NEVER ASKED WHILE A TOKEN THE GUEST MAY HOLD MAY BE LIVE, and the node takes
// none that does not clear every token it recorded. The guest removes its token before
// anything of the repository runs, but its bytes may outlive that in the guest's memory,
// and so in the golden every fork restores.
//
// AN EXPIRY IS GITHUB'S, as recorded with the token at its push, read on this clock with
// tokenSkew to spare: GitHub's clock may be that far behind, as every token's renewal here
// allows.
func (c *Controller) heldAndCleared(ctx context.Context, g workspace.Golden, b workspace.Compute) (
	bool, []string, error,
) {
	st := c.builds[b.ID]
	if st == nil {
		st = &buildTokens{revoked: map[string]bool{}}
		c.builds[b.ID] = st
	}

	hold, err := c.askHeld(ctx, g, b, st)
	if err != nil || hold.State != nodeapi.HoldHeld {
		return false, nil, err
	}

	if err := c.revokeBuildTokens(ctx, st); err != nil {
		return false, nil, err
	}

	now := c.now()
	cleared := make([]string, 0, len(hold.Tokens))

	for _, t := range hold.Tokens {
		if !st.revoked[t.Fingerprint] && now.Before(t.ExpiresAt.Add(tokenSkew)) {
			// NEVER THE FINGERPRINT: a token this process cannot prove ended, which another
			// minted, is waited out, as GitHub gave its expiry.
			c.log.Info("an application's build holds a token this controller cannot prove revoked; its capture "+
				"waits for the token's expiry", "golden", g.ID, "builder", b.ID, "until", t.ExpiresAt.Add(tokenSkew))

			return false, nil, nil
		}

		cleared = append(cleared, t.Fingerprint)
	}

	return true, cleared, nil
}

// askHeld asks a build's node where its guest is, carrying a token while the guest holds
// none, and answers its hold only once the guest is held claiming the application it was
// admitted for; anything else that proves it is not is the golden failed.
func (c *Controller) askHeld(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	nodeapi.GoldenHold, error,
) {
	var deliveries nodeapi.WorkspaceDeliveries

	if !st.tokenHeld {
		tok, carried, err := c.buildToken(ctx, g, b, st)
		if errors.Is(err, errRepositoryMoved) {
			return nodeapi.GoldenHold{}, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, err.Error())
		}

		if err != nil {
			return nodeapi.GoldenHold{}, err
		}

		if carried {
			deliveries = nodeapi.WorkspaceDeliveries{buildTokenDelivery(tok)}
		}
	}

	askCtx, cancel := context.WithTimeout(ctx, heldAskBound)
	defer cancel()

	res, _, err := c.Ask(askCtx, b.Node, nodeapi.CommandGoldenHeld, nodeapi.WorkspaceCommand{
		Compute: b.ID, Provider: b.Provider, Application: applicationOf(g), Deliveries: deliveries,
	}, nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider,
		MinWire: nodeapi.VersionApplicationGolden})
	if err != nil {
		return nodeapi.GoldenHold{}, err
	}

	// WHAT THE NODE SAID IS NEVER QUOTED WITH THE TOKEN THE POLL CARRIED.
	if !res.OK || res.Workspace.Hold == nil {
		return nodeapi.GoldenHold{}, fmt.Errorf("%s did not say where builder %s's guest is: %s", b.Node, b.ID,
			scrubbed(res.Error, deliveries))
	}

	hold := *res.Workspace.Hold
	if err := hold.Check(); err != nil {
		return nodeapi.GoldenHold{}, fmt.Errorf("%s's answer of where builder %s's guest is: %w", b.Node, b.ID, err)
	}

	st.tokenHeld = hold.TokenHeld

	switch hold.State {
	case nodeapi.HoldHeld:
		// HELD CLAIMING THE APPLICATION IT WAS ADMITTED FOR, or it built none of it.
		if hold.Commit != g.ApplicationCommit || hold.Digest != g.ApplicationDigest {
			return nodeapi.GoldenHold{}, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"its guest is at its hold claiming no build of the application it was admitted for")
		}
	case nodeapi.HoldUnfit:
		c.log.Warn("an application's build is unfit at its hold; the golden fails and its builder is stopped",
			"golden", g.ID, "builder", b.ID, "reason", hold.Reason)

		return nodeapi.GoldenHold{}, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"its guest refused at its hold: "+hold.Reason)
	}

	return hold, nil
}

// buildToken is the token a build's poll carries, and whether it carries one: the newest
// this process minted for it until it expires, or one minted now while fewer than
// buildMintsMax were, each held to the golden's repository by GitHub's id.
func (c *Controller) buildToken(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	github.RepositoryToken, bool, error,
) {
	if n := len(st.minted); n > 0 && c.now().Before(st.minted[n-1].ExpiresAt()) {
		return st.minted[n-1], true, nil
	}

	if c.access == nil || len(st.minted) >= buildMintsMax {
		return github.RepositoryToken{}, false, nil
	}

	tok, err := c.access.MintBuildToken(ctx, g.Scope)

	// WHAT A REFUSED ANSWER CARRIED AND GITHUB DID NOT CONFIRM REVOKED is asked again until it
	// expires: it was never handed to anyone, and may reach more than was asked.
	if left, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
		for _, unrevoked := range left.Tokens {
			c.queueRevocation(unrevoked, c.now())
		}
	}

	if err != nil {
		return github.RepositoryToken{}, false, fmt.Errorf("mint builder %s's token: %w", b.ID, err)
	}

	// ANOTHER REPOSITORY'S IS NEVER DELIVERABLE: revoked, and the golden fails.
	if tok.RepositoryID != g.RepositoryID {
		c.queueRevocation(tok, c.now())

		return github.RepositoryToken{}, false, fmt.Errorf("%w: %s is GitHub's repository %d, and the golden was "+
			"admitted for %d", errRepositoryMoved, g.Scope, tok.RepositoryID, g.RepositoryID)
	}

	st.minted = append(st.minted, tok)

	return tok, true, nil
}

// revokeBuildTokens revokes every token this process minted for a build that GitHub has not
// yet proved ended, failing on the first it cannot prove.
func (c *Controller) revokeBuildTokens(ctx context.Context, st *buildTokens) error {
	for _, tok := range st.minted {
		fingerprint := agentauth.TokenFingerprint(tok.Bearer())
		if st.revoked[fingerprint] {
			continue
		}

		revokeCtx, cancel := context.WithTimeout(ctx, tokenRevokeBound)
		err := c.access.Revoke(revokeCtx, tok)

		cancel()

		if err != nil {
			return fmt.Errorf("revoke a golden build's token: %w", err)
		}

		st.revoked[fingerprint] = true
	}

	return nil
}

// settleBuildTokens forgets the builds no golden is building any longer, every token minted
// for one and not proved revoked handed to the revocation queue, which asks again until it
// expires.
func (c *Controller) settleBuildTokens(building map[string]bool) {
	for id, st := range c.builds {
		if building[id] {
			continue
		}

		c.queueBuildTokens(st)
		delete(c.builds, id)
	}
}

// queueBuildTokens hands the revocation queue every token minted for a build and not proved
// revoked.
func (c *Controller) queueBuildTokens(st *buildTokens) {
	now := c.now()

	for _, tok := range st.minted {
		if !st.revoked[agentauth.TokenFingerprint(tok.Bearer())] {
			c.queueRevocation(tok, now)
		}
	}
}
