package hostupgrade

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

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

	// A ROOT THAT IS A LINK is one the host refuses to act under at all, so
	// nothing under it is read as the host's.
	if info, err := os.Lstat(root); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return upgradeclaim.Claim{
			State: upgradeclaim.StateUnreadable, Reason: fmt.Sprintf("the upgrade root %s is a link", root),
		}.Bounded()
	}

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
		if errors.Is(err, errRoleJournal) {
			// THE ROLE'S JOURNAL BEHIND THE TOP-LEVEL LINK is a shape neither
			// program writes (the role refuses a top-level link), so it is for a
			// person to read, never to resume.
			return upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindOther}
		}

		if err != nil {
			held.Reason = err.Error()

			return held.Bounded()
		}

		held.Step, held.Failure = string(journal.Step), journal.Failure
		held.RolloutID, held.FromVersion, held.ToVersion = journal.RolloutID, journal.FromVersion, journal.ToVersion
	case mode.IsDir():
		// A GUARD WITHOUT ITS RECORD never finished its publication, and the host
		// refuses it until it is recovered, where a published one is its
		// converge's to release.
		switch record, err := os.Lstat(filepath.Join(active, guardRecordName)); {
		case err == nil && !record.Mode().IsRegular():
			// A RECORD THAT IS NOT A FILE is one the host cannot read either.
			held.Kind = upgradeclaim.KindOther
		case err == nil:
			held.Kind = upgradeclaim.KindConvergeGuard

			// A GUARD HOLDING THE ROLE'S POINTER is an interrupted converge's
			// transaction, which the next converge takes over, and not its
			// converge's to release by ending.
			switch _, err := os.Lstat(filepath.Join(active, guardPointerName)); {
			case err == nil:
				held.Kind = upgradeclaim.KindGuardedTransaction
			case !errors.Is(err, fs.ErrNotExist):
				return upgradeclaim.Claim{
					State:  upgradeclaim.StateUnreadable,
					Reason: fmt.Sprintf("examine the guard's pointer: %v", err),
				}.Bounded()
			}
		case errors.Is(err, fs.ErrNotExist):
			held.Kind = upgradeclaim.KindUnpublishedGuard
		default:
			return upgradeclaim.Claim{
				State: upgradeclaim.StateUnreadable, Reason: fmt.Sprintf("examine the guard's record: %v", err),
			}.Bounded()
		}
	case mode.IsRegular():
		held.Kind = upgradeclaim.KindLegacyRole
	}

	return held.Bounded()
}

// The names a converge writes under the upgrade root, as internal/ops/host
// spells them: a guard's record and the role's pointer in a guard's directory,
// and the role's journal in a recovery directory.
const (
	guardRecordName  = "guard.json"
	guardPointerName = "recovery"
	roleJournalName  = "manifest.yml"
)

// errRoleJournal is a recovery directory holding the role's journal rather
// than this program's.
var errRoleJournal = errors.New("hostupgrade: the recovery directory holds the role's journal")

// recoveryName is the recovery directory a claim's link names, as its name in
// root, spelled as the updater writes it and the host reads it (recoveryChild
// in internal/ops/host): root, a separator and one name. Any other target is an
// error that says where it points, so no journal elsewhere is ever reported as
// this host's transaction.
func recoveryName(root, target string) (string, error) {
	name, ok := strings.CutPrefix(target, filepath.Clean(root)+string(filepath.Separator))
	if !ok || name == "" || name == "." || name == ".." || strings.Contains(name, string(filepath.Separator)) {
		return "", fmt.Errorf("the claim points at %q, which is not a recovery directory in %s, so its "+
			"journal is not read", target, root)
	}

	return name, nil
}

// readJournalIn reads the journal of the recovery directory name in root, both
// opened as directories and neither through a link, as the host opens them
// (openRecoveryUnder in internal/ops/host), so nothing outside root is read and
// a FIFO at the name is refused rather than waited on. A directory holding the
// role's journal instead answers errRoleJournal. The host's judgement of who
// owns them is not made: a report decides nothing on the host.
func readJournalIn(root, name string) (*Journal, error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}

	defer func() { _ = unix.Close(rootFD) }()

	fd, err := unix.Openat(rootFD, name, dirFlags, 0)

	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, ErrNoJournal
	case err != nil:
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(root, name), Err: err}
	}

	dir := os.NewFile(uintptr(fd), filepath.Join(root, name))

	defer func() { _ = dir.Close() }()

	journal, err := ReadJournalAt(dir, nil)
	if !errors.Is(err, ErrNoJournal) {
		return journal, err
	}

	// NO JOURNAL OF THIS PROGRAM'S: the role's, a positive absence of both, or
	// could-not-tell, which is never read as no transaction.
	var st unix.Stat_t

	switch statErr := unix.Fstatat(fd, roleJournalName, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case statErr == nil:
		return nil, errRoleJournal
	case errors.Is(statErr, unix.ENOENT):
		return nil, err
	default:
		return nil, &fs.PathError{Op: "examine", Path: filepath.Join(root, name, roleJournalName), Err: statErr}
	}
}
