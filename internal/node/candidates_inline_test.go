package node

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// namingCacheService is testCacheService over a store whose candidates are named ahead.
func namingCacheService(t *testing.T, storage *namingStore) (*CacheService, string) {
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
// CLEARED, AND GIVES BACK WHAT IT COULD NOT PUBLISH (#1523): a superseded cas commit
// wrote nothing, so the candidate goes at once; one whose answer was lost may have
// landed, so it is held, never given back, through the session's end; and a published
// one is let go of.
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
			discarded: true},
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

			if got := len(storage.discards) == 1; got != tc.discarded {
				t.Errorf("discarded %v, want the candidate given back %t", storage.discards, tc.discarded)
			}

			// THE KEY'S WRITER GOES BACK BEFORE ANY WAIT FOR THE STORE'S CACHE LOCK.
			if tc.discarded {
				released := slices.IndexFunc(storage.writerEvents, func(e string) bool {
					return strings.HasPrefix(e, "release ")
				})
				discarded := slices.Index(storage.writerEvents, "discard "+storage.snapshotAs[0])
				if released < 0 || discarded < released {
					t.Errorf("writer events %v, want the writer released before the candidate given back",
						storage.writerEvents)
				}
			}

			if got := recorded(t, service, storage.snapshotAs[0]); got != tc.held {
				t.Errorf("the session's record names the candidate %t, want %t", got, tc.held)
			}

			// THE SESSION'S END GIVES BACK NONE WHOSE PUBLICATION IS UNSETTLED.
			before := len(storage.discards)
			if err := service.Close(t.Context(), "billet-one"); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := service.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}

			if len(storage.discards) != before {
				t.Errorf("the session's end discarded %v", storage.discards[before:])
			}
		})
	}
}

// A HELD CANDIDATE WHOSE GIVING BACK FAILED IS GIVEN BACK BY THE SESSION'S END: the
// commit says why and goes on, and the record keeps the name until it is gone.
func TestTheSessionsEndGivesBackAHeldCandidateACommitCouldNot(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{advanceOnSnapshot: true},
		discardErr: errors.New("the cache lock was not taken")}
	service, token := namingCacheService(t, storage)

	attachSticky(t, service, token, "acme/api/npm", "")
	committed := cacheRequest(t, service, token, "/v1/volumes/0/commit", nil)
	if committed.Code != http.StatusOK || !strings.Contains(committed.Body.String(), `"published":false`) {
		t.Fatalf("commit = %d %s, want a superseded commit", committed.Code, committed.Body.String())
	}

	if len(storage.snapshotAs) != 1 || !recorded(t, service, storage.snapshotAs[0]) {
		t.Fatalf("snapshots %v; want one, still named in the record after its failed discard", storage.snapshotAs)
	}

	storage.discardErr = nil
	if err := service.Close(t.Context(), "billet-one"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if len(storage.discards) != 2 || storage.discards[1] != storage.snapshotAs[0] {
		t.Errorf("discards %v, want the commit's failed one and the session's end's of %s", storage.discards,
			storage.snapshotAs[0])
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
	service.SetCachePolicy(&switchAfter{allowed: 2})
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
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
