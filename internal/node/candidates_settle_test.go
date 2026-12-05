package node

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// failingDiscards is namingStore whose first failures discards fail.
type failingDiscards struct {
	*namingStore

	failures int
}

func (s *failingDiscards) DiscardCandidate(ctx context.Context, key, name string) error {
	err := s.namingStore.DiscardCandidate(ctx, key, name)
	if s.failures > 0 {
		s.failures--

		return errors.New("the cache lock was not taken")
	}

	return err
}

// AN INLINE COMMIT'S RECORD SAYS ITS PUBLICATION IS UNSETTLED WHILE IT RUNS, so a crash
// inside it leaves a candidate no restart gives back.
func TestAnInlineCommitsRecordSaysItsPublicationIsUnsettledWhileItRuns(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, token := namingCacheService(t, storage)

	during := false
	storage.publishHook = func() { during = recorded(t, service, `"unsettled":true`) }

	attachSticky(t, service, token, "acme/api/npm", "")
	if committed := cacheRequest(t, service, token, "/v1/volumes/0/commit", nil); committed.Code != 200 {
		t.Fatalf("commit = %d %s", committed.Code, committed.Body.String())
	}

	if storage.published != 1 || !during {
		t.Errorf("published %d, unsettled on disk during the call %t; want one publication, unsettled",
			storage.published, during)
	}
}

// A GIVING BACK THAT FAILS WHEN A DEFERRED PUBLICATION IS ABANDONED IS HELD ON THE SESSION,
// whose cleanup asks again once every writer is released: the slot that named the
// candidate is let go of in the same pass.
func TestAFailedGivingBackIsAskedAgainByTheSessionsCleanup(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	attachAndCommit(t, service, token)

	// THE ABANDONMENT IS ON RECORD BEFORE ITS CANDIDATE IS GIVEN BACK, so no restart
	// retries a candidate already gone: no record still calls the publication snapshotted.
	abandonedFirst := false
	storage.atDiscard = func(string) { abandonedFirst = !recorded(t, service, `"phase":"snapshotted"`) }

	// ALLOWED FOR THE SNAPSHOT, BLOCKED ONCE THE WRITER IS TAKEN.
	policy := &switchAfter{allowed: 1}
	service.SetCachePolicy(policy)
	endSession(t, service, instance, publishingAuthority())

	if len(storage.snapshotAs) != 1 {
		t.Fatalf("snapshots %v, want one", storage.snapshotAs)
	}

	if got := policy.asked.Load(); got != 2 {
		t.Fatalf("the kill switch was asked %d times, want before the snapshot and once the writer was taken", got)
	}

	if !slices.Equal(storage.discards, storage.snapshotAs) || !abandonedFirst {
		t.Errorf("discards %v, abandonment on record first %t; want %v given back once, after its abandonment",
			storage.discards, abandonedFirst, storage.snapshotAs)
	}
}

// AN EARLIER CANDIDATE WHOSE PUBLICATION IS UNSETTLED IS NEVER REPLACED: its name is what
// keeps it from eviction while a late record of it may still land.
func TestASnapshotNeverReplacesAnUnsettledCandidate(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, _ := namingCacheService(t, storage)
	session := service.sessionOf("billet-one")

	name, unsettled := "cache-g-1796000000-000000000000000000000001", true
	session.mu.Lock()
	_, err := service.snapshotNamed(t.Context(), session, storecontract.Volume{Key: "k", Handle: "volume"}, &name,
		&unsettled)
	session.mu.Unlock()

	if err == nil || !strings.Contains(err.Error(), "an earlier candidate's publication is unsettled") ||
		len(storage.snapshotAs) != 0 || len(storage.discards) != 0 || len(session.candidates) != 0 ||
		name != "cache-g-1796000000-000000000000000000000001" || !unsettled {
		t.Errorf("snapshotNamed = %v, snapshots %v, discards %v, name %q unsettled %t; want it refused and "+
			"the unsettled name kept", err, storage.snapshotAs, storage.discards, name, unsettled)
	}
}

// A CUSTODY RECORD WHOSE HELD CANDIDATES CANNOT BE READ REFUSES THE SERVICE'S START, as
// every other malformed record does, rather than a cleanup that would stop on it.
func TestARecordWithAnUnreadableHeldCandidateIsRefused(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]string{"none at all": `null`, "no key": `{"key":" ","name":"x"}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			service, _, _ := scopedServiceIn(t, dir, provider.TrustTrusted, defaultBranchCache(), &fakeCacheStore{})

			entries, err := os.ReadDir(service.stateDir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("records %v, %v; want one", entries, err)
			}

			path := filepath.Join(service.stateDir, entries[0].Name())
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read the record: %v", err)
			}

			held := `"candidates":[` + held + `]`
			body = bytes.Replace(body, []byte(`{"token"`), []byte(`{`+held+`,"token"`), 1)
			if !bytes.Contains(body, []byte(held)) {
				t.Fatalf("the record was not changed: %s", body)
			}

			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatalf("write the record: %v", err)
			}

			_, err = NewCacheService("http://172.20.0.1:7718", "test-deployment", dir, &fakeCacheStore{},
				&fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), "invalid cache candidate") {
				t.Errorf("NewCacheService = %v, want the held candidate refused", err)
			}
		})
	}
}
