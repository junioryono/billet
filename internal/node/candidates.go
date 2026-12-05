package node

import (
	"context"
	"errors"
	"strings"

	storecontract "github.com/junioryono/billet/internal/store"
)

// A CANDIDATE IS NAMED IN ITS SESSION'S RECORD BEFORE IT IS MADE, AND GIVEN BACK WHEN
// ITS PUBLICATION IS GIVEN UP (#1523). On Ceph a candidate left behind keeps every
// superseded generation of its key's lineage for the key's whole retention: on the
// reference node on 2026-12-05, 22 of them, left by publications abandoned after their
// snapshot, held about 118 GiB. A store whose candidates are named ahead
// (storecontract.NamedCandidates) is asked for the name, the session's record keeps
// it, and only then is the candidate made; a store without names snapshots as before.

// snapshotNamed snapshots volume as a candidate whose name is in *name, persisted by
// persist, before it is made. A name an earlier attempt left is discarded first, unless
// a publication of it is unsettled, which the store's eviction settles.
func (s *CacheService) snapshotNamed(
	ctx context.Context, volume storecontract.Volume, name *string, unsettled *bool, persist func() error,
) (storecontract.Candidate, error) {
	named, ok := s.store.(storecontract.NamedCandidates)
	if !ok {
		return s.store.Snapshot(ctx, volume)
	}

	if *name != "" && !*unsettled {
		if err := named.DiscardCandidate(ctx, volume.Key, *name); err != nil {
			return storecontract.Candidate{}, err
		}
	}

	next, err := named.CandidateName(volume.Key)
	if err != nil {
		return storecontract.Candidate{}, err
	}

	previous, wasUnsettled := *name, *unsettled
	*name, *unsettled = next, false

	if err := persist(); err != nil {
		*name, *unsettled = previous, wasUnsettled

		return storecontract.Candidate{}, err
	}

	return named.SnapshotAs(ctx, volume, next)
}

// discardCandidate gives back the candidate *name names, made for key, whose
// publication is given up: never one whose PublishCAS is unsettled, and never a
// candidate the store's records name (DiscardCandidate keeps those). A discard that
// fails keeps the name, so the session's record keeps the candidate from eviction
// until a later pass, or the session's end, leaves it to the store.
func (s *CacheService) discardCandidate(
	ctx context.Context, key string, name *string, unsettled bool, persist func() error,
) error {
	named, ok := s.store.(storecontract.NamedCandidates)
	if !ok || *name == "" || unsettled {
		return nil
	}

	if err := named.DiscardCandidate(ctx, key, *name); err != nil {
		return err
	}

	*name = ""

	return persist()
}

// candidateNameOf is the name a candidate's handle (`pool/name`) gives it.
func candidateNameOf(handle string) string {
	return handle[strings.LastIndex(handle, "/")+1:]
}

// publicationSettled reports whether a PublishCAS that answered err left nothing that
// may still land: it answered, or refused before it wrote anything (a conflict, or the
// kill switch asked before it). Anything else, a lost answer or a cut-short command, may
// have written the candidate's record after all.
func publicationSettled(err error) bool {
	return err == nil || errors.Is(err, storecontract.ErrConflict) || errors.Is(err, errPublicationRefused)
}
