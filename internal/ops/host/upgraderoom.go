package host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// upgradeRoomMargin is what a transaction writes under the upgrade root besides
// the ledger's snapshot: the candidate's archive and binary, the preserved
// binary, units and configuration, and the journal. A release's archive is
// about 17 MiB and its binary about 47 MiB (v0.34.0, linux/arm64), so this holds
// several times what one transaction stages.
const upgradeRoomMargin = 512 << 20

// freeBytes answers how many bytes an unprivileged writer may still use on the
// filesystem holding path; a variable so a test can stand a short disk in.
var freeBytes = func(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}

	// IN FLOATING POINT, as the node's own readings are: the two fields differ in
	// type between Linux and darwin, and a product of free blocks and block size
	// is far inside a float64's exact range for any disk.
	return int64(float64(st.Bavail) * float64(st.Bsize)), nil
}

// refuseShortOfRoom is the upgrade's preflight of the disk it is about to fill:
// a refusal before the claim, answered to the node as any other preflight
// refusal is, so the rollout backs off and asks again while nothing on the host
// has changed.
//
// THE SNAPSHOT IS WHAT FILLED IT. On 2026-11-08 a controller's 15 GiB root held
// seven local backups and three committed recovery directories, and the v0.34.0
// upgrade stopped both services, hid the binary and fenced the ledger before its
// snapshot ran out of room at 671 MiB of 988 MiB; the rollback could not write its
// own journal, so the host was cordoned with the control plane down (#802). The
// snapshot is written into the recovery directory under upgradeRoot, so that
// filesystem must hold the ledger's whole size, as it stands, and the margin.
//
// A READING THAT FAILS REFUSES: could not tell is not room.
func refuseShortOfRoom(cfg *config.Config) error {
	need := int64(upgradeRoomMargin)

	ledger, err := sqliteLedgerBytes(cfg)
	if err != nil {
		return fmt.Errorf("the upgrade is refused before anything stops: could not tell how large the "+
			"ledger is, so not whether %s can hold its snapshot: %w", upgradeRoot, err)
	}

	need += ledger

	free, err := freeBytes(upgradeRoot)
	if err != nil {
		return fmt.Errorf("the upgrade is refused before anything stops: could not read how much room "+
			"%s has: %w", upgradeRoot, err)
	}

	if free < need {
		return fmt.Errorf("the upgrade is refused before anything stops: %s has %s free, and the transaction "+
			"needs %s there (the ledger's snapshot, %s, and %s for the binaries and the journal); free room "+
			"on that filesystem, for example local backups the bucket holds, and the rollout asks again",
			upgradeRoot, mib(free), mib(need), mib(ledger), mib(upgradeRoomMargin))
	}

	return nil
}

// sqliteLedgerBytes is how large the SQLite ledger the snapshot copies is: the
// database and its write-ahead log. A host with no server, or one whose ledger
// is PostgreSQL, snapshots nothing here.
func sqliteLedgerBytes(cfg *config.Config) (int64, error) {
	if cfg.Server == nil || ledgerKindFor(cfg) != "" {
		return 0, nil
	}

	db := filepath.Join(cfg.Server.IdentityDir, "billet.db")

	info, err := os.Stat(db)
	if err != nil {
		return 0, err
	}

	size := info.Size()

	wal, err := os.Stat(db + "-wal")
	switch {
	case err == nil:
		size += wal.Size()
	case !errors.Is(err, os.ErrNotExist):
		return 0, err
	}

	return size, nil
}

// mib renders a byte count for an operator.
func mib(n int64) string {
	return fmt.Sprintf("%d MiB", n>>20)
}

// ledgerRoomFactor is how many ledgers' worth of free room the ledger's filesystem
// should keep: an upgrade's snapshot and a backup's copy each take about one.
const ledgerRoomFactor = 2

// reportLedgerRoom says how much room the SQLite ledger's filesystem has left, and
// warns while it is under twice the ledger's size. ADVISORY: it reports, and
// decides nothing; the upgrade's own preflight (refuseShortOfRoom) is what refuses.
//
// THE WARNING COMES BEFORE THE NIGHT IT IS NEEDED. On 2026-11-08 a controller's
// backups and recovery directories left it 0.7 GiB beside a 943 MiB ledger, and
// the next upgrade's snapshot ran out of room with the control plane stopped
// (#802). A line in `billet check` is how an operator sees that coming.
func reportLedgerRoom(env cli.Env, cfg *config.Config) {
	ledger, err := sqliteLedgerBytes(cfg)
	if err != nil {
		fmt.Fprintf(env.Stdout, "room     UNCHECKED: could not tell how large the ledger is: %v\n", err)

		return
	}

	if ledger == 0 {
		return
	}

	dir := cfg.Server.IdentityDir

	free, err := freeBytes(dir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "room     UNCHECKED: could not read how much room %s has: %v\n", dir, err)

		return
	}

	if free < ledgerRoomFactor*ledger {
		fmt.Fprintf(env.Stdout, "room     WARNING: %s has %s free beside a %s ledger, under twice its size; "+
			"the next upgrade's snapshot and backup each need about the ledger's size there, so free room on "+
			"that filesystem (local backups the bucket holds, old recovery directories) before then\n",
			dir, mib(free), mib(ledger))

		return
	}

	fmt.Fprintf(env.Stdout, "room     %s free beside a %s ledger\n", mib(free), mib(ledger))
}

// reportUpgradeRoom says how much room the upgrade root's filesystem has, against
// what the next upgrade's preflight will ask of it, and warns while it holds under
// that plus another ledger. ADVISORY, as reportLedgerRoom is; refuseShortOfRoom is
// what refuses.
//
// NOT THE LEDGER'S FILESYSTEM. The snapshot that filled a controller's root on
// 2026-11-08 is written under upgradeRoot, and on a deployment whose ledger has a
// volume of its own that is a different filesystem from identity_dir, the one
// reportLedgerRoom reads: on 2026-11-29 a controller's ledger volume had room to
// spare while its 15 GiB root, holding seven local backups and three recovery
// directories, was 78% full, and nothing in `billet check` said so.
//
// EVERY HOST, because the preflight asks the margin of every host: a node, or a
// controller whose ledger is PostgreSQL, snapshots no ledger and is still refused
// under upgradeRoomMargin.
//
// AN UPGRADE ROOT NOT YET MADE is read on the nearest directory above it, the
// filesystem a first transaction would create it on.
func reportUpgradeRoom(env cli.Env, cfg *config.Config) {
	ledger, err := sqliteLedgerBytes(cfg)
	// NO LEDGER FILE IS SAID AS THAT, neither UNCHECKED, which reads as a fault on
	// a server that has never started, nor an ordinary estimate, which would hide a
	// ledger that went missing (a removed path, an unmounted volume). Any other
	// failure to read it stays UNCHECKED, and the preflight that refuses keeps its
	// own answer.
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(env.Stdout, "upgrades no ledger at %s yet, so nothing to size an upgrade by: a server "+
			"that has never started has none, and one that has run has lost it\n",
			filepath.Join(cfg.Server.IdentityDir, "billet.db"))

		return
	}

	if err != nil {
		fmt.Fprintf(env.Stdout, "upgrades UNCHECKED: could not tell how large the ledger is, so not what the "+
			"next upgrade needs under %s: %v\n", upgradeRoot, err)

		return
	}

	where := upgradeRoot

	free, err := freeBytes(where)
	for errors.Is(err, os.ErrNotExist) && filepath.Dir(where) != where {
		where = filepath.Dir(where)
		free, err = freeBytes(where)
	}

	if err != nil {
		fmt.Fprintf(env.Stdout, "upgrades UNCHECKED: could not read how much room %s has: %v\n", upgradeRoot, err)

		return
	}

	need := ledger + upgradeRoomMargin

	switch {
	case free < need:
		fmt.Fprintf(env.Stdout, "upgrades WARNING: %s has %s free and the next upgrade needs %s there (the "+
			"ledger's snapshot and %s for the binaries and the journal), so it will be refused before "+
			"anything stops until room is freed on that filesystem (local backups the bucket holds, old "+
			"recovery directories)\n", upgradeRoot, mib(free), mib(need), mib(upgradeRoomMargin))
	case free < need+ledger:
		fmt.Fprintf(env.Stdout, "upgrades WARNING: %s has %s free, under what the next upgrade needs there "+
			"(%s) and another ledger's worth beside it, so one more backup or recovery directory on that "+
			"filesystem refuses the upgrade\n", upgradeRoot, mib(free), mib(need))
	default:
		fmt.Fprintf(env.Stdout, "upgrades %s free under %s, where the next upgrade needs %s\n",
			mib(free), upgradeRoot, mib(need))
	}
}
