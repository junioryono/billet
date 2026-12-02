package hostupgrade

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/junioryono/billet/internal/upgradeclaim"
)

// ReadClaim is what claims the upgrade root at root, for a node to report (#1256):
// a transaction's link with what its journal records, the kind of anything else,
// and unreadable with its reason for whatever could not be examined. It acts on
// nothing, and the release inspection's judgement of the root's trust is not
// asked: a report a forger could change refuses no more than a retry the host
// would refuse itself.
func ReadClaim(root string) upgradeclaim.Claim {
	active := filepath.Join(root, upgradeclaim.ActivePointer)

	info, err := os.Lstat(active)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return upgradeclaim.Claim{State: upgradeclaim.StateNone}
	case err != nil:
		return upgradeclaim.Claim{
			State: upgradeclaim.StateUnreadable, Reason: fmt.Sprintf("examine %s: %v", active, err),
		}.Bounded()
	}

	held := upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindOther}

	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		held.Kind = upgradeclaim.KindHostUpgrade

		target, err := os.Readlink(active)
		if err != nil {
			held.Reason = fmt.Sprintf("read %s: %v", active, err)

			return held.Bounded()
		}

		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}

		held.Dir = target

		journal, err := ReadJournal(target)
		if err != nil {
			held.Reason = err.Error()

			return held.Bounded()
		}

		held.Step, held.Failure = string(journal.Step), journal.Failure
		held.RolloutID, held.FromVersion, held.ToVersion = journal.RolloutID, journal.FromVersion, journal.ToVersion
	case mode.IsDir():
		held.Kind = upgradeclaim.KindConvergeGuard
	case mode.IsRegular():
		held.Kind = upgradeclaim.KindLegacyRole
	}

	return held.Bounded()
}
