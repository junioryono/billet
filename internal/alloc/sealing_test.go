package alloc

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/sealing"
)

// sealingDeployment is the deployment the tests' key files name: a key file names a
// 32-digit identity.
const sealingDeployment = "0123456789abcdef0123456789abcdef"

const (
	secretsDomain  = string(sealing.DomainWorkspaceSecrets)
	contextsDomain = string(sealing.DomainBrowserContexts)
)

// keyed is a ring with one key installed and registered as the ledger's current one,
// as `billet sealing key init` makes the first, holding every key file to the
// fingerprint this ledger recorded, as the control plane's ring does.
func keyed(t *testing.T, a *Allocator) (sealing.Ring, string, string) {
	t.Helper()

	identity := t.TempDir()
	ring := ledgerRing(t, a, identity)
	id, fp := installKey(t, identity)

	if err := a.RegisterSealingKey(t.Context(), id, fp, "operator test"); err != nil {
		t.Fatalf("RegisterSealingKey: %v", err)
	}

	return ring, identity, id
}

// ledgerRing is a ring over identity whose fingerprints are a's registry's.
func ledgerRing(t *testing.T, a *Allocator, identity string) sealing.Ring {
	t.Helper()

	return sealing.NewRing(identity, sealingDeployment, func(id string) (string, error) {
		keys, err := a.SealingKeys(t.Context())
		if err != nil {
			return "", err
		}

		for i := range keys {
			if keys[i].ID == id {
				return keys[i].Fingerprint, nil
			}
		}

		return "", errors.New("the ledger names no such key")
	})
}

// installKey writes a new key's file under identity and answers its id and
// fingerprint.
func installKey(t *testing.T, identity string) (string, string) {
	t.Helper()

	id, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	if err := sealing.Install(durablefile.Installer{}, sealing.Dir(identity), sealingDeployment, id, k); err != nil {
		t.Fatalf("Install: %v", err)
	}

	return id, sealing.Fingerprint(sealingDeployment, id, k)
}

// rotate makes a new key current through ring, as `key rotate` does.
func rotate(t *testing.T, a *Allocator, ring sealing.Ring, identity, by string) (string, int) {
	t.Helper()

	id, fp := installKey(t, identity)
	ring.Expect(id, fp)

	from, err := a.CurrentSealingKey(t.Context())
	if err != nil {
		t.Fatalf("CurrentSealingKey: %v", err)
	}

	read, rewrapped := rewrapAll(t, a, ring, id)

	n, err := a.RotateSealingKey(t.Context(), from, id, fp, by, read, rewrapped)
	if err != nil {
		t.Fatalf("RotateSealingKey: %v", err)
	}

	return id, n
}

// rewrapAll reads every data key and re-wraps it under toID through ring, outside the
// ledger, as a rotation prepares what RotateSealingKey records.
func rewrapAll(t *testing.T, a *Allocator, ring sealing.Ring, toID string) ([]DataKey, map[string]string) {
	t.Helper()

	read, err := a.SealingDataKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingDataKeys: %v", err)
	}

	rewrapped := make(map[string]string, len(read))

	for _, dk := range read {
		to, err := ring.RewrapDataKey(t.Context(), placeOf(dk), dk.Wrapped, toID)
		if err != nil {
			t.Fatalf("re-wrap %s: %v", dk.ID, err)
		}

		rewrapped[dk.ID] = to
	}

	return read, rewrapped
}

// prepared is a data key for the owner wrapped under the current key through ring,
// outside the ledger, not yet recorded.
func prepared(t *testing.T, a *Allocator, ring sealing.Ring, domain, owner string) (DataKey, error) {
	t.Helper()

	keyID, err := a.CurrentSealingKey(t.Context())
	if err != nil {
		return DataKey{}, err
	}

	id, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	p := DataKey{ID: id, Domain: domain, Owner: owner, KeyID: keyID}
	p.Wrapped, err = ring.WrapNewDataKey(t.Context(), placeOf(p))

	return p, err
}

// dataKeyFor is the owner's data key, prepared and recorded as internal/app's
// DataKeyFor does it, which this package's tests cannot import.
func dataKeyFor(t *testing.T, a *Allocator, ring sealing.Ring, domain, owner string) (DataKey, error) {
	t.Helper()

	if dk, err := a.ExistingDataKey(t.Context(), domain, owner); !errors.Is(err, ErrNoDataKey) {
		return dk, err
	}

	p, err := prepared(t, a, ring, domain, owner)
	if err != nil {
		return DataKey{}, err
	}

	return a.RecordDataKey(t.Context(), p)
}

// sealFor seals value under owner's data key, made if it has none, as a caller does,
// and answers what opens it again.
func sealFor(t *testing.T, a *Allocator, ring sealing.Ring, domain, owner, value string) func() (string, error) {
	t.Helper()

	dk, err := dataKeyFor(t, a, ring, domain, owner)
	if err != nil {
		t.Fatalf("dataKeyFor %s %s: %v", domain, owner, err)
	}

	place := sealing.ValuePlace{Domain: sealing.Domain(domain), Owner: owner, DataKeyID: dk.ID,
		Fields: []sealing.Field{{Name: "name", Value: "v"}}}

	sealed, err := ring.SealValue(t.Context(), placeOf(dk), dk.Wrapped, place, sealing.NewValue([]byte(value)))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	return func() (string, error) {
		now, err := a.ExistingDataKey(t.Context(), domain, owner)
		if err != nil {
			return "", err
		}

		place.DataKeyID = now.ID

		v, err := ring.OpenValue(t.Context(), placeOf(now), now.Wrapped, place, sealed)

		return string(v.Reveal()), err
	}
}

func placeOf(dk DataKey) sealing.DataKeyPlace {
	return sealing.DataKeyPlace{Domain: sealing.Domain(dk.Domain), Owner: dk.Owner, DataKeyID: dk.ID, KeyID: dk.KeyID}
}

// NOTHING IS SEALED UNTIL A KEY IS REGISTERED, and the registry holds one current key:
// a second registration is refused, never a second current key.
func TestNoDataKeyIsMadeBeforeAKeyAndOnlyOneKeyIsCurrent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	identity := t.TempDir()
	ring := ledgerRing(t, a, identity)

	if _, err := dataKeyFor(t, a, ring, secretsDomain, "repository:7777"); !errors.Is(err,
		ErrNoSealingKey) {
		t.Fatalf("a data key with no key registered: %v, want ErrNoSealingKey", err)
	}

	if _, err := a.CurrentSealingKey(t.Context()); !errors.Is(err, ErrNoSealingKey) {
		t.Errorf("CurrentSealingKey with none: %v, want ErrNoSealingKey", err)
	}

	first, firstFP := installKey(t, identity)
	second, secondFP := installKey(t, identity)

	if err := a.RegisterSealingKey(t.Context(), first, "not-a-fingerprint", "test"); !errors.Is(err,
		ErrSealingKeyRefused) {
		t.Errorf("a key registered without its fingerprint: %v, want ErrSealingKeyRefused", err)
	}

	if err := a.RegisterSealingKey(t.Context(), first, firstFP, "test"); err != nil {
		t.Fatalf("the first registration: %v", err)
	}

	if err := a.RegisterSealingKey(t.Context(), second, secondFP, "test"); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("a second current key: %v, want ErrSealingKeyRefused", err)
	}

	// THE CURRENT KEY IS NEVER RETIRED, even one that wraps nothing yet.
	if err := a.RetireSealingKey(t.Context(), first, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), "is current") {
		t.Errorf("retiring the current key that wraps nothing: %v, want the current-key refusal", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].ID != first || keys[0].Provider != SealingLocal ||
		keys[0].Ref != first {
		t.Errorf("the registry holds %+v, %v; want %s alone, local, by its own id", keys, err, first)
	}

	if got, err := sealFor(t, a, ring, secretsDomain, "repository:7777", "v")(); err != nil || got != "v" {
		t.Errorf("the value sealed under the first key opened as %q, %v", got, err)
	}
}

// ONE DATA KEY AN OWNER, made once: asked again, the same key is answered; another
// owner, or the same name in another domain, has its own.
func TestAnOwnerHasOneDataKeyWithinItsDomain(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	first, err := dataKeyFor(t, a, ring, secretsDomain, "repository:7777")
	if err != nil {
		t.Fatalf("DataKeyFor: %v", err)
	}

	again, err := dataKeyFor(t, a, ring, secretsDomain, "repository:7777")
	if err != nil || again != first {
		t.Errorf("asked again: %+v, %v; want %+v", again, err, first)
	}

	other, err := dataKeyFor(t, a, ring, contextsDomain, "repository:7777")
	if err != nil || other.ID == first.ID {
		t.Errorf("the same owner in another domain: %+v, %v; want a data key of its own", other, err)
	}

	// A DOMAIN BILLET DOES NOT SEAL FOR IS REFUSED, and nothing is recorded for it.
	if _, err := dataKeyFor(t, a, ring, "made-up", "x"); !errors.Is(err,
		sealing.ErrBadPlace) {
		t.Errorf("a made-up domain: %v, want ErrBadPlace", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), "made-up", "x"); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("a refused domain left a data key: %v", err)
	}

	// AN OWNER WITH NONE IS NO OWNER WITH ONE: reading never makes a key.
	if _, err := a.ExistingDataKey(t.Context(), secretsDomain, "repository:8888"); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("reading an owner's data key it has none of: %v, want ErrNoDataKey", err)
	}
}

// A WRAPPED DATA KEY MOVED TO ANOTHER OWNER'S ROW DOES NOT OPEN: the wrapping binds
// its domain, owner and id.
func TestAWrappedDataKeyMovedToAnotherOwnerDoesNotOpen(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	sealFor(t, a, ring, secretsDomain, "repository:1", "one")
	open := sealFor(t, a, ring, secretsDomain, "repository:2", "two")

	if got, err := open(); err != nil || got != "two" {
		t.Fatalf("before the move: %q, %v", got, err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_data_keys SET wrapped =
			(SELECT wrapped FROM sealing_data_keys WHERE owner = 'repository:1') WHERE owner = 'repository:2'`)

		return err
	}); err != nil {
		t.Fatalf("move the wrapped key: %v", err)
	}

	if _, err := open(); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("a wrapped data key moved to another owner's row: %v, want ErrWrongKey", err)
	}
}

// A ROTATION KEEPS EVERYTHING OPENABLE AND RETIREMENT NEEDS PROOF: every data key is
// re-wrapped under the new key in one transaction, and the old key is retired only once
// the ledger proves it wraps nothing.
func TestARotationKeepsEverythingOpenableAndRetirementNeedsProof(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, oldKey := keyed(t, a)

	one := sealFor(t, a, ring, secretsDomain, "repository:7777", "a")
	two := sealFor(t, a, ring, contextsDomain, "context:1", "b")

	newKey, n := rotate(t, a, ring, identity, "test")
	if n != 2 {
		t.Fatalf("RotateSealingKey re-wrapped %d data keys, want 2", n)
	}

	for want, open := range map[string]func() (string, error){"a": one, "b": two} {
		if got, err := open(); err != nil || got != want {
			t.Errorf("after the rotation: %q, %v; want %q", got, err, want)
		}
	}

	for _, owner := range [][2]string{{secretsDomain, "repository:7777"}, {contextsDomain, "context:1"}} {
		dk, err := a.ExistingDataKey(t.Context(), owner[0], owner[1])
		if err != nil || dk.KeyID != newKey {
			t.Errorf("%s's data key is under %s (%v), not %s", owner[1], dk.KeyID, err, newKey)
		}
	}

	if err := a.RetireSealingKey(t.Context(), oldKey, "test"); err != nil {
		t.Fatalf("retiring the replaced key: %v", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	states := map[string]SealingKeyState{}
	for _, k := range keys {
		states[k.ID] = k.State
	}

	if states[oldKey] != SealingKeyRetired || states[newKey] != SealingKeyCurrent {
		t.Errorf("the registry holds %v", states)
	}
}

// A ROTATION REPLACES ONLY THE KEY ITS CALLER PROVED HELD: one that finds another key
// current is refused, even with no data key whose unwrapping would have noticed.
func TestARotationReplacesOnlyTheKeyItWasProvedAgainst(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, first := keyed(t, a)

	rotate(t, a, ring, identity, "test")

	stale, fp := installKey(t, identity)
	ring.Expect(stale, fp)

	read, rewrapped := rewrapAll(t, a, ring, stale)

	if n, err := a.RotateSealingKey(t.Context(), first, stale, fp, "test", read, rewrapped); !errors.Is(err,
		ErrSealingKeyMoved) || !strings.Contains(err.Error(), "is current now") || n != 0 {
		t.Errorf("a rotation from a key no longer current: %v, want it refused", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil || slices.ContainsFunc(keys, func(k SealingKey) bool { return k.ID == stale }) {
		t.Errorf("the refused rotation registered its key: %+v, %v", keys, err)
	}

	current, err := a.CurrentSealingKey(t.Context())
	if err != nil {
		t.Fatalf("CurrentSealingKey: %v", err)
	}

	if _, err := a.RotateSealingKey(t.Context(), current, current, fp, "test", nil, nil); !errors.Is(err,
		ErrSealingKeyRefused) {
		t.Errorf("a rotation to a registered key: %v, want ErrSealingKeyRefused", err)
	}
}

// A FIRST KEY IS NEVER MADE PAST A REGISTRY THAT NAMES KEYS AND NONE CURRENT.
func TestAFirstKeyIsNeverMadePastKeysWithNoneCurrent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	_, identity, first := keyed(t, a)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_keys SET state = 'previous' WHERE id = $1`, first)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	id, fp := installKey(t, identity)

	if err := a.RegisterSealingKey(t.Context(), id, fp, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), "none is current") {
		t.Errorf("a first key past a registry with no current key: %v, want it refused", err)
	}
}

// A RETIREMENT PROVES THE KEY WRAPS NOTHING EVERY TIME, a key already retired
// included, and refuses a state billet does not write.
func TestARetirementProvesItsKeyWrapsNothingEveryTime(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, old := keyed(t, a)

	sealFor(t, a, ring, secretsDomain, "repository:7777", "a")
	rotate(t, a, ring, identity, "test")

	if err := a.RetireSealingKey(t.Context(), old, "test"); err != nil {
		t.Fatalf("retire: %v", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_data_keys SET key_id = $1`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSealingKey(t.Context(), old, "test"); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("a retired key a data key was put back under: %v, want ErrSealingKeyRefused", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_keys SET state = 'mystery' WHERE id = $1`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSealingKey(t.Context(), old, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), "does not write") {
		t.Errorf("a key in a state billet does not write: %v, want it refused", err)
	}
}

// A NEW DATA KEY IS WRAPPED ONLY UNDER A KEY WHOSE FILE IS HERE NOW: a ring that read
// the key before its only copy went refuses.
func TestANewDataKeyIsNeverWrappedUnderAKeyWhoseFileWent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, id := keyed(t, a)

	// WARM: the ring holds the key, as a control plane that opened a value under it does.
	if _, err := ring.Key(id); err != nil {
		t.Fatalf("warm the ring: %v", err)
	}

	if err := os.Remove(filepath.Join(sealing.Dir(identity), sealing.FileName(id))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := dataKeyFor(t, a, ring, secretsDomain, "repository:7777"); !errors.Is(err,
		sealing.ErrKeyAbsent) {
		t.Errorf("a data key wrapped after its key's file went: %v, want ErrKeyAbsent", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), secretsDomain, "repository:7777"); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("the refused data key was recorded: %v", err)
	}
}

// A SHREDDED DATA KEY OPENS NOTHING AGAIN: its row is gone, what was sealed under it
// does not open, the shred is in the audit record, and shredding what is not there is
// said to be so.
func TestAShreddedDataKeyOpensNothing(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	shredded := sealFor(t, a, ring, contextsDomain, "context:1", "signed-in")
	kept := sealFor(t, a, ring, contextsDomain, "context:2", "kept")
	namesake := sealFor(t, a, ring, secretsDomain, "context:1", "another domain's")

	if err := a.ShredDataKey(t.Context(), contextsDomain, "context:1", "operator test"); err != nil {
		t.Fatalf("ShredDataKey: %v", err)
	}

	if _, err := shredded(); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("a value under a shredded data key: %v, want ErrNoDataKey", err)
	}

	if got, err := kept(); err != nil || got != "kept" {
		t.Errorf("another owner's value after the shred: %q, %v", got, err)
	}

	if got, err := namesake(); err != nil || got != "another domain's" {
		t.Errorf("the same owner's value in another domain after the shred: %q, %v", got, err)
	}

	if err := a.ShredDataKey(t.Context(), contextsDomain, "context:1", "operator test"); !errors.Is(err,
		ErrNoDataKey) {
		t.Errorf("shredding twice: %v, want ErrNoDataKey", err)
	}

	if err := a.ShredDataKey(t.Context(), contextsDomain, "context:2", " "); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("a shred naming nobody: %v, want ErrSealingKeyRefused", err)
	}

	events, err := a.SealingEvents(t.Context(), 10)
	if err != nil {
		t.Fatalf("SealingEvents: %v", err)
	}

	if !slices.ContainsFunc(events, func(e SealingEvent) bool {
		return e.Kind == SealingEventShred && e.Domain == contextsDomain && e.Owner == "context:1" &&
			e.Actor == "operator test"
	}) {
		t.Errorf("the shred is not in the audit record: %+v", events)
	}
}

// EVERY KEY CHANGE IS IN THE AUDIT RECORD, with who made it.
func TestEveryKeyChangeIsAudited(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, first := keyed(t, a)

	rotate(t, a, ring, identity, "operator bob")

	if err := a.RetireSealingKey(t.Context(), first, "operator carol"); err != nil {
		t.Fatalf("retire: %v", err)
	}

	events, err := a.SealingEvents(t.Context(), 10)
	if err != nil {
		t.Fatalf("SealingEvents: %v", err)
	}

	seen := map[SealingEventKind]string{}
	for _, e := range events {
		seen[e.Kind] = e.Actor
	}

	if seen[SealingEventKeyMint] != "operator test" || seen[SealingEventKeyRotate] != "operator bob" ||
		seen[SealingEventKeyRetire] != "operator carol" {
		t.Errorf("the audit record holds %v", seen)
	}
}

// A DATA KEY IS RECORDED ONLY UNDER THE KEY STILL CURRENT, and the first writer's wins:
// two prepared for one owner record one, and the second is answered the first's; one
// prepared before a rotation is refused, never recorded under a key the rotation did
// not re-wrap.
func TestADataKeyIsRecordedOnceAndOnlyUnderTheCurrentKey(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, _ := keyed(t, a)

	first, err := prepared(t, a, ring, secretsDomain, "repository:7777")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	second, err := prepared(t, a, ring, secretsDomain, "repository:7777")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	if got, err := a.RecordDataKey(t.Context(), first); err != nil || got != first {
		t.Fatalf("the first writer: %+v, %v; want its own data key", got, err)
	}

	if got, err := a.RecordDataKey(t.Context(), second); err != nil || got != first {
		t.Errorf("the second writer: %+v, %v; want the first's data key", got, err)
	}

	stale, err := prepared(t, a, ring, contextsDomain, "context:1")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	rotate(t, a, ring, identity, "test")

	if _, err := a.RecordDataKey(t.Context(), stale); !errors.Is(err, ErrSealingKeyMoved) {
		t.Errorf("a data key prepared before a rotation: %v, want ErrSealingKeyMoved", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), contextsDomain, "context:1"); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("the refused data key was recorded: %v", err)
	}
}

// A ROTATION RECORDS ONLY THE DATA KEYS IT RE-WRAPPED, as they were: one made, or
// shredded, between its preparing and its transaction refuses it, and nothing moves.
func TestARotationIsRefusedWhenItsDataKeysMoved(t *testing.T) {
	for name, move := range map[string]func(t *testing.T, a *Allocator, ring sealing.Ring){
		"a data key made": func(t *testing.T, a *Allocator, ring sealing.Ring) {
			t.Helper()

			if _, err := dataKeyFor(t, a, ring, contextsDomain, "context:2"); err != nil {
				t.Fatalf("dataKeyFor: %v", err)
			}
		},
		"one shredded and another made": func(t *testing.T, a *Allocator, ring sealing.Ring) {
			t.Helper()

			if err := a.ShredDataKey(t.Context(), secretsDomain, "repository:7777", "test"); err != nil {
				t.Fatalf("ShredDataKey: %v", err)
			}

			if _, err := dataKeyFor(t, a, ring, contextsDomain, "context:3"); err != nil {
				t.Fatalf("dataKeyFor: %v", err)
			}
		},
		"a data key shredded": func(t *testing.T, a *Allocator, _ sealing.Ring) {
			t.Helper()

			if err := a.ShredDataKey(t.Context(), secretsDomain, "repository:7777", "test"); err != nil {
				t.Fatalf("ShredDataKey: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newWorkspaceAllocator(t)
			ring, identity, from := keyed(t, a)

			opened := sealFor(t, a, ring, secretsDomain, "repository:7777", "v")

			to, fp := installKey(t, identity)
			ring.Expect(to, fp)

			read, rewrapped := rewrapAll(t, a, ring, to)

			move(t, a, ring)

			if _, err := a.RotateSealingKey(t.Context(), from, to, fp, "test", read, rewrapped); !errors.Is(err,
				ErrSealingKeyMoved) {
				t.Errorf("a rotation over data keys that moved: %v, want ErrSealingKeyMoved", err)
			}

			if current, err := a.CurrentSealingKey(t.Context()); err != nil || current != from {
				t.Errorf("after the refused rotation the current key is %s, %v; want %s", current, err, from)
			}

			if name == "a data key made" {
				if got, err := opened(); err != nil || got != "v" {
					t.Errorf("after the refused rotation the value opened as %q, %v", got, err)
				}
			}
		})
	}
}

const kmsKeyARN = "arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"

// A KEY HELD IN KMS IS RECORDED BY ITS ARN AND NO FINGERPRINT, as a first key and as a
// rotation's, and a reference that is not a KMS key's ARN, or a fingerprint billet
// could not have computed, is refused.
func TestAKeyHeldInKMSIsRecordedByItsARN(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)

	id, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	for name, ref := range map[string]string{
		"an alias":         "alias/billet",
		"a bare id":        "1234abcd-12ab-34cd-56ef-1234567890ab",
		"an alias's ARN":   "arn:aws:kms:us-west-2:000000000000:alias/billet",
		"another service":  "arn:aws:s3:us-west-2:000000000000:key/x",
		"no region":        "arn:aws:kms::000000000000:key/x",
		"a control letter": kmsKeyARN + "\n",
	} {
		if err := a.RegisterKMSSealingKey(t.Context(), id, ref, "test"); !errors.Is(err, ErrSealingKeyRefused) {
			t.Errorf("%s (%q): %v, want ErrSealingKeyRefused", name, ref, err)
		}
	}

	if err := a.registerSealingKey(t.Context(), newSealingKey{id: id, provider: SealingAWSKMS, ref: kmsKeyARN,
		fingerprint: strings.Repeat("a", 64)}, "test"); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("a KMS key with a fingerprint: %v, want ErrSealingKeyRefused", err)
	}

	if err := a.registerSealingKey(t.Context(), newSealingKey{id: id, provider: SealingLocal, ref: kmsKeyARN,
		fingerprint: strings.Repeat("a", 64)}, "test"); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("a local key whose reference is not its id: %v, want ErrSealingKeyRefused", err)
	}

	if err := a.RegisterKMSSealingKey(t.Context(), id, kmsKeyARN, "test"); err != nil {
		t.Fatalf("RegisterKMSSealingKey: %v", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].Provider != SealingAWSKMS || keys[0].Ref != kmsKeyARN ||
		keys[0].Fingerprint != "" || keys[0].State != SealingKeyCurrent {
		t.Fatalf("the registry holds %+v, %v; want one current KMS key by its ARN", keys, err)
	}

	// A ROTATION TO ANOTHER KEY IN KMS records it the same way.
	next, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	other := strings.Replace(kmsKeyARN, "1234abcd", "ffffffff", 1)

	if _, err := a.RotateToKMSSealingKey(t.Context(), id, next, other, "test", nil, map[string]string{}); err != nil {
		t.Fatalf("RotateToKMSSealingKey: %v", err)
	}

	keys, err = a.SealingKeys(t.Context())
	if err != nil || len(keys) != 2 || keys[1].ID != next || keys[1].Provider != SealingAWSKMS ||
		keys[1].Ref != other || keys[0].State != SealingKeyPrevious {
		t.Errorf("after the rotation the registry holds %+v, %v", keys, err)
	}
}

// A KEY IN KMS IS RETIRED ONLY WHEN NO OTHER KEY NAMES ITS ARN, and an ARN a retired
// key named is never named again: a retirement tells an operator the key may be
// destroyed in AWS.
func TestAKeyInKMSIsRetiredOnlyWhenNothingElseNamesItsARN(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	identity := t.TempDir()

	first, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	if err := a.RegisterKMSSealingKey(t.Context(), first, kmsKeyARN, "test"); err != nil {
		t.Fatalf("RegisterKMSSealingKey: %v", err)
	}

	// OUT OF KMS TO A KEY FILE, AND BACK IN UNDER ANOTHER ID, as the live run does.
	file, fp := installKey(t, identity)
	if _, err := a.RotateSealingKey(t.Context(), first, file, fp, "test", nil, map[string]string{}); err != nil {
		t.Fatalf("rotate out of KMS: %v", err)
	}

	again, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	if _, err := a.RotateToKMSSealingKey(t.Context(), file, again, kmsKeyARN, "test", nil,
		map[string]string{}); err != nil {
		t.Fatalf("rotate back into KMS: %v", err)
	}

	if err := a.RetireSealingKey(t.Context(), first, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), "is also key") {
		t.Errorf("retiring a key whose ARN the current key names: %v, want it refused", err)
	}

	// RETIRED ONCE NOTHING ELSE NAMES IT, and never named again.
	next, nextFP := installKey(t, identity)
	if _, err := a.RotateSealingKey(t.Context(), again, next, nextFP, "test", nil, map[string]string{}); err != nil {
		t.Fatalf("rotate out of KMS again: %v", err)
	}

	for _, id := range []string{again, first} {
		if err := a.RetireSealingKey(t.Context(), id, "test"); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}

	// A DATA KEY PUT BACK UNDER ONE RETIRED ID keeps its sibling from being retired
	// again: the KMS key still wraps it.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped,
			created_at) VALUES ('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:1', $1, 'x',
			'2026-12-01T00:00:00Z')`, first)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSealingKey(t.Context(), again, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), "is also key "+first) {
		t.Errorf("retiring a KMS key whose retired sibling wraps a data key again: %v, want it refused", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM sealing_data_keys WHERE key_id = $1`, first)

		return err
	}); err != nil {
		t.Fatalf("restore: %v", err)
	}

	reused, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	if _, err := a.RotateToKMSSealingKey(t.Context(), next, reused, kmsKeyARN, "test", nil,
		map[string]string{}); !errors.Is(err, ErrSealingKeyRefused) || !strings.Contains(err.Error(), "never named again") {
		t.Errorf("naming a retired KMS key again: %v, want it refused", err)
	}
}

// A KEY HELD WHERE BILLET HOLDS NONE IS NEVER RETIRED, and its row and the audit are
// left as they were.
func TestAKeyOfAnUnknownProviderIsNeverRetired(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, old := keyed(t, a)
	rotate(t, a, ring, identity, "test")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_keys SET provider = 'vault' WHERE id = $1`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	before, err := a.SealingEvents(t.Context(), 100)
	if err != nil {
		t.Fatalf("SealingEvents: %v", err)
	}

	if err := a.RetireSealingKey(t.Context(), old, "test"); !errors.Is(err, ErrSealingKeyRefused) ||
		!strings.Contains(err.Error(), `"vault"`) {
		t.Errorf("retiring a key of an unknown provider: %v, want it refused", err)
	}

	keys, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	for i := range keys {
		if keys[i].ID == old && keys[i].State != SealingKeyPrevious {
			t.Errorf("the refused retirement left key %s %s", old, keys[i].State)
		}
	}

	if after, err := a.SealingEvents(t.Context(), 100); err != nil || len(after) != len(before) {
		t.Errorf("the refused retirement wrote the audit: %d events before, %d after (%v)", len(before),
			len(after), err)
	}
}

// THE REGISTRY CARRIES EACH KEY'S USE, and the ids data keys name that it does not
// register, read together.
func TestTheRegistryCarriesWhatWaitsOnEachKey(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, old := keyed(t, a)

	sealFor(t, a, ring, secretsDomain, "repository:1", "a")
	sealFor(t, a, ring, secretsDomain, "repository:2", "b")
	rotate(t, a, ring, identity, "test")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped,
			created_at) VALUES ('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:3', $1, 'x',
			'2026-12-01T00:00:00Z')`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped,
			created_at) VALUES ('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', 'workspace-secrets', 'repository:4',
			'ffffffffffffffffffffffffffffffff', 'x', '2026-12-01T00:00:00Z')`)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	keys, dangling, err := a.SealingKeysInUse(t.Context())
	if err != nil {
		t.Fatalf("SealingKeysInUse: %v", err)
	}

	wraps := map[SealingKeyState]int{}
	for i := range keys {
		wraps[keys[i].State] = keys[i].Wraps

		if !keys[i].UseKnown {
			t.Errorf("key %s read with its use says its use is not known", keys[i].ID)
		}
	}

	// THE PLAIN REGISTRY DOES NOT READ ANY KEY'S USE, and says so.
	plain, err := a.SealingKeys(t.Context())
	if err != nil {
		t.Fatalf("SealingKeys: %v", err)
	}

	for i := range plain {
		if plain[i].UseKnown {
			t.Errorf("key %s read without its use says it is known", plain[i].ID)
		}
	}

	if wraps[SealingKeyCurrent] != 2 || wraps[SealingKeyPrevious] != 1 {
		t.Errorf("the keys' use: %v, want the current key wrapping 2 and the previous 1", wraps)
	}

	if !slices.Equal(dangling, []string{"ffffffffffffffffffffffffffffffff"}) {
		t.Errorf("the ids data keys name and the registry does not: %v", dangling)
	}
}
