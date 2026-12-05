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

// A REAL FINALIZATION'S RECEIPT SAYS WHETHER ITS PUBLICATION IS SETTLED, so the session's
// end gives back a candidate every PublishCAS of which was refused, and never one an
// earlier PublishCAS left unanswered, whatever a later attempt answered (#1523).
func TestAFinalizationsCandidateIsGivenBackOnlyWhenSettled(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		firstErr  error
		discarded bool
	}{
		"every attempt refused":                {discarded: true},
		"an earlier attempt's answer was lost": {firstErr: errors.New("rbd did not answer")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishErr: tc.firstErr}}
			service, token := namedActionsService(t, t.TempDir(), storage, &fakeActionsVolumeManager{})
			session := sessionForToken(t, service, token)

			body := actionsUploadForTest(t, service, session, "npm-linux")

			// A LOST ANSWER FIRST, WHEN ASKED FOR; THEN EVERY ATTEMPT REFUSED.
			if tc.firstErr != nil {
				if status := finalizeForTest(t, service, session, body); status == http.StatusOK {
					t.Fatalf("finalize = %d, want the lost answer said", status)
				}
			}

			storage.publishErr = nil
			storage.publishConflicts = 4
			if status := finalizeForTest(t, service, session, body); status == http.StatusOK {
				t.Fatalf("finalize = %d, want the conflict said", status)
			}

			if len(storage.snapshotAs) != 1 || len(storage.discards) != 0 {
				t.Fatalf("snapshots %v and discards %v, want one candidate and nothing given back on a request",
					storage.snapshotAs, storage.discards)
			}

			// AFTER THE RECEIPT'S WRITER IS GIVEN BACK, so a wait for the store's cache lock
			// delays no next writer of the key.
			releases := func() int {
				return len(slices.DeleteFunc(slices.Clone(storage.writerEvents), func(event string) bool {
					return !strings.HasPrefix(event, "release ")
				}))
			}
			before, releasedFirst := releases(), true
			storage.atDiscard = func(string) { releasedFirst = releases() > before }

			if err := service.Close(t.Context(), session.instance); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := service.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}

			if got := slices.Equal(storage.discards, storage.snapshotAs); got != tc.discarded || !releasedFirst {
				t.Errorf("discards %v, writer released first %t; want the candidate given back %t, after its writer",
					storage.discards, releasedFirst, tc.discarded)
			}
		})
	}
}

// A FINALIZE THAT REACHES A CLOSED SESSION PUBLISHES NOTHING MORE: its cleanup may have
// given the receipt's candidate back already.
func TestAFinalizeOnAClosedSessionPublishesNothing(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishConflicts: 4}}
	service, token := namedActionsService(t, t.TempDir(), storage, &fakeActionsVolumeManager{})
	session := sessionForToken(t, service, token)

	body := actionsUploadForTest(t, service, session, "npm-linux")
	if status := finalizeForTest(t, service, session, body); status == http.StatusOK {
		t.Fatalf("finalize = %d, want the conflict said", status)
	}

	if err := service.Close(t.Context(), session.instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	published := storage.published
	storage.publishConflicts = 0

	if status := finalizeForTest(t, service, session, body); status != http.StatusOK {
		t.Errorf("finalize on a closed session = %d, want its answer of nothing published", status)
	}

	if storage.published != published || storage.current != "" {
		t.Errorf("a finalize on a closed session asked PublishCAS %d more times and left the pointer at %q",
			storage.published-published, storage.current)
	}
}

// A HELD CANDIDATE OUTLIVES A RESTART: the next process's cleanup gives back a settled
// one, and never an unsettled one.
func TestAHeldCandidateIsGivenBackByTheNextProcess(t *testing.T) {
	t.Parallel()

	const settled, unsettled = "cache-g-1796000000-000000000000000000000001",
		"cache-g-1796000000-000000000000000000000002"

	dir := t.TempDir()
	service, _, instance := scopedServiceIn(t, dir, provider.TrustTrusted, defaultBranchCache(), &fakeCacheStore{})

	session := service.sessionOf(instance)
	session.mu.Lock()
	session.candidates = []*heldCandidate{{Key: "k", Name: settled}, {Key: "k", Name: unsettled, Unsettled: true}}
	if err := service.persistSession(session); err != nil {
		t.Fatalf("persist: %v", err)
	}
	session.mu.Unlock()

	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	after := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	restarted, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", dir, after,
		&fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if err := restarted.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if !slices.Equal(after.discards, []string{settled}) {
		t.Errorf("the next process discarded %v, want %s alone", after.discards, settled)
	}
}
