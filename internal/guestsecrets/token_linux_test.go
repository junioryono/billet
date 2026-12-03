//go:build linux

package guestsecrets

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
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

	for _, name := range []string{tokenNextName, tokenOldName} {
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

	for _, name := range []string{tokenNextName, tokenOldName} {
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

	for _, name := range []string{tokenNextName, tokenOldName} {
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
