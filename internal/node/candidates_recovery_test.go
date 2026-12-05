package node

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// A CONTENT-ADDRESSED PUBLICATION FOUND ABANDONED WITH ITS CANDIDATE STILL NAMED GIVES IT
// BACK: a crash between the abandonment's record and its giving back leaves exactly that.
func TestAnAbandonedCASJournalStillNamingItsCandidateGivesItBack(t *testing.T) {
	t.Parallel()

	const name = "cache-g-1796000000-000000000000000000000009"

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{}}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)

	if code := putObject(t, service, token, "an object"); code != 200 {
		t.Fatalf("PUT = %d", code)
	}

	finish(t, service, instance)

	session := service.sessionOf(instance)
	session.mu.Lock()
	hv := session.hosts[config.CacheGo]
	if hv == nil {
		session.mu.Unlock()
		t.Fatal("the session holds no Go cache volume")
	}
	hv.Journal = &publishJournal{Phase: phaseAbandoned, CandidateName: name}
	if err := service.persistSession(session); err != nil {
		t.Fatalf("persist: %v", err)
	}
	session.mu.Unlock()

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if !slices.Equal(storage.discards, []string{name}) || len(storage.snapshotAs) != 0 {
		t.Errorf("discarded %v and snapshotted %v, want %s given back and nothing snapshotted", storage.discards,
			storage.snapshotAs, name)
	}
}
