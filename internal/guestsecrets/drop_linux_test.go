//go:build linux

package guestsecrets

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// A DROPPED STORE HOLDS NOTHING, AND ITS TOKEN WAS OVERWRITTEN BEFORE IT WAS REMOVED (#518):
// a golden build's, once its clone has read the token, so a capture holds none of it. A
// descriptor held open across the drop reads zeros, and Dropped says so only of a store
// that holds nothing at all.
func TestADroppedStoreHoldsNothingAndItsTokenWasOverwritten(t *testing.T) {
	t.Parallel()

	s, _ := testStore(t)

	if dropped, err := Dropped(s.Root); err != nil || !dropped {
		t.Fatalf("a store never made: Dropped = %t, %v, want dropped", dropped, err)
	}

	if a := s.HoldToken([]byte(tokenDocument)); a.Outcome != Held {
		t.Fatalf("HoldToken answered %+v", a)
	}

	if a := s.Apply(set(1, 1, file("~/.billet/secrets/k", "the-value"))); a.Outcome != Applied {
		t.Fatalf("Apply answered %+v", a)
	}

	// A FILE AT THE ROOT AND A LINK THERE, which a drop removes without following.
	if err := os.WriteFile(filepath.Join(s.Root, "loose"), []byte("loose-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(outside, filepath.Join(s.Root, "link")); err != nil {
		t.Fatal(err)
	}

	token, err := os.Open(TokenPath(s.Root))
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()

	value, err := os.Open(s.target(fileID(workspacesecret.RootHome, ".billet/secrets/k")))
	if err != nil {
		t.Fatal(err)
	}
	defer value.Close()

	loose, err := os.Open(filepath.Join(s.Root, "loose"))
	if err != nil {
		t.Fatal(err)
	}
	defer loose.Close()

	if dropped, err := Dropped(s.Root); err != nil || dropped {
		t.Fatalf("a store holding a token: Dropped = %t, %v, want not dropped", dropped, err)
	}

	if err := s.Drop(); err != nil {
		t.Fatalf("Drop: %v", err)
	}

	for name, f := range map[string]*os.File{"the token": token, "a value": value, "a loose file": loose} {
		raw, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}

		if len(raw) == 0 || !bytes.Equal(raw, make([]byte, len(raw))) {
			t.Errorf("%s reads %q through a descriptor held open across the drop, want zeros", name, raw)
		}
	}

	if body, err := os.ReadFile(outside); err != nil || string(body) != "outside" {
		t.Errorf("the file a link in the store named reads %q, %v: the drop followed the link", body, err)
	}

	if dropped, err := Dropped(s.Root); err != nil || !dropped {
		t.Errorf("a store dropped: Dropped = %t, %v, want dropped", dropped, err)
	}

	if err := s.Drop(); err != nil {
		t.Errorf("a store dropped again: %v", err)
	}
}
