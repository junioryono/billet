package node

import (
	"os"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// readOnlyRecords makes the session records' directory refuse every write until the
// returned function gives it back, and at the test's end in any case.
func readOnlyRecords(t *testing.T, service *CacheService) func() {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory without write permission, so no record can be made to fail")
	}

	writable := func() {
		if err := os.Chmod(service.stateDir, 0o700); err != nil {
			t.Errorf("make the session records writable again: %v", err)
		}
	}
	t.Cleanup(writable)

	if err := os.Chmod(service.stateDir, 0o500); err != nil {
		t.Fatalf("make the session records read-only: %v", err)
	}

	return writable
}

// AN ABANDONMENT THAT CANNOT BE RECORDED GIVES NOTHING BACK: a restart would read the
// publication as still snapshotted and publish the candidate, so the pass answers not
// done, decides again from the phase it had, and only a pass whose record says what its
// memory does gives the candidate back.
func TestAnAbandonmentThatCannotBeRecordedGivesNothingBack(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	attachAndCommit(t, service, token)

	// EVERY WRITE REFUSED FROM THE MOMENT THE REFUSED PUBLICATION GIVES ITS WRITER BACK,
	// just before it records its abandonment.
	var writable func()
	storage.atRelease = func() {
		if writable == nil {
			writable = readOnlyRecords(t, service)
		}
	}

	// ALLOWED FOR THE SNAPSHOT, BLOCKED ONCE THE WRITER IS TAKEN.
	service.SetCachePolicy(&switchAfter{allowed: 1})

	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed = nil, want the pending publication said")
	}

	if len(storage.snapshotAs) != 1 || len(storage.discards) != 0 {
		t.Fatalf("snapshots %v and discards %v, want one candidate and nothing given back",
			storage.snapshotAs, storage.discards)
	}

	session := service.sessionOf(instance)
	session.mu.Lock()
	var phase string
	for _, attachment := range session.slots {
		if attachment != nil && attachment.Journal != nil {
			phase = string(attachment.Journal.Phase)
		}
	}
	session.mu.Unlock()

	if phase != string(phaseSnapshotted) {
		t.Errorf("an abandonment nothing recorded is %q in memory, want the phase it had, %q",
			phase, phaseSnapshotted)
	}

	// A PASS WHOSE RECORD IS WRITTEN GIVES IT BACK.
	if writable == nil {
		t.Fatal("the publication never gave its writer back")
	}
	writable()

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if !slices.Equal(storage.discards, storage.snapshotAs) {
		t.Errorf("discards %v, want %v given back once its abandonment is recorded",
			storage.discards, storage.snapshotAs)
	}
}

// A CLEANUP THAT CANNOT WRITE ITS RECORD GIVES NOTHING BACK: a hold only memory has, its
// own write having failed, is no proof a restart would not publish the candidate, and the
// same write stands before a receipt's candidate too.
func TestACleanupThatCannotWriteItsRecordGivesNothingBack(t *testing.T) {
	t.Parallel()

	const name = "cache-g-1796000000-000000000000000000000009"

	for which, settles := range map[string]bool{"a held candidate": false, "a settled receipt's": true} {
		t.Run(which, func(t *testing.T) {
			t.Parallel()

			storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
			service, _ := namingCacheService(t, storage)
			session := service.sessionOf("billet-one")

			// A RECEIPT WHOSE WRITER THE CLEANUP GIVES BACK; ITS CANDIDATE IS GIVEN BACK
			// ONLY WHEN IT SETTLES.
			session.mu.Lock()
			session.receipts = map[string]*actionsReceipt{"npm": {StoreKey: "k", Settles: settles,
				Lease:     storecontract.WriterLease{ID: "writer-1"},
				Candidate: storecontract.Candidate{Handle: "billet-cache/" + name}}}
			session.mu.Unlock()

			// THE PASS'S FIRST WRITE IS MADE; THEN, FOR A HELD CANDIDATE, A HOLD WHOSE OWN
			// WRITE FAILED, as holdName leaves one, and no write after it.
			storage.atRelease = func() {
				if !settles {
					session.candidates = append(session.candidates, &heldCandidate{Key: "k", Name: name})
				}
				readOnlyRecords(t, service)
			}

			if err := service.Close(t.Context(), "billet-one"); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := service.RetryClosed(t.Context()); err == nil {
				t.Error("RetryClosed = nil, want the record it could not remove said")
			}

			if len(storage.released) == 0 {
				t.Fatal("the receipt's writer was never given back, so the pass never reached its candidates")
			}

			if len(storage.discards) != 0 {
				t.Errorf("discards %v, want nothing given back while the record cannot be written",
					storage.discards)
			}
		})
	}
}

// A CANDIDATE WHOSE NAME CANNOT BE RECORDED IS NEVER MADE, and the session holds what it
// held before: the earlier name where it was, nothing more held, and its unsettled mark.
func TestASnapshotWhoseNameCannotBeRecordedChangesNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		previous  string
		unsettled bool
	}{
		"an earlier attempt's name":                   {previous: "cache-g-1796000000-000000000000000000000009"},
		"no name, its publication's mark still there": {unsettled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
			service, _ := namingCacheService(t, storage)
			session := service.sessionOf("billet-one")
			readOnlyRecords(t, service)

			named, unsettled := tc.previous, tc.unsettled
			session.mu.Lock()
			_, err := service.snapshotNamed(t.Context(), session, storecontract.Volume{Key: "k", Handle: "volume"},
				&named, &unsettled)
			held := len(session.candidates)
			session.mu.Unlock()

			if err == nil || len(storage.snapshotAs) != 0 || held != 0 || named != tc.previous ||
				unsettled != tc.unsettled {
				t.Errorf("snapshotNamed = %v, snapshots %v, %d held, name %q unsettled %t; want nothing made and "+
					"the name %q unsettled %t kept", err, storage.snapshotAs, held, named, unsettled,
					tc.previous, tc.unsettled)
			}
		})
	}
}
