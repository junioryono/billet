package firecracker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// A WORKSPACE'S HOME REACHES ITS GUEST HERE (#513, ADR-017): its owner's credential home,
// whose document carries the key that mounts it, pushed to the guest's root receiver over
// the jail's vsock, never its metadata, only once the fork is recorded proved unique and
// released, and before the guest is told its checkout. The receiver mounts it and answers
// whether it did, so a workspace whose home is configured never starts without it.

// homeMetadataKey is the guest's metadata key that says a home comes, its kind: written by
// the restore, which names no credential, so the guest's agent knows to wait for its
// home's mount before it starts the agent, and to start none without it.
const homeMetadataKey = "home"

// errHomeUnanswered is a push whose receiver did not answer, or did not mount the home:
// whether the guest has it cannot be told, so a launch leaves its fork running, unmarked
// and held at its checkout, and is asked again, as errSecretsUnanswered does.
var errHomeUnanswered = errors.New("the guest's receiver did not mount the workspace's home")

// errHomeUnsupported is a fork whose proof says its receiver mounts no home: its golden
// was captured from a guest image that predates homes, and asking again changes nothing,
// so the fork is ended and the golden must be built again.
var errHomeUnsupported = errors.New("its golden's guest mounts no home; build the golden again from a guest " +
	"image of this billet or later")

// pushHomeLocked hands home to the receiver in j's guest, whose resources res were read
// under the lease's lock the caller holds, only when j is the named workspace's fork,
// proved unique and released (#938): the record is the host's own, never the command's
// word. A guest whose proof says its receiver mounts none is errHomeUnsupported, before
// anything is pushed.
//
// THE RECEIVER'S ANSWER IS ITS GUEST'S WORD: mounted is done, and anything else, a guest
// that does not answer among it, is errHomeUnanswered, could-not-tell.
func (p *Provider) pushHomeLocked(ctx context.Context, j jail, res resources, workspace string,
	home agentauth.GuestHome,
) error {
	document, err := home.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}
	defer clear(document)

	switch {
	case res.Workspace == nil || res.Browser != "":
		return fmt.Errorf("firecracker: %s is not a workspace's microVM, and only a workspace is given a home", j.id)
	case workspace == "" || res.Workspace.WorkspaceID != workspace:
		return fmt.Errorf("firecracker: %s is not recorded as workspace %s's microVM, so it is given no home", j.id,
			bounded(workspace))
	case !res.Unique.proved() || !res.Released:
		return fmt.Errorf("firecracker: %s was never recorded proved unique and released, so it is given no home",
			j.id)
	case !res.Unique.receivesHome():
		return fmt.Errorf("firecracker: %s: %w", j.id, errHomeUnsupported)
	}

	ctx, cancel := context.WithTimeout(ctx, secretsPushBound)
	defer cancel()

	stream, err := p.dialReceiver(ctx, j, res)
	if err != nil {
		return fmt.Errorf("%w: %w", errHomeUnanswered, err)
	}
	defer stream.Close()

	answer, err := guestsecrets.PushHome(ctx, stream, document)
	if err != nil {
		return fmt.Errorf("firecracker: hand %s its home: %w: %w", j.id, errHomeUnanswered, err)
	}

	// THE REASON IS ONE OF A CLOSED SET, the guest's word, never anything it wrote. A home
	// the guest's own rules refuse, or one it says it mounts none of, is its golden's billet
	// older than this one's, and asking again changes nothing; a mount that failed may
	// succeed when asked again.
	switch {
	case answer.Outcome == guestsecrets.Mounted:
		return nil
	case answer.Reason == guestsecrets.HomeReasonRules || answer.Reason == guestsecrets.HomeReasonUnsupported:
		return fmt.Errorf("firecracker: %s's receiver refused its home (%s): %w", j.id, answer.Reason,
			errHomeUnsupported)
	default:
		return fmt.Errorf("firecracker: %s's receiver did not mount its home (%s): %w", j.id, answer.Reason,
			errHomeUnanswered)
	}
}

// mountedHomeOf is home's identity as a jail records it mounted: its kind and where it is,
// never its key.
func mountedHomeOf(home agentauth.GuestHome) string {
	if home.Ceph == nil {
		return home.Kind
	}

	return strings.Join([]string{home.Kind, home.Ceph.FSID, home.Ceph.FS, home.Ceph.Path, home.Ceph.Entity}, " ")
}
