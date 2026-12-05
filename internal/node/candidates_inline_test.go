package node

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// namingCacheService is testCacheService over a store whose candidates are named ahead.
func namingCacheService(t *testing.T, storage storecontract.Store) (*CacheService, string) {
	t.Helper()

	service, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}

	credentials, err := service.Prepare("billet-one", provider.TrustTrusted)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	return service, credentials.Token
}

// AN INLINE COMMIT NAMES ITS CANDIDATE BEFORE IT IS MADE, HOLDS IT ONCE ITS SLOT IS
// CLEARED, AND GIVES BACK NOTHING ON THE GUEST'S REQUEST (#1523): a superseded cas
// commit wrote nothing, so the session's cleanup gives its candidate back, after every
// writer is released; one whose answer was lost may have landed, so it stays held and is
// never given back; and a published one is let go of.
func TestAnInlineCommitGivesBackWhatItCouldNotPublish(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		store     fakeCacheStore
		published string
		discarded bool
		held      bool
	}{
		"published": {published: `"published":true`},
		"superseded by cas": {store: fakeCacheStore{advanceOnSnapshot: true}, published: `"published":false`,
			discarded: true, held: true},
		"its answer lost": {store: fakeCacheStore{publishErr: errors.New("rbd did not answer")},
			published: `"published":false`, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := tc.store
			storage := &namingStore{fakeCacheStore: &store}
			service, token := namingCacheService(t, storage)

			namedFirst := false
			storage.atSnapshot = func(name string) { namedFirst = recorded(t, service, name) }

			attachSticky(t, service, token, "acme/api/npm", "")
			committed := cacheRequest(t, service, token, "/v1/volumes/0/commit", nil)
			if committed.Code != http.StatusOK || !strings.Contains(committed.Body.String(), tc.published) {
				t.Fatalf("commit = %d %s, want %s", committed.Code, committed.Body.String(), tc.published)
			}

			if len(storage.snapshotAs) != 1 || !namedFirst {
				t.Fatalf("snapshots %v, named before it was made %t; want one, named first", storage.snapshotAs,
					namedFirst)
			}

			// NOTHING ON THE REQUEST, WHICH A WAIT FOR THE STORE'S CACHE LOCK WOULD HOLD UP.
			if len(storage.discards) != 0 {
				t.Errorf("the commit discarded %v on the guest's request", storage.discards)
			}

			if got := recorded(t, service, storage.snapshotAs[0]); got != tc.held {
				t.Errorf("the session's record names the candidate %t, want %t", got, tc.held)
			}

			if err := service.Close(t.Context(), "billet-one"); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := service.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}

			if got := slices.Equal(storage.discards, storage.snapshotAs); got != tc.discarded {
				t.Errorf("the session's end discarded %v, want the candidate given back %t", storage.discards,
					tc.discarded)
			}

			if tc.discarded && (!slices.Equal(storage.discardKeys, []string{storage.snapshotVolumes[0].Key}) ||
				!slices.Equal(storage.discardBounded, []bool{true})) {
				t.Errorf("discarded under keys %v, bounded %v; want the commit's key, under a bound",
					storage.discardKeys, storage.discardBounded)
			}
		})
	}
}

// A HELD CANDIDATE WHOSE GIVING BACK FAILED IS ASKED AGAIN BY THE CLEANUP'S NEXT PASS:
// the record keeps naming it until it is gone. The first pass also fails a volume's
// discard, which is what keeps the session for a second.
func TestTheSessionsEndGivesBackAHeldCandidateACommitCouldNot(t *testing.T) {
	t.Parallel()

	storage := &failingDiscards{namingStore: &namingStore{fakeCacheStore: &fakeCacheStore{
		advanceOnSnapshot: true, discardFailures: 1,
	}}, failures: 1}
	service, token := namingCacheService(t, storage)

	attachSticky(t, service, token, "acme/api/npm", "")
	committed := cacheRequest(t, service, token, "/v1/volumes/0/commit", nil)
	if committed.Code != http.StatusOK || !strings.Contains(committed.Body.String(), `"published":false`) {
		t.Fatalf("commit = %d %s, want a superseded commit", committed.Code, committed.Body.String())
	}

	// A SECOND DISK, NEVER COMMITTED, WHOSE DISCARD THE FIRST PASS FAILS.
	attachSticky(t, service, token, "acme/api/other", "")

	if err := service.Close(t.Context(), "billet-one"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed succeeded though a volume's discard failed")
	}

	if len(storage.snapshotAs) != 1 || !recorded(t, service, storage.snapshotAs[0]) {
		t.Fatalf("snapshots %v; want one, still named in the record after its failed giving back",
			storage.snapshotAs)
	}

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	name := storage.snapshotAs[0]
	if !slices.Equal(storage.discards, []string{name, name}) {
		t.Errorf("discards %v, want %s asked by both passes", storage.discards, name)
	}
}

// AN UNANSWERED PUBLICATION STAYS UNSETTLED THROUGH A LATER REFUSAL: the refusal wrote
// nothing, and says nothing about what the earlier call may have written, so the
// abandoned publication's candidate is left to the store's eviction.
func TestALaterRefusalLeavesAnEarlierUnansweredPublicationUnsettled(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishErr: errors.New("rbd did not answer")}}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	attachAndCommit(t, service, token)

	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed succeeded though the publication's answer was lost")
	}

	// THE NEXT PASS IS REFUSED INSIDE ITS PUBLICATION, after the two asks before it.
	storage.publishErr = nil
	policy := &switchAfter{allowed: 2}
	service.SetCachePolicy(policy)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if got := policy.asked.Load(); got != 3 {
		t.Fatalf("the kill switch was asked %d times, want the refusal to be the third, inside the publication", got)
	}

	if storage.published != 1 || len(storage.snapshotAs) != 1 {
		t.Fatalf("publications %d and snapshots %v, want the one unanswered publication of one candidate",
			storage.published, storage.snapshotAs)
	}

	if len(storage.discards) != 0 {
		t.Errorf("discarded %v, a candidate an earlier unanswered publication may have recorded",
			storage.discards)
	}
}

// AN ACTIONS FINALIZATION NAMES ITS CANDIDATE IN THE SESSION'S RECORD BEFORE IT IS MADE,
// driven through the finalize the guest sends.
func TestAnActionsFinalizationNamesItsCandidateFirst(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, token := namedActionsService(t, t.TempDir(), storage, &fakeActionsVolumeManager{})
	session := sessionForToken(t, service, token)

	namedFirst := false
	storage.atSnapshot = func(name string) { namedFirst = recorded(t, service, name) }

	body := actionsUploadForTest(t, service, session, "npm-linux")
	if status := finalizeForTest(t, service, session, body); status != http.StatusOK {
		t.Fatalf("finalize = %d", status)
	}

	if len(storage.snapshotAs) != 1 || !namedFirst || storage.published != 1 {
		t.Errorf("snapshots %v, named first %t, published %d; want one candidate named first and published",
			storage.snapshotAs, namedFirst, storage.published)
	}
}
