package workspacectl

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// RunProof is a scheduled run's owner and repository as its schedule recorded them, by name
// and by GitHub's ids (#1321), and the golden it names, empty for the newest.
type RunProof struct {
	Owner, Organisation, Repository       string
	OwnerID, OrganisationID, RepositoryID int64
	GoldenID                              string
}

// ErrRefusedByGitHub is a scheduled run's owner GitHub said may not write to its repository
// now: a definite refusal, never could-not-tell.
var ErrRefusedByGitHub = errors.New("workspacectl: GitHub refused the owner's write access to the repository")

// ErrOwnerChanged is a scheduled run whose owner or repository, named as its schedule named
// them, is no longer the one its ids record: a login or a repository renamed and its name
// given to another is not the schedule's.
var ErrOwnerChanged = errors.New("workspacectl: the schedule's owner or repository is not the one its ids record")

// ProveRun proves a scheduled run's owner may still write to its repository, by GitHub's ids,
// as a create does, before anything is recorded, and chooses its golden and network among the
// proved repository's alone: what alloc.StartRun creates its workspace from. A refusal is
// ErrRefusedByGitHub, ErrOwnerChanged or ErrNoGolden; anything else is could-not-tell,
// ErrNotProved wrapping what GitHub or the ledger said.
func (c *Requests) ProveRun(ctx context.Context, p RunProof) (alloc.ScheduledStart, error) {
	proved, err := c.ProveNewOwner(ctx, p.Owner, p.Organisation, p.Repository)

	switch {
	case err != nil:
		return alloc.ScheduledStart{}, err
	case proved.User != p.OwnerID || proved.Organisation != p.OrganisationID || proved.Repository != p.RepositoryID:
		return alloc.ScheduledStart{}, ErrOwnerChanged
	}

	choose := func() (workspace.Golden, error) {
		if p.GoldenID == "" {
			return c.newestGolden(ctx, p.Repository, proved.Repository)
		}

		return c.ownGolden(ctx, p.GoldenID, p.Repository, proved.Repository)
	}

	g, err := choose()
	if err != nil {
		return alloc.ScheduledStart{}, err
	}

	network, err := c.resolveNetwork(nil, g)
	if err != nil {
		return alloc.ScheduledStart{}, err
	}

	return alloc.ScheduledStart{Owner: proved, GoldenID: g.ID, Network: network, MaxPerOwner: c.cfg.MaxPerOwner,
		MinWire: nodeapi.VersionAgentPrompt}, nil
}

// ProveNewOwner proves, as a create does, that owner may write to repository, by GitHub's
// ids, which it answers: what a schedule is recorded with (#1321). GitHub's refusal is
// ErrRefusedByGitHub; a controller that can prove nothing is ErrNotConfigured or
// ErrNoWriteProof; anything else is could-not-tell, ErrNotProved wrapping what GitHub said.
func (c *Requests) ProveNewOwner(ctx context.Context, owner, organisation, repository string) (alloc.ProvedOwner,
	error,
) {
	if c.cfg == nil {
		return alloc.ProvedOwner{}, ErrNotConfigured
	}

	if c.access == nil {
		return alloc.ProvedOwner{}, ErrNoWriteProof
	}

	proved, err := c.access.ProveNewOwner(ctx, owner, organisation, repository)

	switch {
	case errors.Is(err, github.ErrNoWriteAccess), errors.Is(err, github.ErrNotCovered),
		errors.Is(err, github.ErrOutsideTarget):
		return alloc.ProvedOwner{}, fmt.Errorf("%w: %w", ErrRefusedByGitHub, err)
	case err != nil:
		return alloc.ProvedOwner{}, fmt.Errorf("%w: %w", ErrNotProved, err)
	}

	return proved, nil
}
