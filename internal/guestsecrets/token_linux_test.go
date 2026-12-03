//go:build linux

package guestsecrets

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// A TOKEN'S DIRECTORY IS 0711 WHATEVER THE RECEIVER'S UMASK, so the workspace user passes
// through it to the token. Not parallel: the umask is the process's.
func TestATokensDirectoryIsPassableUnderAnyUmask(t *testing.T) {
	old := unix.Umask(0o077)
	defer unix.Umask(old)

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	dir, err := os.Lstat(filepath.Dir(TokenPath(s.Root)))
	if err != nil || dir.Mode().Perm() != 0o711 {
		t.Errorf("under umask 077 the token's directory is %v, %v; want 0711", dir.Mode(), err)
	}
}

// THE STORE'S ROOT IS MADE UNDER A LOCK OUTSIDE IT, in its parent, which two processes
// finding no ramfs at once both take before either mounts one.
func TestTheStoresRootIsMadeUnderALockOutsideIt(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("answered %+v", a)
	}

	lock := filepath.Join(filepath.Dir(s.Root), mountLockName(s.Root))
	if info, err := os.Lstat(lock); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the lock outside the root is %v, %v", info, err)
	}

	// HELD WHILE THE ROOT IS MADE: a store whose outer lock another holds waits for it.
	f, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	done := make(chan TokenAnswer, 1)

	go func() { done <- s.HoldToken([]byte(tokenDocument)) }()

	select {
	case a := <-done:
		t.Fatalf("a token was held, %+v, while another held the root's lock", a)
	case <-time.After(200 * time.Millisecond):
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	if a := <-done; a.Outcome != Held {
		t.Errorf("once the lock was let go the token answered %+v", a)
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
