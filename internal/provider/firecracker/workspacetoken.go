package firecracker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// Renewal reaches a running workspace's token here; this fails the build if it stops.
var _ provider.RepositoryTokenHolder = (*Provider)(nil)

// A WORKSPACE'S REPOSITORY TOKEN REACHES ITS GUEST HERE (#1191, ADR-043): pushed to the
// guest's root receiver over the jail's vsock, which holds it in its ramfs as the
// workspace user's, read-only, where git's credential helper reads it; never the guest's
// metadata, which every process in the guest, and anything that reaches its network
// namespace, reads.

// errTokenUnanswered is a push whose receiver did not answer, or did not hold the token:
// whether the guest holds it cannot be told, so a launch leaves its fork running and is
// asked again, as errSecretsUnanswered does.
var errTokenUnanswered = errors.New("the guest's receiver did not take the workspace's repository token")

// errTokenUnsupported is a fork whose proof says its receiver holds no repository token:
// its golden was captured from a guest image whose helper reads the token from its
// metadata, which no token reaches any more, and asking again changes nothing.
var errTokenUnsupported = errors.New("its golden's guest holds no repository token in its receiver; build the " +
	"golden again from a guest image of this billet or later")

// UpdateRepositoryToken replaces the repository token a running workspace's guest pushes
// with, and nothing else of it (#512, #1001).
//
// A TOKEN LASTS AN HOUR, so the control plane mints the next one, proving the owner may
// still write, before github.RepositoryTokenRenewal is left on the last, and hands it here;
// the guest's credential helper reads what its receiver holds on every call.
//
// ONLY THE NAMED WORKSPACE'S FORK, RECORDED PROVED UNIQUE AND RELEASED, is given one, as its
// launch's delivery stage is (repositoryTokenLocked): a job's guest, another workspace's,
// one recorded for another repository, or a fork whose proof was never recorded, which may
// hold its golden's identity, is refused before its receiver is reached.
func (p *Provider) UpdateRepositoryToken(ctx context.Context, id, workspace string,
	tok agentauth.RepositoryToken,
) error {
	return p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		return p.repositoryTokenLocked(ctx, j, res, workspace, tok)
	})
}

// repositoryTokenLocked pushes tok to the receiver in j's guest, whose resources res were
// read under the lease's lock the caller holds, only when j is the named workspace's fork,
// recorded for the token's repository, proved unique and released (#938), and its proof
// says its receiver holds a token: what a fork is given before its proof every fork of its
// golden could read, and a token reaches only the workspace it was minted for. The record
// is the host's own, never the command's word. A token the guest's document refuses is
// never sent.
//
// THE RECEIVER'S ANSWER IS ITS GUEST'S WORD: held is done; a refusal by its rules, or one
// that holds no token, is a golden older than this billet; and anything else, a guest that
// does not answer among it, is errTokenUnanswered, could-not-tell.
func (p *Provider) repositoryTokenLocked(ctx context.Context, j jail, res resources, workspace string,
	tok agentauth.RepositoryToken,
) error {
	// A TOKEN THE GUEST'S DOCUMENT REFUSES IS NEVER SENT, judged before the record.
	doc, err := tok.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	document := []byte(doc)
	defer clear(document)

	switch {
	case res.Workspace == nil || res.Browser != "":
		return fmt.Errorf("firecracker: %s is not a workspace's microVM, and only a workspace is given a "+
			"repository token", j.id)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return fmt.Errorf("firecracker: %s is not recorded as workspace %s's microVM, so it is given none of "+
			"its repository token", j.id, bounded(workspace))
	case !strings.EqualFold(res.Workspace.Repository, tok.Repository):
		return fmt.Errorf("firecracker: %s is recorded for repository %s, so it is given no token for %s", j.id,
			bounded(res.Workspace.Repository), bounded(tok.Repository))
	case !res.Unique.proved() || !res.Released:
		return fmt.Errorf("firecracker: %s was never recorded proved unique and released, so it is given no "+
			"repository token", j.id)
	case !res.Unique.receivesToken():
		return fmt.Errorf("firecracker: %s: %w", j.id, errTokenUnsupported)
	}

	ctx, cancel := context.WithTimeout(ctx, secretsPushBound)
	defer cancel()

	stream, err := p.dialReceiver(ctx, j, res)
	if err != nil {
		return fmt.Errorf("%w: %w", errTokenUnanswered, err)
	}
	defer stream.Close()

	answer, err := guestsecrets.PushToken(ctx, stream, document)
	if err != nil {
		return fmt.Errorf("firecracker: hand %s its repository token: %w: %w", j.id, errTokenUnanswered, err)
	}

	// THE REASON IS ONE OF A CLOSED SET, the guest's word, never anything it wrote.
	switch {
	case answer.Outcome == guestsecrets.Held:
		return nil
	case answer.Reason == guestsecrets.TokenReasonRules || answer.Reason == guestsecrets.TokenReasonUnsupported:
		return fmt.Errorf("firecracker: %s's receiver refused its repository token (%s): %w", j.id, answer.Reason,
			errTokenUnsupported)
	default:
		return fmt.Errorf("firecracker: %s's receiver did not hold its repository token (%s): %w", j.id,
			answer.Reason, errTokenUnanswered)
	}
}
