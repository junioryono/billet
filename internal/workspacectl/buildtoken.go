package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	// buildTokenWindow is how long after a build's launch was handed to its node a token is
	// minted for it: a guest that has not taken one by then refuses at its hold for its
	// token, so no token any controller minted for a build outlives its launch by more than
	// this and a token's life.
	buildTokenWindow = 15 * time.Minute
	// buildTokenLife is how long GitHub accepts an installation token after it is minted.
	buildTokenLife = time.Hour
	// heldAskBound bounds one golden_held: a poll waiting in the queue of a node busy with
	// another build's capture, or of one that stopped polling, costs a pass this long and
	// never the pass, whose renewals of running workspaces' tokens wait behind it.
	heldAskBound = 8 * time.Second
)

// buildTokens is what this process minted for one golden build, by builder compute.
type buildTokens struct {
	// launched is this process having handed the build its launch, so every token minted
	// for it since is in minted; a build another process launched may hold a token
	// nothing here knows of.
	launched bool
	// minted is every token this process minted for the build, and revoked how many of
	// them, from the first, GitHub proved ended.
	minted  []github.RepositoryToken
	revoked int
	// held is the build's guest proved at its hold claiming the application it was
	// admitted for, and tokenHeld its node saying its receiver holds the token.
	held, tokenHeld bool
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
// not build one, and otherwise recorded as this process's before it is sent.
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

	// EVERY TOKEN FOR IT IS THIS PROCESS'S FROM HERE: no process polls a build's hold, and
	// so none mints for it, before its launch was answered.
	st := c.builds[b.ID]
	if st == nil {
		st = &buildTokens{}
		c.builds[b.ID] = st
	}

	st.launched = true

	_, _, err := c.StartAt(ctx, b, nodeapi.CommandGoldenBuild, nodeapi.WorkspaceCommand{
		Image: g.Image, VCPU: g.VCPU, Memory: g.Memory, Application: applicationOf(g),
	}, nodeapi.VersionApplicationGolden)

	return err
}

// errRepositoryMoved is a build's token minted for a repository other than the one its
// golden was admitted for: the name now names another.
var errRepositoryMoved = errors.New("the repository its golden was admitted for is not the one its name names now")

// heldAndRevoked carries an application's build from its launch to its capture (#518):
// its guest is asked where it is, handed its token while it waits for one, and, once it is
// at its hold claiming the application it was admitted for, every token minted for it is
// revoked, each proved ended at GitHub, before it answers true. A guest unfit fails the
// golden. Nothing here is capture.
//
// A CAPTURE IS NEVER ASKED WHILE A TOKEN THE GUEST MAY HOLD MAY BE LIVE. The guest removes
// its token before anything of the repository runs, but its bytes may outlive that in the
// guest's memory, and so in the golden every fork restores. Tokens this process minted are
// revoked; one another process minted is known only by when it may have been: within
// buildTokenWindow of the launch, live for buildTokenLife after, on a clock tokenSkew off.
func (c *Controller) heldAndRevoked(ctx context.Context, g workspace.Golden, b workspace.Compute) (bool, error) {
	st := c.builds[b.ID]
	if st == nil {
		st = &buildTokens{}
		c.builds[b.ID] = st
	}

	if !st.held {
		held, err := c.askHeld(ctx, g, b, st)
		if err != nil || !held {
			return false, err
		}
	}

	if !st.launched {
		launched, err := time.Parse(time.RFC3339Nano, b.LaunchedAt)
		if err != nil {
			return false, fmt.Errorf("builder %s's launch time %q cannot be read, so whether a token handed to "+
				"it by another process is still live cannot be told: %w", b.ID, b.LaunchedAt, err)
		}

		if until := launched.Add(buildTokenWindow + buildTokenLife + tokenSkew); c.now().Before(until) {
			c.log.Info("an application's build was launched by another controller process, so its capture waits "+
				"until any token handed to it has expired", "golden", g.ID, "builder", b.ID, "until", until)

			return false, nil
		}
	}

	return c.revokeBuildTokens(ctx, st)
}

// askHeld asks a build's node where its guest is, carrying its token while the guest has
// not taken one, and records what the answer proves.
func (c *Controller) askHeld(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	bool, error,
) {
	var deliveries nodeapi.WorkspaceDeliveries

	if st.launched && !st.tokenHeld {
		tok, carried, err := c.buildToken(ctx, g, b, st)
		if errors.Is(err, errRepositoryMoved) {
			return false, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, err.Error())
		}

		if err != nil {
			return false, err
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
		return false, err
	}

	// WHAT THE NODE SAID IS NEVER QUOTED WITH THE TOKEN THE POLL CARRIED.
	if !res.OK || res.Workspace.Hold == nil {
		return false, fmt.Errorf("%s did not say where builder %s's guest is: %s", b.Node, b.ID,
			scrubbed(res.Error, deliveries))
	}

	hold := *res.Workspace.Hold
	if err := hold.Check(); err != nil {
		return false, fmt.Errorf("%s's answer of where builder %s's guest is: %w", b.Node, b.ID, err)
	}

	st.tokenHeld = st.tokenHeld || hold.TokenHeld

	switch hold.State {
	case nodeapi.HoldHeld:
		// HELD CLAIMING THE APPLICATION IT WAS ADMITTED FOR, or it built none of it.
		if hold.Commit != g.ApplicationCommit || hold.Digest != g.ApplicationDigest {
			return false, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"its guest is at its hold claiming no build of the application it was admitted for")
		}

		st.held = true

		return true, nil
	case nodeapi.HoldUnfit:
		c.log.Warn("an application's build is unfit at its hold; the golden fails and its builder is stopped",
			"golden", g.ID, "builder", b.ID, "reason", hold.Reason)

		return false, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"its guest refused at its hold: "+hold.Reason)
	case nodeapi.HoldNotYet:
		// A GUEST WAITING FOR A TOKEN NOTHING HERE CAN HAND IT any longer (another process
		// launched the build, or its window or its token ran out) fails here, rather than
		// waiting out its own bound.
		if !st.tokenHeld && len(deliveries) == 0 {
			return false, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"its guest holds no token to clone with, and none can be handed it: another controller process "+
					"launched it, or its token's window has passed")
		}

		return false, nil
	default:
		return false, nil
	}
}

// buildToken is the token a build's poll carries, and whether it carries one: the one this
// process minted for it, until it expires, or one minted now while the build is within
// buildTokenWindow of its launch; none past it, nor for a launch time that cannot be read,
// and the guest refuses at its hold for its token.
func (c *Controller) buildToken(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	github.RepositoryToken, bool, error,
) {
	if n := len(st.minted); n > 0 {
		tok := st.minted[n-1]

		return tok, c.now().Before(tok.ExpiresAt()), nil
	}

	launched, unread := time.Parse(time.RFC3339Nano, b.LaunchedAt)
	inWindow := unread == nil && c.now().Before(launched.Add(buildTokenWindow))

	if c.access == nil || !inWindow {
		return github.RepositoryToken{}, false, nil
	}

	tok, err := c.access.MintBuildToken(ctx, g.Scope)
	if err != nil {
		return github.RepositoryToken{}, false, fmt.Errorf("mint builder %s's token: %w", b.ID, err)
	}

	// KEPT BEFORE IT IS JUDGED, so a token refused below is revoked like any other.
	st.minted = append(st.minted, tok)

	if tok.RepositoryID != g.RepositoryID {
		return github.RepositoryToken{}, false, fmt.Errorf("%w: %s is GitHub's repository %d, and the golden was "+
			"admitted for %d", errRepositoryMoved, g.Scope, tok.RepositoryID, g.RepositoryID)
	}

	return tok, true, nil
}

// revokeBuildTokens revokes every token this process minted for a build that GitHub has
// not yet proved ended, in the order minted, answering true only once all of them are.
func (c *Controller) revokeBuildTokens(ctx context.Context, st *buildTokens) (bool, error) {
	for st.revoked < len(st.minted) {
		revokeCtx, cancel := context.WithTimeout(ctx, tokenRevokeBound)
		err := c.access.Revoke(revokeCtx, st.minted[st.revoked])

		cancel()

		if err != nil {
			return false, fmt.Errorf("revoke a golden build's token: %w", err)
		}

		st.revoked++
	}

	return true, nil
}

// settleBuildTokens forgets the builds no golden is building any longer, each once every
// token minted for it is proved revoked or is past what GitHub accepts, asking the rest's
// revocations again.
func (c *Controller) settleBuildTokens(ctx context.Context, building map[string]bool) {
	for id, st := range c.builds {
		if building[id] {
			continue
		}

		if c.access != nil {
			if _, err := c.revokeBuildTokens(ctx, st); err != nil {
				c.log.Warn("could not revoke a token minted for a golden build that has ended; it is asked again",
					"builder", id, "error", err)
			}
		}

		live := false

		for _, tok := range st.minted[st.revoked:] {
			if c.now().Before(tok.ExpiresAt().Add(tokenSkew)) {
				live = true
			}
		}

		if !live {
			delete(c.builds, id)
		}
	}
}
