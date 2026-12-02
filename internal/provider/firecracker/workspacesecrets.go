package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// A running workspace's secrets reach its guest here; this fails the build if it stops.
var _ provider.WorkspaceSecretsHolder = (*Provider)(nil)

// secretsPushBound bounds a push's whole exchange, which holds the lease's lock: a set
// is a few MiB written to the guest's memory.
const secretsPushBound = 20 * time.Second

// secretsListenerWait is how long a push asks again of a guest whose receiver is not
// listening. Its hold started the receiver and saw it listen before it answered its
// proof, so a receiver missing after the release is one that ended, and the push is
// could-not-tell well before the lease's lock has been held long.
const secretsListenerWait = 5 * time.Second

// errSecretsUnanswered is a push whose receiver did not answer, or refused: whether the
// guest holds the set cannot be told, so a launch leaves its fork running, unmarked and
// held at its checkout, and is asked again (attachCheckout).
var errSecretsUnanswered = errors.New("the guest's receiver did not take the workspace's secrets")

// DeliverWorkspaceSecrets hands a running workspace's guest its whole set of secrets,
// under the lease's lock, as its launch's delivery stage does (pushSecretsLocked).
func (p *Provider) DeliverWorkspaceSecrets(ctx context.Context, id, workspace string, set guestsecrets.Set) (
	provider.SecretsOutcome, error,
) {
	var out provider.SecretsOutcome

	err := p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		out, err = p.pushSecretsLocked(ctx, j, res, workspace, set)

		return err
	})

	return out, err
}

// pushSecretsLocked pushes set to the receiver in j's guest, whose resources res were
// read under the lease's lock the caller holds, only when j is the named workspace's
// fork, proved unique and released (#938): the record is the host's own, never the
// command's word. A guest whose proof says it runs no receiver is given nothing: a set
// that is not empty is answered NotReceived, and an empty one removes nothing from a
// guest that never held any.
//
// THE RECEIVER'S ANSWER IS ITS GUEST'S WORD: applied is done, superseded is done and
// names the newer set the guest holds, and a refusal, or anything else, a guest that
// does not answer among it, is errSecretsUnanswered, could-not-tell.
func (p *Provider) pushSecretsLocked(ctx context.Context, j jail, res resources, workspace string,
	set guestsecrets.Set,
) (provider.SecretsOutcome, error) {
	if err := set.Check(); err != nil {
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %w", err)
	}

	switch {
	case res.Workspace == nil || res.Browser != "":
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s is not a workspace's microVM, and only a "+
			"workspace is given secrets", j.id)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s is not recorded as workspace %s's microVM, so "+
			"it is given none of its secrets", j.id, bounded(workspace))
	case !res.Unique.proved() || !res.Released:
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s was never recorded proved unique and "+
			"released, so it is given no secrets", j.id)
	case !res.Unique.receivesSecrets():
		return provider.SecretsOutcome{NotReceived: len(set.Entries) > 0}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, secretsPushBound)
	defer cancel()

	stream, err := p.dialReceiver(ctx, j, res)
	if err != nil {
		return provider.SecretsOutcome{}, fmt.Errorf("%w: %w", errSecretsUnanswered, err)
	}
	defer stream.Close()

	answer, err := guestsecrets.Push(ctx, stream, set)
	if err != nil {
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: hand %s its secrets: %w: %w", j.id,
			errSecretsUnanswered, err)
	}

	switch answer.Outcome {
	case guestsecrets.Applied:
		if answer.Unplaced > 0 {
			p.log.Info("a workspace's guest holds its secrets, some files with something else at their path",
				"instance", j.id, "unplaced", answer.Unplaced)
		}

		return provider.SecretsOutcome{}, nil
	case guestsecrets.Superseded:
		held := answer.Held

		return provider.SecretsOutcome{Held: &held}, nil
	case guestsecrets.Refused:
		// A SET THE GUEST'S OWN RULES REFUSE is a golden whose billet is older than the
		// controller's rules, and asking again changes nothing: it is cleared of the set it
		// held before, under the refused set's own number, which the guest has not held, and
		// only then answered as one that cannot receive it, which names the golden to
		// rebuild. A clear that is not answered is could-not-tell.
		if answer.Reason == guestsecrets.ReasonRules && len(set.Entries) > 0 {
			return p.clearRefusedLocked(ctx, j, res, set)
		}

		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s's receiver refused its secrets (%s): %w", j.id,
			answer.Reason, errSecretsUnanswered)
	default:
		// THE REASON IS ONE OF A CLOSED SET, the guest's word, never anything it wrote.
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s's receiver refused its secrets (%s): %w", j.id,
			answer.Reason, errSecretsUnanswered)
	}
}

// clearRefusedLocked pushes the empty set under set's identity to a guest whose rules
// refused set, so nothing it held before stays readable.
func (p *Provider) clearRefusedLocked(ctx context.Context, j jail, res resources, set guestsecrets.Set) (
	provider.SecretsOutcome, error,
) {
	stream, err := p.dialReceiver(ctx, j, res)
	if err != nil {
		return provider.SecretsOutcome{}, fmt.Errorf("%w: clear a guest whose rules refused its set: %w",
			errSecretsUnanswered, err)
	}
	defer stream.Close()

	answer, err := guestsecrets.Push(ctx, stream, guestsecrets.Set{Epoch: set.Epoch, Sequence: set.Sequence})
	if err != nil || answer.Outcome != guestsecrets.Applied {
		return provider.SecretsOutcome{}, fmt.Errorf("firecracker: %s refused its set by its rules, and its clear "+
			"was not taken: %w", j.id, errors.Join(err, errSecretsUnanswered))
	}

	return provider.SecretsOutcome{NotReceived: true}, nil
}

// dialReceiver reaches the secrets' receiver in j's guest, asking again for a short
// while of a guest with nothing listening yet.
func (p *Provider) dialReceiver(ctx context.Context, j jail, res resources) (io.ReadWriteCloser, error) {
	if p.secretsDialer != nil {
		return p.secretsDialer(ctx, j.id)
	}

	deadline := time.Now().Add(secretsListenerWait)

	for {
		stream, err := p.dialJail(ctx, j, res, guestsecrets.Port)
		if err == nil {
			return stream, nil
		}

		if !errors.Is(err, provider.ErrNoGuestListener) || time.Now().After(deadline) {
			return nil, fmt.Errorf("firecracker: reach %s's secrets receiver: %w", j.id, err)
		}

		pause := time.NewTimer(250 * time.Millisecond)

		select {
		case <-ctx.Done():
			pause.Stop()

			return nil, fmt.Errorf("firecracker: reach %s's secrets receiver: %w", j.id, ctx.Err())
		case <-pause.C:
		}
	}
}
