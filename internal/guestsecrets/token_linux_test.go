//go:build linux

package guestsecrets

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A TOKEN IS HELD AS THE WORKSPACE USER'S, READ-ONLY, at its one path, in a directory the
// user may pass through and not list.
func TestATokenIsHeldAsTheWorkspaceUsersReadOnly(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a != (TokenAnswer{Outcome: Held}) {
		t.Fatalf("answered %+v", a)
	}

	info, err := os.Lstat(TokenPath(s.Root))
	if err != nil {
		t.Fatal(err)
	}

	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 {
		t.Errorf("the token is %v, want a regular file at 0400", info.Mode())
	}

	if raw, err := os.ReadFile(TokenPath(s.Root)); err != nil || string(raw) != tokenDocument {
		t.Errorf("the token read back as %d bytes, %v", len(raw), err)
	}

	dir, err := os.Lstat(filepath.Dir(TokenPath(s.Root)))
	if err != nil || dir.Mode().Perm() != 0o711 {
		t.Errorf("the token's directory is %v, %v; want 0711", dir.Mode(), err)
	}
}

// A TOKEN REPLACES THE ONE HELD WHOLE, and the old one is overwritten before it goes, so a
// descriptor held open on it reads zeros, never the old token.
func TestAReplacedTokenIsOverwrittenFirst(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	held, err := os.Open(TokenPath(s.Root))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	next := bytes.ReplaceAll([]byte(tokenDocument), []byte("NEVER-QUOTED"), []byte("THE-NEXT-ONE"))

	if a := s.HoldToken(next); a.Outcome != Held {
		t.Fatalf("the next token answered %+v", a)
	}

	if raw, err := os.ReadFile(TokenPath(s.Root)); err != nil || !bytes.Equal(raw, next) {
		t.Errorf("the token held reads %d bytes, %v; want the next one", len(raw), err)
	}

	raw, err := io.ReadAll(held)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(raw, make([]byte, len(tokenDocument))) {
		t.Error("the replaced token still reads through a descriptor held open")
	}

	for _, name := range []string{tokenNextName} {
		if _, err := os.Lstat(filepath.Join(s.Root, name)); !os.IsNotExist(err) {
			t.Errorf("%s was left beside the token held: %v", name, err)
		}
	}
}

// WHAT A TOKEN'S REPLACEMENT LEFT IS OVERWRITTEN AND GONE before another is held, and one
// a wipe cannot take refuses the token rather than answer it held.
func TestWhatATokensReplacementLeftIsGoneFirst(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	for _, name := range []string{tokenNextName} {
		left := filepath.Join(s.Root, name)
		if err := os.MkdirAll(left, 0o711); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(left, TokenFile), []byte("an earlier token"), 0o400); err != nil {
			t.Fatal(err)
		}
	}

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("a token over what a replacement left answered %+v", a)
	}

	for _, name := range []string{tokenNextName} {
		if _, err := os.Lstat(filepath.Join(s.Root, name)); !os.IsNotExist(err) {
			t.Errorf("%s was left beside the token held: %v", name, err)
		}
	}

	if err := os.Symlink(t.TempDir(), filepath.Join(s.Root, tokenNextName)); err != nil {
		t.Fatal(err)
	}

	if a := s.HoldToken([]byte(tokenDocument)); a != (TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}) {
		t.Errorf("a token while a wipe cannot finish answered %+v, want refused store", a)
	}
}

// WHAT A TOKEN'S WRITE LEFT NEVER STOPS A SET, NOR A SET'S A TOKEN: each sweeps only its
// own, so a token's leftover a wipe cannot take never keeps a set's withdrawal from
// removing what the guest held, and a set's never keeps its token from being renewed.
func TestASetAndATokenEachSweepOnlyTheirOwn(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.Apply(set(1, 1, env("A", "held-value"))); a.Outcome != Applied {
		t.Fatalf("a set answered %+v", a)
	}

	// A TOKEN'S LEFTOVER A WIPE CANNOT TAKE: a link where a token is written beside the one held.
	if err := os.Symlink(t.TempDir(), filepath.Join(s.Root, tokenNextName)); err != nil {
		t.Fatal(err)
	}

	if a := s.Apply(set(1, 2)); a.Outcome != Applied {
		t.Fatalf("a withdrawal beside a token's leftover answered %+v, want applied", a)
	}

	if got, err := ReadEnvironment(s.Root); err != nil || len(got) != 0 {
		t.Errorf("after the withdrawal the environment reads %q, %v; want nothing", got, err)
	}

	if err := os.Remove(filepath.Join(s.Root, tokenNextName)); err != nil {
		t.Fatal(err)
	}

	// A SET'S LEFTOVER A WIPE CANNOT TAKE.
	if err := os.Symlink(t.TempDir(), filepath.Join(s.Root, nextName)); err != nil {
		t.Fatal(err)
	}

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Errorf("a token beside a set's leftover answered %+v, want held", a)
	}
}

// A TOKEN'S AND A SET'S DIRECTORIES ARE 0711 WHATEVER THE RECEIVER'S UMASK, so the
// workspace user passes through them to the token and the values. Not parallel: the umask
// is the process's.
func TestATokensDirectoryIsPassableUnderAnyUmask(t *testing.T) {
	old := unix.Umask(0o077)
	defer unix.Umask(old)

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	if a := s.Apply(set(1, 1, file("~/.billet/secrets/k", "key"))); a.Outcome != Applied {
		t.Fatalf("a set answered %+v", a)
	}

	for _, dir := range []string{filepath.Dir(TokenPath(s.Root)), filepath.Join(s.Root, setName),
		filepath.Join(s.Root, setName, filesName)} {
		info, err := os.Lstat(dir)
		if err != nil || info.Mode().Perm() != 0o711 {
			t.Errorf("under umask 077 %s is %v, %v; want 0711", filepath.Base(dir), info.Mode(), err)
		}
	}
}

// A VALUE'S FILE IS 0400 WHATEVER THE RECEIVER'S UMASK, its owner's read included, which a
// umask may take: the receiver is root, which reads its own records whatever their mode,
// so the store whole is not run under such a umask here, where the test is not root. Not
// parallel: the umask is the process's.
func TestAValuesFileIsReadableByItsOwnerUnderAnyUmask(t *testing.T) {
	s, _ := testStore(t)

	dir := t.TempDir()

	old := unix.Umask(0o477)
	err := s.writeValue(filepath.Join(dir, "v"), []byte("a value"))
	unix.Umask(old)

	if err != nil {
		t.Fatalf("writeValue under umask 477: %v", err)
	}

	info, err := os.Lstat(filepath.Join(dir, "v"))
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Errorf("under umask 477 a value's file is %v, %v; want 0400", info.Mode(), err)
	}
}

// THE STORE'S ROOT IS MADE UNDER A LOCK OUTSIDE IT, in its parent, which two processes
// finding no ramfs at once both take before either mounts one: held, as the root is made,
// against another descriptor's try. Not parallel: rootMade is the package's.
func TestTheStoresRootIsMadeUnderALockOutsideIt(t *testing.T) {
	s, _ := testStore(t)
	lock := filepath.Join(filepath.Dir(s.Root), mountLockName(s.Root))

	var tried, held int

	rootMaking = func(root string) {
		if root != s.Root {
			return
		}

		tried++

		f, err := os.OpenFile(lock, os.O_RDWR, 0)
		if err != nil {
			t.Errorf("open the lock outside the root as the root is made: %v", err)

			return
		}
		defer f.Close()

		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)

		switch {
		case errors.Is(err, unix.EWOULDBLOCK):
			held++
		case err == nil:
			if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
				t.Errorf("let go of the lock it took: %v", err)
			}
		default:
			t.Errorf("try the lock outside the root: %v", err)
		}
	}
	t.Cleanup(func() { rootMaking = nil })

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	if a := s.Apply(set(1, 1, env("A", "1"))); a.Outcome != Applied {
		t.Fatalf("a set answered %+v", a)
	}

	if tried != 2 || held != 2 {
		t.Errorf("the lock outside the root was held as it was made %d times of %d, want every time of 2", held, tried)
	}
}

// A SET'S SWAP LEAVES THE TOKEN WHERE IT IS: the two are replaced apart, and an empty set,
// which withdraws every secret, withdraws no token.
func TestASetLeavesTheTokenHeld(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	for _, next := range []Set{set(1, 1, env("A", "1")), set(1, 2)} {
		if a := s.Apply(next); a.Outcome != Applied {
			t.Fatalf("a set answered %+v", a)
		}

		if raw, err := os.ReadFile(TokenPath(s.Root)); err != nil || string(raw) != tokenDocument {
			t.Errorf("after a set the token reads %d bytes, %v", len(raw), err)
		}
	}
}
