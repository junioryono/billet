//go:build linux

package guestsecrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// testStore is a store in a directory of the test's own, its values the test's own
// account's, and a checkout and a home beside it.
func testStore(t *testing.T) (*Store, string) {
	t.Helper()

	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	checkout := filepath.Join(dir, "work", "o", "r")

	for _, d := range []string{home, checkout} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return &Store{Root: filepath.Join(dir, "secrets"), UID: os.Getuid(), GID: os.Getgid(), Home: home,
		Log: slog.New(slog.DiscardHandler)}, checkout
}

func set(epoch, sequence int64, entries ...workspacesecret.Delivered) Set {
	return Set{Epoch: epoch, Sequence: sequence, Entries: entries}
}

func env(name, value string) workspacesecret.Delivered {
	return workspacesecret.Delivered{Target: workspacesecret.TargetEnv, Name: name,
		Value: workspacesecret.NewValue([]byte(value))}
}

func file(path, value string) workspacesecret.Delivered {
	return workspacesecret.Delivered{Target: workspacesecret.TargetFile, Name: path,
		Value: workspacesecret.NewValue([]byte(value))}
}

// A SET IS HELD WHOLE: its environment as NUL-separated records and each file a value of
// the workspace user's alone, read-only, beside a record of its identity.
func TestASetIsHeldWholeReadOnly(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.Apply(set(1, 1, env("A", "one"), env("B", "two=2"), file("~/.billet/secrets/k", "key"))); a.Outcome != Applied {
		t.Fatalf("answered %+v", a)
	}

	got, err := ReadEnvironment(s.Root)
	if err != nil || strings.Join(got, "|") != "A=one|B=two=2" {
		t.Errorf("the environment read back as %q, %v", got, err)
	}

	id := fileID(workspacesecret.RootHome, ".billet/secrets/k")
	path := filepath.Join(s.Root, setName, filesName, id)

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o400 {
		t.Errorf("a value is %v, want 0400", info.Mode().Perm())
	}

	if raw, err := os.ReadFile(path); err != nil || string(raw) != "key" {
		t.Errorf("a value read back as %q", raw)
	}

	if held, has, err := s.identity(); err != nil || !has || !held.Same(set(1, 1)) {
		t.Errorf("the store holds %+v, %v, %v; want 1.1", held, has, err)
	}
}

// AN OLDER SET IS KEPT OUT, its answer the identity held; the same set asked again is
// applied again, unchanged; a newer one replaces the set whole, and what the old one held
// is gone.
func TestOnlyANewerSetReplacesTheOneHeld(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(2, 5, env("OLD", "old"), file("~/.billet/secrets/gone", "x")))

	if a := s.Apply(set(2, 4, env("NEW", "new"))); a.Outcome != Superseded || !a.Held.Same(set(2, 5)) {
		t.Errorf("an older set answered %+v, want superseded by 2.5", a)
	}

	if a := s.Apply(set(1, 99, env("NEW", "new"))); a.Outcome != Superseded {
		t.Errorf("a set of an older epoch answered %+v, want superseded", a)
	}

	if a := s.Apply(set(2, 5, env("OLD", "old"), file("~/.billet/secrets/gone", "x"))); a.Outcome != Applied {
		t.Errorf("the same set asked again answered %+v, want applied", a)
	}

	if a := s.Apply(set(3, 1, env("NEW", "new"))); a.Outcome != Applied {
		t.Fatalf("a newer set answered %+v", a)
	}

	if got, err := ReadEnvironment(s.Root); err != nil || strings.Join(got, "|") != "NEW=new" {
		t.Errorf("the environment is %q after the newer set, want NEW alone", got)
	}

	old := filepath.Join(s.Root, setName, filesName, fileID(workspacesecret.RootHome, ".billet/secrets/gone"))
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Errorf("a file the newer set does not hold is still held: %v", err)
	}

	for _, leftover := range []string{nextName, oldName} {
		if _, err := os.Lstat(filepath.Join(s.Root, leftover)); !os.IsNotExist(err) {
			t.Errorf("%s is left in the store: %v", leftover, err)
		}
	}
}

// AN EMPTY SET REMOVES EVERYTHING: the environment empty, every file gone, every link
// billet placed removed.
func TestAnEmptySetRemovesEverything(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(1, 1, env("A", "1"), file("~/.billet/secrets/a", "x")))

	link := filepath.Join(s.Home, ".billet", "secrets", "a")
	if _, err := os.Readlink(link); err != nil {
		t.Fatalf("no link was placed: %v", err)
	}

	if a := s.Apply(set(1, 2)); a.Outcome != Applied {
		t.Fatalf("the empty set answered %+v", a)
	}

	if got, err := ReadEnvironment(s.Root); err != nil || len(got) != 0 {
		t.Errorf("the environment holds %q after the empty set", got)
	}

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("the link is still there after the empty set: %v", err)
	}
}

// A FILE IS A LINK TO ITS VALUE, never the value; it stands only where nothing else does,
// and what else stands there is counted and left alone.
func TestAFileIsALinkPlacedOnlyWhereNothingElseStands(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	mine := filepath.Join(s.Home, ".billet", "secrets", "mine")
	if err := os.MkdirAll(filepath.Dir(mine), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(mine, []byte("the owner's own"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := s.Apply(set(1, 1, file("~/.billet/secrets/mine", "billet's"), file("~/.billet/secrets/deep/er/one", "v")))
	if a.Outcome != Applied || a.Unplaced != 1 {
		t.Fatalf("answered %+v, want applied with one unplaced", a)
	}

	if raw, err := os.ReadFile(mine); err != nil || string(raw) != "the owner's own" {
		t.Errorf("the owner's file was replaced: %q", raw)
	}

	deep := filepath.Join(s.Home, ".billet", "secrets", "deep", "er", "one")

	target, err := os.Readlink(deep)
	if err != nil {
		t.Fatalf("no link at a path whose parents were missing: %v", err)
	}

	if target != s.target(fileID(workspacesecret.RootHome, ".billet/secrets/deep/er/one")) {
		t.Errorf("the link names %s", target)
	}

	if raw, err := os.ReadFile(deep); err != nil || string(raw) != "v" {
		t.Errorf("the link reads %q, want the value", raw)
	}
}

// A LINK IS NEVER PLACED THROUGH A LINK, one that leaves its root or one that stays in
// it: the checkout's `x` made a link to its .git/hooks would otherwise turn a declared
// x/pre-commit into a hook git runs.
func TestALinkIsNeverPlacedThroughALink(t *testing.T) {
	t.Parallel()

	// Each case is where the link's target is and what the link says: an absolute path
	// out of the root, and a relative one beside it, which RESOLVE_BENEATH alone
	// would follow.
	for name, link := range map[string]func(s *Store) (string, string){
		"out of the root": func(*Store) (string, string) { dir := t.TempDir(); return dir, dir },
		"within the root": func(s *Store) (string, string) { return filepath.Join(s.Home, ".billet", "hooks"), "hooks" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s, _ := testStore(t)
			elsewhere, says := link(s)

			for _, d := range []string{elsewhere, filepath.Join(s.Home, ".billet")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if err := os.Symlink(says, filepath.Join(s.Home, ".billet", "secrets")); err != nil {
				t.Fatal(err)
			}

			if a := s.Apply(set(1, 1, file("~/.billet/secrets/x", "v"))); a.Outcome != Applied || a.Unplaced != 1 {
				t.Errorf("answered %+v, want applied with the file unplaced", a)
			}

			if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
				t.Errorf("something was placed through the link: %v", entries)
			}
		})
	}
}

// A SECRET NO LONGER HELD LOSES ITS LINK, and only billet's own: a link the owner made
// at the same path is left.
func TestOnlyBilletsOwnLinkIsRemoved(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(1, 1, file("~/.billet/secrets/a", "1"), file("~/.billet/secrets/b", "2")))

	b := filepath.Join(s.Home, ".billet", "secrets", "b")
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("/etc/hostname", b); err != nil {
		t.Fatal(err)
	}

	_ = s.Apply(set(1, 2))

	if _, err := os.Lstat(filepath.Join(s.Home, ".billet", "secrets", "a")); !os.IsNotExist(err) {
		t.Errorf("billet's link was left: %v", err)
	}

	if target, err := os.Readlink(b); err != nil || target != "/etc/hostname" {
		t.Errorf("the owner's link was touched: %q, %v", target, err)
	}
}

// THE CHECKOUT'S LINKS WAIT FOR ITS REPOSITORY: none in a checkout with no .git, and
// placed, and listed in its exclude file, once one is there and Place is asked.
func TestTheCheckoutsLinksWaitForItsRepository(t *testing.T) {
	t.Parallel()

	s, checkout := testStore(t)
	_ = s.Apply(set(1, 1, file("api/.env", "A=1"), file("a b/*x?", "y")))

	if n, err := s.Place(checkout); err != nil || n != 0 {
		t.Fatalf("placing in a checkout with no repository: %d unplaced, %v", n, err)
	}

	if _, err := os.Lstat(filepath.Join(checkout, "api")); !os.IsNotExist(err) {
		t.Fatalf("something was placed in a checkout with no repository: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if n, err := s.Place(checkout); err != nil || n != 0 {
		t.Fatalf("placing in a repository: %d unplaced, %v", n, err)
	}

	if raw, err := os.ReadFile(filepath.Join(checkout, "api", ".env")); err != nil || string(raw) != "A=1" {
		t.Errorf("the checkout's link reads %q, %v", raw, err)
	}

	exclude, err := os.ReadFile(filepath.Join(checkout, ".git", "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}

	want := excludeBegin + "/api/.env\n/a\\ b/\\*x\\?\n" + excludeEnd
	if string(exclude) != want {
		t.Errorf("the exclude file is\n%s\nwant\n%s", exclude, want)
	}

	// THE BLOCK GOES WITH THE LAST LINK, and the owner's own lines stay.
	if err := os.WriteFile(filepath.Join(checkout, ".git", "info", "exclude"), []byte("mine\n"+string(exclude)),
		0o644); err != nil {
		t.Fatal(err)
	}

	_ = s.Apply(set(1, 2))

	if raw, err := os.ReadFile(filepath.Join(checkout, ".git", "info", "exclude")); err != nil || string(raw) != "mine\n" {
		t.Errorf("the exclude file is %q after the last link went, want the owner's line alone", raw)
	}
}

// AN EXCLUDE FILE WITH A SECOND NAME IS NEVER WRITTEN: a hard link the owner made to
// another file would have the receiver write that file.
func TestAnExcludeFileWithASecondNameIsNeverWritten(t *testing.T) {
	t.Parallel()

	s, checkout := testStore(t)
	other := filepath.Join(t.TempDir(), "other")

	if err := os.WriteFile(other, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(checkout, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(other, filepath.Join(checkout, ".git", "info", "exclude")); err != nil {
		t.Skipf("no hard link across the test's directories here: %v", err)
	}

	_ = s.Apply(set(1, 1, file("api/.env", "A=1")))

	if _, err := s.Place(checkout); err != nil {
		t.Fatal(err)
	}

	if raw, err := os.ReadFile(other); err != nil || string(raw) != "untouched\n" {
		t.Errorf("a file the exclude file was a second name of was written: %q", raw)
	}
}

// A SET REMOVED IS OVERWRITTEN FIRST: a reader that held a value open sees zeros once
// the set is gone, since the guest's kernel zeroes no freed page.
func TestARemovedSetIsOverwrittenFirst(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(1, 1, file("~/.billet/secrets/k", "the-value")))

	held, err := os.Open(filepath.Join(s.Root, setName, filesName, fileID(workspacesecret.RootHome,
		".billet/secrets/k")))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	if a := s.Apply(set(1, 2)); a.Outcome != Applied {
		t.Fatalf("the empty set answered %+v", a)
	}

	raw, err := io.ReadAll(held)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(raw, make([]byte, len("the-value"))) {
		t.Errorf("a removed value still reads %q through a descriptor held open", raw)
	}
}

// THE ENVIRONMENT A SESSION IS GIVEN IS ONLY NAMES THE RULES ALLOW, whatever the file
// holds, and a file past its bound is refused.
func TestTheEnvironmentReadIsHeldToTheRules(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, setName), 0o700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(root, setName, envName)
	if err := os.WriteFile(path, []byte("OK=1\x00PATH=/evil\x00LD_PRELOAD=x\x00no-equals\x00B=2\x00"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := ReadEnvironment(root)
	if err != nil || strings.Join(got, "|") != "OK=1|B=2" {
		t.Errorf("read %q, %v; want OK and B alone", got, err)
	}

	if err := os.WriteFile(path, bytes.Repeat([]byte("A"), workspacesecret.MaxEnvironment+1), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadEnvironment(root); err == nil {
		t.Error("an environment past its bound was read")
	}
}

// THE STORE'S PLACEMENT IS ITS OWN: a store whose root is not a directory is refused
// before anything is written.
func TestAStoreWhoseRootIsNoDirectoryIsRefused(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	if err := os.Symlink(t.TempDir(), s.Root); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 1, env("A", "1"))); a.Outcome != Refused || a.Reason != ReasonStore {
		t.Errorf("a store whose root is a link answered %+v, want refused store", a)
	}

	var st unix.Stat_t
	if err := unix.Lstat(s.Root, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFLNK {
		t.Errorf("the link at the store's root changed: %v", err)
	}
}

// THE LARGEST SET THE RULES ALLOW IS HELD AND ITS MANIFEST READ BACK: names of the
// characters JSON writes longest fit the records the store reads its own back to.
func TestTheLargestSetIsHeldWhole(t *testing.T) {
	t.Parallel()

	s, checkout := testStore(t)

	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Place(checkout); err != nil {
		t.Fatal(err)
	}

	set := largest()
	if a := s.Apply(set); a.Outcome != Applied || a.Unplaced != 0 {
		t.Fatalf("the largest set answered %+v", a)
	}

	var m manifest

	raw, err := readSmall(filepath.Join(s.Root, setName, manifestName), maxRecord)
	if err != nil || json.Unmarshal(raw, &m) != nil || len(m.Files) != len(set.Entries) {
		t.Errorf("the manifest read back %d of %d files, %v", len(m.Files), len(set.Entries), err)
	}
}

// WHAT THE STORE MAKES IS THE WORKSPACE USER'S, given through descriptors: every value,
// every link, and every directory made for one. Only root can give a file away, so this
// runs as root alone, measured on the shared host.
func TestWhatTheStoreMakesIsTheWorkspaceUsers(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("only root gives a file to another account")
	}

	s, checkout := testStore(t)
	s.UID, s.GID = 65534, 65534

	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Place(checkout); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 1, file("~/.billet/secrets/deep/k", "v"), file("api/.env", "A=1"), env("A", "1"))); a.Outcome != Applied || a.Unplaced != 0 {
		t.Fatalf("answered %+v", a)
	}

	for _, p := range []string{
		filepath.Join(s.Home, ".billet"), filepath.Join(s.Home, ".billet", "secrets"),
		filepath.Join(s.Home, ".billet", "secrets", "deep"), filepath.Join(s.Home, ".billet", "secrets", "deep", "k"),
		filepath.Join(checkout, "api"), filepath.Join(checkout, "api", ".env"), filepath.Join(checkout, ".git", "info"),
		filepath.Join(checkout, ".git", "info", "exclude"), filepath.Join(s.Root, setName, envName),
		filepath.Join(s.Root, setName, filesName, fileID(workspacesecret.RootCheckout, "api/.env")),
	} {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Errorf("%s: %v", p, err)

			continue
		}

		if st.Uid != 65534 || st.Gid != 65534 {
			t.Errorf("%s is %d:%d, want the workspace user's", p, st.Uid, st.Gid)
		}
	}
}

// A WIPE NEVER FOLLOWS A LINK AT ITS ROOT: what a link named stays as it was.
func TestAWipeNeverFollowsALinkAtItsRoot(t *testing.T) {
	t.Parallel()

	target := t.TempDir()
	kept := filepath.Join(target, "kept")

	if err := os.WriteFile(kept, []byte("not billet's"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "next")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := wipe(link); err == nil {
		t.Error("a wipe of a link was answered")
	}

	if raw, err := os.ReadFile(kept); err != nil || string(raw) != "not billet's" {
		t.Errorf("a file a link named was overwritten: %q, %v", raw, err)
	}
}

// WHAT AN EARLIER WIPE LEFT IS OVERWRITTEN BEFORE ANY ANSWER, the same set asked again
// included, and while any of it remains every set is refused: a guest is never answered
// as holding one set while an earlier one's values stand beside it.
func TestWhatAWipeLeftIsGoneBeforeAnyAnswer(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(1, 1, env("A", "1")))

	for _, name := range []string{nextName, oldName, asideName + "1"} {
		left := filepath.Join(s.Root, name)
		if err := os.MkdirAll(filepath.Join(left, filesName), 0o711); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(left, filesName, "v"), []byte("an earlier value"), 0o400); err != nil {
			t.Fatal(err)
		}
	}

	if a := s.Apply(set(1, 1, env("A", "1"))); a.Outcome != Applied {
		t.Fatalf("the same set asked again over what a wipe left answered %+v", a)
	}

	for _, name := range []string{nextName, oldName, asideName + "1"} {
		if _, err := os.Lstat(filepath.Join(s.Root, name)); !os.IsNotExist(err) {
			t.Errorf("%s was left beside the set held: %v", name, err)
		}
	}

	// WHAT A WIPE CANNOT TAKE: a link where a set is written beside the one held.
	if err := os.Symlink(t.TempDir(), filepath.Join(s.Root, nextName)); err != nil {
		t.Fatal(err)
	}

	for _, again := range []Set{set(1, 1, env("A", "1")), set(1, 2, env("A", "2")), set(1, 3)} {
		if a := s.Apply(again); a.Outcome != Refused || a.Reason != ReasonStore {
			t.Errorf("a set while a wipe cannot finish answered %+v, want refused store", a)
		}
	}

	if err := os.Remove(filepath.Join(s.Root, nextName)); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 2, env("A", "2"))); a.Outcome != Applied {
		t.Errorf("a set once nothing is left answered %+v", a)
	}
}

// A SET A WIPE CANNOT FINISH IS ROOT'S ALONE FIRST, so nothing in it is opened by its
// path again. Run as a user other than root, which a directory it may not read stops.
func TestASetAWipeCannotFinishIsClosedFirst(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory of any mode, so nothing here stops its wipe")
	}

	dir := filepath.Join(t.TempDir(), "set")
	if err := os.MkdirAll(filepath.Join(dir, "stuck"), 0o711); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(dir, "stuck"), 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(filepath.Join(dir, "stuck"), 0o700); err != nil {
			t.Errorf("open the directory again for its removal: %v", err)
		}
	})

	if err := wipe(dir); err == nil {
		t.Fatal("a wipe through a directory it may not read finished")
	}

	info, err := os.Lstat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("a set whose wipe could not finish is %v, %v; want root's alone", info.Mode(), err)
	}
}

// A CHECKOUT PATH WHOSE LINK AN EDITOR REPLACED STAYS EXCLUDED: what stands there is most
// often the value saved over the link in plaintext, which `git add -A` must not take.
func TestAReplacedCheckoutLinkStaysExcluded(t *testing.T) {
	t.Parallel()

	s, checkout := testStore(t)
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Place(checkout); err != nil {
		t.Fatal(err)
	}

	_ = s.Apply(set(1, 1, file("api/.env", "A=1")))

	// THE EDITOR SAVES OVER THE LINK.
	path := filepath.Join(checkout, "api", ".env")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("A=1"), 0o600); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 2, file("api/.env", "A=2"))); a.Outcome != Applied || a.Unplaced != 1 {
		t.Fatalf("answered %+v, want the replaced path unplaced", a)
	}

	exclude, err := os.ReadFile(filepath.Join(checkout, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(exclude), "/api/.env\n") {
		t.Errorf("the replaced path is not excluded: %q, %v", exclude, err)
	}
}

// THE SAME IDENTITY WITH OTHER CONTENTS IS REFUSED AS A CONFLICT, never answered as held:
// a controller numbering from a ledger restored behind the guest asks again with the
// next number.
func TestTheSameIdentityWithOtherContentsIsAConflict(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(4, 7, env("A", "1")))

	if a := s.Apply(set(4, 7, env("A", "2"))); a.Outcome != Refused || a.Reason != ReasonConflict {
		t.Errorf("other values under the identity held answered %+v, want a conflict", a)
	}

	if got, err := ReadEnvironment(s.Root); err != nil || strings.Join(got, "|") != "A=1" {
		t.Errorf("a conflict changed what is held: %q, %v", got, err)
	}

	if a := s.Apply(set(4, 7, env("A", "1"))); a.Outcome != Applied {
		t.Errorf("the same set asked again answered %+v, want applied", a)
	}
}

// A LINK REMOVED LEAVES NOTHING BESIDE IT: it is moved aside to be judged, and the name
// it was moved to is gone once it is.
func TestALinkRemovedLeavesNothingBesideIt(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(1, 1, file("~/.billet/secrets/a", "1")))
	_ = s.Apply(set(1, 2))

	entries, err := os.ReadDir(filepath.Join(s.Home, ".billet", "secrets"))
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Errorf("removing a link left %v", entries)
	}
}

// A WIPE'S WORK IS BOUNDED: a value its owner grew far past any bound, sparse, is
// overwritten to the bound and cut there, never zeroed whole.
func TestAWipesWorkIsBounded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	big := filepath.Join(dir, "big")

	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}

	if err := errors.Join(f.Truncate(1<<40), f.Close()); err != nil {
		t.Skipf("no sparse file of a terabyte here: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := overwrite(root, "big"); err != nil {
		t.Fatalf("overwrite: %v", err)
	}

	info, err := os.Stat(big)
	if err != nil || info.Size() != int64(maxWiped) {
		t.Errorf("a grown value was left %d bytes long, %v; want it cut at %d", info.Size(), err, maxWiped)
	}
}

// THE EMPTY SET IS TAKEN WHATEVER ITS NUMBER: a controller numbering from a ledger
// restored behind the guest can always withdraw what it holds, and its sets after that
// are taken in order.
func TestTheEmptySetIsTakenWhateverItsNumber(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)
	_ = s.Apply(set(9, 9, env("A", "1"), file("~/.billet/secrets/k", "v")))

	for _, empty := range []Set{set(9, 9), set(2, 1)} {
		if a := s.Apply(empty); a.Outcome != Applied {
			t.Errorf("the empty set %d.%d answered %+v, want applied", empty.Epoch, empty.Sequence, a)
		}

		if got, err := ReadEnvironment(s.Root); err != nil || len(got) != 0 {
			t.Errorf("the environment after the empty set is %q, %v", got, err)
		}
	}

	if a := s.Apply(set(2, 2, env("B", "2"))); a.Outcome != Applied {
		t.Errorf("the next set after a withdrawal from a restored ledger answered %+v", a)
	}

	if a := s.Apply(set(2, 1, env("C", "3"))); a.Outcome != Superseded {
		t.Errorf("an older set with values answered %+v, want superseded", a)
	}
}

// A WITHDRAWN CHECKOUT PATH STAYS EXCLUDED WHILE SOMETHING NOT BILLET'S STANDS THERE: the
// value an editor saved over its link outlives the secret, and `git add -A` must not take
// it; once the owner removes it, the line goes.
func TestAWithdrawnPathAnEditorReplacedStaysExcluded(t *testing.T) {
	t.Parallel()

	s, checkout := testStore(t)
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Place(checkout); err != nil {
		t.Fatal(err)
	}

	_ = s.Apply(set(1, 1, file("api/.env", "A=1"), file("web/.env", "B=1")))

	saved := filepath.Join(checkout, "api", ".env")
	if err := os.Remove(saved); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(saved, []byte("A=1"), 0o600); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 2)); a.Outcome != Applied {
		t.Fatalf("the withdrawal answered %+v", a)
	}

	exclude := filepath.Join(checkout, ".git", "info", "exclude")

	raw, err := os.ReadFile(exclude)
	if err != nil || !strings.Contains(string(raw), "/api/.env\n") || strings.Contains(string(raw), "/web/.env") {
		t.Errorf("after the withdrawal the exclude file is %q, %v; want the saved file alone kept", raw, err)
	}

	if err := os.Remove(saved); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 3)); a.Outcome != Applied {
		t.Fatalf("the next set answered %+v", a)
	}

	if raw, err := os.ReadFile(exclude); err != nil || strings.Contains(string(raw), "api/.env") {
		t.Errorf("once the saved file is gone the exclude file is %q, %v; want its line gone", raw, err)
	}
}

// A BLOCK'S LINES ARE READ BACK AS THE PATHS THEY WERE WRITTEN FROM, escapes and all, and
// a line no checkout path could have written is dropped.
func TestABlocksLinesReadBackAsTheirPaths(t *testing.T) {
	t.Parallel()

	rels := []string{"api/.env", "a b/[x]*?.txt", "n#!/k"}
	text := withBlock("node_modules/\n", rels)

	if got := blockRels(text); !slices.Equal(got, rels) {
		t.Errorf("the block read back as %q, want %q", got, rels)
	}

	forged := strings.Replace(text, "/api/.env\n", "/../escape\n/.git/config\n", 1)
	if got := blockRels(forged); slices.Contains(got, "../escape") || slices.Contains(got, ".git/config") {
		t.Errorf("a forged block read back as %q", got)
	}
}
