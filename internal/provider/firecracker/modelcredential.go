package firecracker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
)

// UpdateModelCredential replaces the model credential a running workspace's guest
// reads, and nothing else in its metadata (#513).
//
// A BEDROCK CREDENTIAL LASTS AN HOUR, and a workspace lives for days, so whoever
// runs the workspace (#509's loop) mints the next one before the last expires and
// hands it here. The guest's key helper reads MMDS on every call, so the next call
// prints the new one.
func (p *Provider) UpdateModelCredential(ctx context.Context, id string, cred agentauth.ModelCredential) error {
	doc, err := cred.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	return p.mergeMetadata(ctx, id, agentauth.MetadataModelCredential, doc, "model credential")
}

// Renewal reaches a running workspace's token here; this fails the build if it stops.
var _ provider.RepositoryTokenHolder = (*Provider)(nil)

// UpdateRepositoryToken replaces the repository token a running workspace's guest
// pushes with, and nothing else in its metadata (#512, #1001).
//
// A TOKEN LASTS AN HOUR, so the control plane mints the next one, proving the
// owner may still write, before github.RepositoryTokenRenewal is left on the last,
// and hands it here; the guest's credential helper reads MMDS on every call.
//
// ONLY THE NAMED WORKSPACE'S FORK, RECORDED PROVED UNIQUE AND RELEASED, is given one, as
// its launch's delivery stage is (repositoryTokenLocked): a job's guest, another
// workspace's, one recorded for another repository, or a fork whose proof was never
// recorded, which may hold its golden's identity, is refused before any VMM is asked.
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

// repositoryTokenLocked merges tok into the guest's metadata of j, whose resources res
// were read under the lease's lock the caller holds, only when j is the named
// workspace's fork, recorded for the token's repository, proved unique and released
// (#938): what a fork is given before its proof every fork of its golden could read,
// and a token reaches only the workspace it was minted for. The record is the host's
// own, never the command's word. A token the guest's document refuses is never sent.
func (p *Provider) repositoryTokenLocked(ctx context.Context, j jail, res resources, workspace string,
	tok agentauth.RepositoryToken,
) error {
	// A TOKEN THE GUEST'S DOCUMENT REFUSES IS NEVER SENT, judged before the record.
	doc, err := tok.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	switch {
	case res.Workspace == nil:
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
	}

	return p.mergeMetadataLocked(ctx, j, agentauth.MetadataRepositoryToken, doc, "repository token")
}

// mergeMetadata replaces one key under the guest's latest/meta-data/billet with
// doc, which carries a credential, and leaves every other key as it was. what names
// the credential in an error, which never carries it.
//
// A MERGE, MEASURED: on Firecracker v1.16.1 (2026-11-30) a PATCH of /mmds replaced
// the one key it named and kept every sibling (the command, the runner's
// registration, the home), so nothing else the guest was given is lost or resent.
//
// THE VMM IS ASKED WHO IT IS before it is given anything: through newVMMAPIAs, so
// the socket's far end is the jail's account, and by its id, so a credential never
// reaches a VMM this jail did not start.
func (p *Provider) mergeMetadata(ctx context.Context, id, key, doc, what string) error {
	return p.withOwnJail(ctx, id, func(j jail) error {
		return p.mergeMetadataLocked(ctx, j, key, doc, what)
	})
}

// withOwnJail runs fn under id's lease lock, on its jail, found and proved this
// deployment's.
func (p *Provider) withOwnJail(ctx context.Context, id string, fn func(j jail) error) error {
	if _, ok := provider.LeaseOf(id); !ok {
		return fmt.Errorf("firecracker: %q is not an instance billet names", id)
	}

	unlock, err := p.lockLease(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	j, found, err := p.findJail(id)
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("firecracker: there is no microVM %s to give a credential", id)
	}

	owner, err := ownerOf(j)
	if err != nil {
		return fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}

	if owner != p.owner {
		return fmt.Errorf("firecracker: %s belongs to deployment %s, not this one", id, bounded(owner))
	}

	return fn(j)
}

// mergeMetadataLocked is mergeMetadata for a caller holding the lease's lock, with the
// jail found and proved this deployment's.
func (p *Provider) mergeMetadataLocked(ctx context.Context, j jail, key, doc, what string) error {
	id := j.id

	res, err := resourcesOf(j)
	if err != nil {
		return err
	}

	// AN UNRECORDED ACCOUNT IS NOT ROOT'S. A jail with no resource record reads as
	// uid 0, and a check that the socket's far end is uid 0 would pass for a process
	// of the host's own.
	if res.UID == 0 {
		return errors.New("firecracker: " + id + " has no recorded account, so whose VMM answers its " +
			"socket cannot be checked")
	}

	api := p.apiAs(j.socket(), res.UID)

	// NOTHING THE VMM ANSWERS IS QUOTED, from here on: one that holds a credential
	// already (the last one it was given) could echo it into an answer, and the client
	// carries an answer's text into its error.
	info, err := api.info(ctx)
	if err != nil {
		if errors.Is(err, errVMMPeer) {
			return fmt.Errorf("firecracker: %s did not say who it is: %w", id, errVMMPeer)
		}

		return fmt.Errorf("firecracker: %s did not say who it is (its answer is not quoted)", id)
	}

	if info.ID != j.id {
		return fmt.Errorf("firecracker: the vmm at %s does not call itself %s", j.socket(), j.id)
	}

	patch := map[string]any{"latest": map[string]any{"meta-data": map[string]any{"billet": map[string]any{
		key: doc,
	}}}}

	// WHAT THE VMM ANSWERED IS NOT QUOTED: the client carries a refusal's text, and a
	// VMM can echo the credential it was just sent. Only whose VMM answered is kept.
	if err := api.patch(ctx, "/mmds", patch); err != nil {
		if errors.Is(err, errVMMPeer) {
			return fmt.Errorf("firecracker: give %s its %s: %w", id, what, errVMMPeer)
		}

		// COULD NOT TELL, NOT "REFUSED": a timeout says nothing of whether the PATCH
		// landed, and the client's errors carry no type to tell a refusal from one.
		return fmt.Errorf("firecracker: whether %s took its %s could not be told (its answer is "+
			"not quoted, because it can carry what it was sent)", id, what)
	}

	return nil
}
