package host

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/retirement"
	"github.com/junioryono/billet/internal/sealing"
)

// A RETIREMENT CARRIES THE RETIRING HOST'S SEALING KEYS WITH ITS IDENTITY DIRECTORY
// (#1024): the archive it moves the directory to holds each key file byte for byte, still
// the key the ledger fingerprinted, so a key that host alone held is kept rather than lost
// with the host, and what it sealed still opens from the archive.
func TestRetirementArchivesTheSealingKeysWithTheIdentityDirectory(t *testing.T) {
	f := newRequestFixture(t)
	f.retainANode(t)
	f.reserve(t)

	keyID, v := sealedSecret(t, backupFixture{configPath: f.cfg, stateDir: f.stateDir, deployment: f.identity},
		"retired-value")

	// WHAT THE LEDGER RECORDED, read before the retirement closes this host's authority:
	// the key's fingerprint and the owner's wrapped data key.
	cfg, err := config.Load(f.cfg)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil {
		closeDB()
		t.Fatalf("SealingKeys: %v", err)
	}

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), v.Owner)
	closeDB()

	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	var recorded string

	for i := range keys {
		if keys[i].ID == keyID {
			recorded = keys[i].Fingerprint
		}
	}

	if recorded == "" {
		t.Fatalf("the ledger names no key %s", keyID)
	}

	keyPath := filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))

	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read the retiring host's key file: %v", err)
	}

	j := f.plantJournal(t, retirement.PhaseIntent, retirement.VariantRetainedNode)

	j, r := retireStop(t.Context(), j)
	if r != nil {
		t.Fatalf("healthy stop: %+v", r)
	}

	j, r = retireArchive(t.Context(), j)
	if r != nil || j.Phase != retirement.PhaseArchived {
		t.Fatalf("healthy archive: phase %s, %+v", j.Phase, r)
	}

	if _, err := os.Stat(keyPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the key file is still at the identity directory's name after the archive: %v", err)
	}

	archived := filepath.Join(sealing.Dir(j.Archive), sealing.FileName(keyID))

	after, err := os.ReadFile(archived)
	if err != nil {
		t.Fatalf("the archive holds no key file for %s: %v", keyID, err)
	}

	if !bytes.Equal(before, after) {
		t.Fatalf("the archived key file differs from the one the host held")
	}

	// THE ARCHIVE IS STILL THE KEY THE LEDGER RECORDED, and it opens what the host sealed.
	k, err := sealing.Read(sealing.Dir(j.Archive), f.identity, keyID)
	if err != nil {
		t.Fatalf("read the archived key: %v", err)
	}

	if got := sealing.Fingerprint(f.identity, keyID, k); got != recorded {
		t.Fatalf("the archived key's fingerprint is %s, the ledger recorded %s", got, recorded)
	}

	ring := sealing.NewRing(j.Archive, f.identity, func(id string) (string, error) {
		if id != keyID {
			return "", errors.New("the ledger names no such key")
		}

		return recorded, nil
	})

	opened, err := ring.OpenValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped, sealedPlace(v.Owner, dk.ID), v.Sealed)
	if err != nil || string(opened.Reveal()) != "retired-value" {
		t.Errorf("the archived identity directory opened %q, %v", opened.Reveal(), err)
	}
}
