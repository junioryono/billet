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

		name, err := recoveryName(root, target)
		if err != nil {
			held.Reason = err.Error()

			return held.Bounded()
		}

		held.Dir = filepath.Join(root, name)

		journal, err := readJournalIn(root, name)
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

// recoveryName is the recovery directory a claim's link names, as its name in
// root: a direct child of root, as the updater writes it, or an error that
// says where it points instead, so no journal outside root is ever reported as
// this host's transaction.
func recoveryName(root, target string) (string, error) {
	dir := target
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}

	dir = filepath.Clean(dir)

	name := filepath.Base(dir)
	if filepath.Dir(dir) != filepath.Clean(root) || name == "." || name == ".." || name == string(filepath.Separator) {
		return "", fmt.Errorf("the claim points at %q, which is not a recovery directory in %s, so its "+
			"journal is not read", target, root)
	}

	return name, nil
}

// readJournalIn reads the journal of the recovery directory name in root,
// opened through root so that no link under it leads outside.
func readJournalIn(root, name string) (*Journal, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}

	defer func() { _ = r.Close() }()

	dir, err := r.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoJournal
	} else if err != nil {
		return nil, err
	}

	defer func() { _ = dir.Close() }()

	return ReadJournalAt(dir, nil)
}
