package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// namingStore is fakeCacheStore with candidates named ahead
// (storecontract.NamedCandidates): it gives names in order, makes each candidate under
// its name, and records every discard.
type namingStore struct {
	*fakeCacheStore

	named      int
	snapshotAs []string
	discards   []string
	discardErr error
	// atSnapshot is told the name of each candidate as it is made, and atDiscard of each
	// as it is given back; discardKeys and discardBounded are each discard's key and
	// whether its context carried a deadline.
	atSnapshot func(name string)
	atDiscard  func(name string)
	// atRelease is told of each writer given back, before the fake records it.
	atRelease      func()
	discardKeys    []string
	discardBounded []bool
}

func (s *namingStore) CandidateName(string) (string, error) {
	s.named++

	return fmt.Sprintf("cache-g-%d-%024d", 1796000000+s.named, s.named), nil
}

func (s *namingStore) SnapshotAs(
	ctx context.Context, volume storecontract.Volume, name string,
) (storecontract.Candidate, error) {
	s.snapshotAs = append(s.snapshotAs, name)
	if s.atSnapshot != nil {
		s.atSnapshot(name)
	}

	candidate, err := s.Snapshot(ctx, volume)
	candidate.Handle = "billet-cache/" + name

	return candidate, err
}

func (s *namingStore) DiscardCandidate(ctx context.Context, key, name string) error {
	s.discards = append(s.discards, name)
	s.discardKeys = append(s.discardKeys, key)
	_, bounded := ctx.Deadline()
	s.discardBounded = append(s.discardBounded, bounded)
	// IN THE WRITERS' OWN LOG, so a test can say which came first.
	s.writerEvents = append(s.writerEvents, "discard "+name)
	if s.atDiscard != nil {
		s.atDiscard(name)
	}

	return s.discardErr
}

func (s *namingStore) ReleaseWriter(
	ctx context.Context, lease storecontract.WriterLease, fence storecontract.FencingToken,
) error {
	if s.atRelease != nil {
		s.atRelease()
	}

	return s.fakeCacheStore.ReleaseWriter(ctx, lease, fence)
}

// recorded reports whether a session record under the service's state names name: what
// the store's eviction reads to keep a candidate in flight.
func recorded(t *testing.T, service *CacheService, name string) bool {
	t.Helper()

	entries, err := os.ReadDir(service.stateDir)
	if err != nil {
		t.Fatalf("read the session records: %v", err)
	}

	for _, entry := range entries {
		body, err := os.ReadFile(filepath.Join(service.stateDir, entry.Name()))
		if err != nil {
			t.Fatalf("read a session record: %v", err)
		}

		if bytes.Contains(body, []byte(name)) {
			return true
		}
	}

	return false
}

// A CONTENT-ADDRESSED PUBLICATION ABANDONED AFTER ITS SNAPSHOT GIVES BACK ITS CANDIDATE
// (#1523), which its session's record named before it was made: on the reference node a
// kill switch the node could not read while its control plane was away abandoned such
// publications, and each candidate left kept its key's lineage for a week.
func TestAnAbandonedCASPublicationGivesBackTheCandidateItNamedFirst(t *testing.T) {
	t.Parallel()

	spec := goBazelCache()
	spec.Owner, spec.Repository = "acme", "api"
	policy := &ledgerPolicy{}
	storage := &namingStore{fakeCacheStore: &fakeCacheStore{snapshotHook: func() { policy.blocked.Store(true) }}}
	service, _, token, instance := casService(t, provider.TrustTrusted, spec, storage)
	service.SetCachePolicy(policy)

	namedFirst := false
	storage.atSnapshot = func(name string) { namedFirst = recorded(t, service, name) }

	if code := putObject(t, service, token, "an object"); code != 200 {
		t.Fatalf("PUT = %d", code)
	}

	finish(t, service, instance)

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if len(storage.snapshotAs) != 1 || storage.published != 0 {
		t.Fatalf("snapshots %v, publications %d; want one snapshot and nothing published", storage.snapshotAs,
			storage.published)
	}

	if !namedFirst {
		t.Error("the candidate was made before the session's record named it")
	}

	if !slices.Equal(storage.discards, storage.snapshotAs) {
		t.Errorf("discarded %v, want the abandoned publication's candidate %v", storage.discards,
			storage.snapshotAs)
	}
}

// A CANDIDATE WHOSE PUBLICATION MAY HAVE LANDED IS NEVER GIVEN BACK HERE: a PublishCAS
// answered with anything but a refusal may have written its record after all, so the
// store's eviction settles it once no session names it.
func TestACASCandidateWhosePublicationIsUnsettledIsKept(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishErr: errors.New("rbd did not answer")}}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)

	if code := putObject(t, service, token, "an object"); code != 200 {
		t.Fatalf("PUT = %d", code)
	}

	finish(t, service, instance)

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if storage.published != 1 || len(storage.snapshotAs) != 1 {
		t.Fatalf("snapshots %v, publications %d; want one of each", storage.snapshotAs, storage.published)
	}

	if len(storage.discards) != 0 {
		t.Errorf("discarded %v, a candidate whose publication may have landed", storage.discards)
	}
}

// AND A REFUSED ONE IS SETTLED: a conflict refused under the store's lock wrote nothing,
// so its candidate goes with the publication.
func TestACASCandidateWhosePublicationWasRefusedIsGivenBack(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishConflicts: 1}}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)

	if code := putObject(t, service, token, "an object"); code != 200 {
		t.Fatalf("PUT = %d", code)
	}

	finish(t, service, instance)

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if !slices.Equal(storage.discards, storage.snapshotAs) || len(storage.discards) != 1 {
		t.Errorf("discarded %v, want the refused publication's candidate %v", storage.discards, storage.snapshotAs)
	}
}

// switchAfter allows the first allowed asks of the kill switch and blocks every later one.
type switchAfter struct {
	allowed int32
	asked   atomic.Int32
}

func (s *switchAfter) CacheAllowed(context.Context, config.CacheKind, string, string) (bool, error) {
	return s.asked.Add(1) <= s.allowed, nil
}

// A DEFAULT-BRANCH PUBLICATION ABANDONED AFTER ITS SNAPSHOT GIVES BACK ITS CANDIDATE,
// named in the session's record before it was made (#1523).
func TestAnAbandonedDeferredPublicationGivesBackTheCandidateItNamedFirst(t *testing.T) {
	t.Parallel()

	// ALLOWED FOR THE SNAPSHOT, AND BLOCKED EITHER ONCE THE WRITER IS TAKEN OR AS THE
	// POINTER IS ABOUT TO MOVE, a publication the journal had marked unsettled first.
	for name, allowed := range map[string]int32{"after the writer": 1, "inside the publication": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
			service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil,
				storage)
			attachAndCommit(t, service, token)

			namedFirst := false
			storage.atSnapshot = func(name string) { namedFirst = recorded(t, service, name) }

			service.SetCachePolicy(&switchAfter{allowed: allowed})
			endSession(t, service, instance, publishingAuthority())

			if len(storage.snapshotAs) != 1 || storage.published != 0 {
				t.Fatalf("snapshots %v, publications %d; want one snapshot and nothing published",
					storage.snapshotAs, storage.published)
			}

			if !namedFirst {
				t.Error("the candidate was made before the session's record named it")
			}

			if !slices.Equal(storage.discards, storage.snapshotAs) {
				t.Errorf("discarded %v, want the abandoned publication's candidate %v", storage.discards,
					storage.snapshotAs)
			}
		})
	}
}

// A PUBLICATION A CRASH CUT SHORT IN ITS SNAPSHOT GIVES BACK THE CANDIDATE ITS JOURNAL
// NAMES, which before the name was written ahead waited out the key's retention; one
// whose publication of it is unsettled is left to the store's eviction.
func TestACrashInASnapshotGivesBackTheCandidateItsJournalNames(t *testing.T) {
	t.Parallel()

	const name = "cache-g-1796000000-000000000000000000000007"

	for label, tc := range map[string]struct {
		journal publishJournal
		want    []string
	}{
		"named and settled": {journal: publishJournal{Phase: phaseSnapshotting, CandidateName: name},
			want: []string{name}},
		"named and unsettled": {journal: publishJournal{Phase: phaseSnapshotting, CandidateName: name,
			Unsettled: true}},
		"from before names were written ahead": {journal: publishJournal{Phase: phaseSnapshotting}},
		// A CRASH BETWEEN THE ABANDONMENT'S RECORD AND ITS GIVING BACK.
		"abandoned and named": {journal: publishJournal{Phase: phaseAbandoned, CandidateName: name},
			want: []string{name}},
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			service, token, instance := scopedServiceIn(t, dir, provider.TrustUntrusted, defaultBranchCache(),
				&fakeCacheStore{})
			attachAndCommit(t, service, token)
			if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
				t.Fatalf("SettleCompleted: %v", err)
			}
			if err := service.Close(t.Context(), instance); err != nil {
				t.Fatalf("Close: %v", err)
			}

			session := service.sessionOf(instance)
			session.mu.Lock()
			journal := tc.journal
			session.slots[0].Journal = &journal
			if err := service.persistSession(session); err != nil {
				t.Fatalf("persist: %v", err)
			}
			session.mu.Unlock()

			after := &namingStore{fakeCacheStore: &fakeCacheStore{}}
			restarted, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", dir,
				after, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("restart: %v", err)
			}
			if err := restarted.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}

			if !slices.Equal(after.discards, tc.want) || len(after.snapshotAs) != 0 {
				t.Errorf("discarded %v and snapshotted %v, want %v discarded and nothing snapshotted",
					after.discards, after.snapshotAs, tc.want)
			}
		})
	}
}

// AN ACTIONS ENTRY THE SESSION ENDS WITH UNPUBLISHED GIVES BACK ITS CANDIDATE, and so does
// an archive whose finalization named one and never made a receipt (#1523); a receipt
// whose publication is unsettled, or that published, keeps it.
func TestASessionsEndGivesBackItsUnpublishedActionsCandidates(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, _, instance := scopedService(t, provider.TrustTrusted, defaultBranchCache(), nil, storage)

	candidate := func(n int) storecontract.Candidate {
		return storecontract.Candidate{Key: "k", Generation: fmt.Sprint(n),
			Handle: fmt.Sprintf("billet-cache/cache-g-1796000000-%024d", n)}
	}

	session := service.sessionOf(instance)
	session.mu.Lock()
	session.receipts["unpublished"] = &actionsReceipt{ID: "unpublished", StoreKey: "k", Candidate: candidate(1),
		Settles: true}
	session.receipts["superseded"] = &actionsReceipt{ID: "superseded", StoreKey: "k", Candidate: candidate(2),
		Complete: true, Settles: true}
	session.receipts["unsettled"] = &actionsReceipt{ID: "unsettled", StoreKey: "k", Candidate: candidate(3),
		Unsettled: true, Settles: true}
	session.receipts["published"] = &actionsReceipt{ID: "published", StoreKey: "k", Candidate: candidate(4),
		Complete: true, OK: true, Settles: true}
	// AN OLDER RELEASE'S RECEIPT SAYS NOTHING OF ITS PUBLICATION, which may have been
	// cut short inside a PublishCAS.
	session.receipts["older"] = &actionsReceipt{ID: "older", StoreKey: "k", Candidate: candidate(6)}
	session.actions["finalizing"] = &actionsArchive{ID: "finalizing", StoreKey: "k", Unmounted: true,
		CandidateName: "cache-g-1796000000-000000000000000000000005",
		Volume:        storecontract.Volume{Key: "k", Handle: "volume"}}
	if err := service.persistSession(session); err != nil {
		t.Fatalf("persist: %v", err)
	}
	session.mu.Unlock()

	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// THE FIRST PASS FAILS ITS ARCHIVE'S DISCARD, so the session is cleaned up again, and
	// asks nothing more of the candidates it already gave back.
	storage.discardFailures = 1
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed succeeded though a discard failed")
	}
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	got := slices.Clone(storage.discards)
	slices.Sort(got)
	want := []string{
		"cache-g-1796000000-000000000000000000000001", "cache-g-1796000000-000000000000000000000002",
		"cache-g-1796000000-000000000000000000000005",
	}

	if !slices.Equal(got, want) {
		t.Errorf("discarded %v, want each of %v once: the unpublished, the superseded and the archive's",
			got, want)
	}

	if service.sessionOf(instance) != nil {
		t.Error("the session outlived its cleanup")
	}
}

// WHILE A PUBLICATION RUNS, ITS SESSION'S RECORD SAYS IT IS UNSETTLED: a crash inside the
// PublishCAS leaves a journal that never gives the candidate back, since the record may
// have landed. Asked of the record on disk from inside the call, for the content-addressed
// merge and for an Actions receipt.
func TestARecordSaysAPublicationIsUnsettledWhileItRuns(t *testing.T) {
	t.Parallel()

	t.Run("a content-addressed merge", func(t *testing.T) {
		t.Parallel()

		storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
		service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)

		during := false
		storage.publishHook = func() { during = recorded(t, service, `"unsettled":true`) }

		if code := putObject(t, service, token, "an object"); code != 200 {
			t.Fatalf("PUT = %d", code)
		}

		finish(t, service, instance)

		if err := service.RetryClosed(t.Context()); err != nil {
			t.Fatalf("RetryClosed: %v", err)
		}

		if storage.published != 1 || !during {
			t.Errorf("published %d, record unsettled during the call %t; want one publication, unsettled",
				storage.published, during)
		}
	})

	t.Run("a default-branch publication", func(t *testing.T) {
		t.Parallel()

		storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
		service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
		attachAndCommit(t, service, token)

		during := false
		storage.publishHook = func() { during = recorded(t, service, `"unsettled":true`) }

		endSession(t, service, instance, publishingAuthority())

		if storage.published != 1 || !during {
			t.Errorf("published %d, record unsettled during the call %t; want one publication, unsettled",
				storage.published, during)
		}
	})

	for name, tc := range map[string]struct {
		publishErr error
		unsettled  bool
	}{
		"an Actions receipt answered":             {},
		"an Actions receipt whose answer is lost": {publishErr: errors.New("rbd did not answer"), unsettled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := &namingStore{fakeCacheStore: &fakeCacheStore{publishErr: tc.publishErr}}
			service, _, instance := scopedService(t, provider.TrustTrusted, defaultBranchCache(), nil, storage)

			lease, fence, err := storage.AcquireWriter(t.Context(), "k", "holder", time.Hour)
			if err != nil {
				t.Fatalf("AcquireWriter: %v", err)
			}

			during := false
			storage.publishHook = func() { during = recorded(t, service, `"unsettled":true`) }

			session := service.sessionOf(instance)
			session.mu.Lock()
			receipt := &actionsReceipt{ID: "r", StoreKey: "k", Lease: lease, Fence: fence,
				Candidate: storecontract.Candidate{Key: "k", Generation: "next",
					Handle: "billet-cache/cache-g-1796000000-000000000000000000000001"}}
			session.receipts[receipt.ID] = receipt
			response, publishErr := service.publishActionsReceipt(t.Context(), session, receipt)
			session.mu.Unlock()

			if response != nil {
				if err := response.Body.Close(); err != nil {
					t.Fatalf("close the receipt's answer: %v", err)
				}
			}

			if (publishErr != nil) != (tc.publishErr != nil) {
				t.Fatalf("publishActionsReceipt = %v, want the store's answer %v", publishErr, tc.publishErr)
			}

			if !during || receipt.Unsettled != tc.unsettled {
				t.Errorf("unsettled during the call %t and after it %t, want true and %t", during,
					receipt.Unsettled, tc.unsettled)
			}
		})
	}
}

// A SNAPSHOT RETRIED AFTER A FAILURE GIVES BACK WHAT ITS FIRST ATTEMPT NAMED before it
// names another: the record then names only the candidate in flight, and the failed
// one is never left for the key's retention.
func TestARetriedSnapshotGivesBackItsFirstAttemptsCandidate(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{snapshotErr: errors.New("rbd did not answer")}}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	attachAndCommit(t, service, token)

	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed succeeded though the snapshot failed")
	}

	storage.snapshotErr = nil
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if len(storage.snapshotAs) != 2 || storage.published != 1 {
		t.Fatalf("snapshots %v, publications %d; want two snapshots and the second published", storage.snapshotAs,
			storage.published)
	}

	if !slices.Equal(storage.discards, storage.snapshotAs[:1]) {
		t.Errorf("discarded %v, want the first attempt's candidate %v alone", storage.discards,
			storage.snapshotAs[:1])
	}
}
