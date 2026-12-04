package firecracker

import (
	"errors"

	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// errTaskUnsupported is a fork asked a scheduled run's prompt whose proof says its guest
// takes none (#1321): its golden was captured from a guest image that predates scheduled
// runs, would start its agent asked nothing, and asking again changes nothing, so the fork
// is ended before it is released and the golden must be built again.
var errTaskUnsupported = errors.New("its golden's guest asks its agent no scheduled prompt; build the golden " +
	"again from a guest image of this billet or later")

// refuseUntakenTask refuses a restore whose spec asks its agent a prompt when its fork's
// proof, u, says the guest would not ask it.
func refuseUntakenTask(spec provider.Spec, u *uniqueRecord) error {
	if spec.Workspace == nil || spec.Workspace.AgentPrompt == "" {
		return nil
	}

	if u == nil || !guesthold.TakesAgentTask(u.Barrier) {
		return errTaskUnsupported
	}

	return nil
}
