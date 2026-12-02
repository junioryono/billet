package agentguest

import (
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/agentauth"
)

// HomeOwner is who an agent's directories in a home are given to: the guest's agent
// account, by its ids.
type HomeOwner struct {
	UID, GID int
}

// MountHome mounts the owner's home at target and makes the agents' directories in it,
// for the guest's receiver (#513): dispatched on the home's kind, so a backend adds its
// own mount and nothing else changes.
//
// A HOME ALREADY MOUNTED THERE IS ONE THE RECEIVER MOUNTED BEFORE: a launch asked again
// pushes its home again, and the guest is one workspace's, of one owner. Its
// directories are made again either way, which is idempotent.
func MountHome(home agentauth.GuestHome, target string, owner HomeOwner) error {
	if err := home.Validate(); err != nil {
		return err
	}

	if owner.UID <= 0 || owner.GID <= 0 {
		return fmt.Errorf("agentguest: a home's directories are given to an account that is not root's, not %d:%d",
			owner.UID, owner.GID)
	}

	switch home.Kind {
	case agentauth.HomeKindCephFS:
		// THE HOME'S ROOT IS THE AGENT ACCOUNT'S, as its subvolume was made 0700, so the
		// account reaches its directories in it.
		if err := Mount(*home.Ceph, target, owner.UID, owner.GID); err != nil && !errors.Is(err, ErrMounted) {
			return err
		}

		// A CEPHFS HOME KEEPS THE OWNERSHIP ITS CLIENT GIVES, so each directory is the
		// agent account's.
		return makeAgentDirs(target, owner, true)
	default:
		return errors.New("agentguest: a home of a kind this guest does not mount")
	}
}
