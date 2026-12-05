package node

import (
	"context"
	"errors"
	"slices"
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
//
// UNSETTLED IS STICKY: it is set before every PublishCAS and put back as it was by an
// answer that says that call wrote nothing, so a later refusal never clears what an
// earlier unanswered call may have left. A candidate whose publication is unsettled is
// never given back by the node; the store's eviction takes it once no session names it.

// heldCandidate is a candidate an inline commit named, once its slot no longer holds
// the volume it was made from: what the session's record keeps until the candidate is
// published or given back.
type heldCandidate struct {
	Key       string `json:"key"`
	Name      string `json:"name,omitempty"`
	Unsettled bool   `json:"unsettled,omitempty"`
}

// snapshotNamed snapshots volume as a candidate whose name is in *name, persisted by
// persist, before it is made. A name an earlier attempt left is given back first,
// unless a publication of it is unsettled; one that cannot be given back now is said
// and left to the store's eviction, never a reason to lose this publication.
func (s *CacheService) snapshotNamed(
	ctx context.Context, volume storecontract.Volume, name *string, unsettled *bool, persist func() error,
) (storecontract.Candidate, error) {
	named, ok := s.store.(storecontract.NamedCandidates)
	if !ok {
		return s.store.Snapshot(ctx, volume)
	}

	// AN EARLIER NAME WHOSE PUBLICATION IS UNSETTLED IS NEVER DROPPED from the record
	// that keeps it from eviction: no caller snapshots again after an unanswered
	// publication, and one that would is refused.
	if *name != "" && *unsettled {
		return storecontract.Candidate{}, errors.New("an earlier candidate's publication is unsettled, so no " +
			"other is made in its place")
	}

	if *name != "" {
		if err := named.DiscardCandidate(ctx, volume.Key, *name); err != nil {
			s.log.Warn("could not give back an earlier attempt's cache candidate; the store's eviction takes it "+
				"once no session names it", "key", volume.Key, "candidate", *name, "error", err)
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

// unsettle marks *unsettled before a PublishCAS, persisted, and answers what it was,
// for settle to put back.
func unsettle(unsettled *bool, persist func() error) (bool, error) {
	was := *unsettled
	*unsettled = true

	if err := persist(); err != nil {
		*unsettled = was

		return was, err
	}

	return was, nil
}

// settle puts *unsettled back as it was before a PublishCAS that answered err, when
// err says that call wrote nothing; any other answer leaves it marked.
func settle(unsettled *bool, was bool, err error) {
	if publicationSettled(err) {
		*unsettled = was
	}
}

// giveBackOrHold gives back the candidate *name names, made for key, whose publication
// was given up, unless it is unsettled; one that cannot be given back now is held on
// the session, whose cleanup asks again, since the slot or volume that named it is let
// go of with this pass.
func (s *CacheService) giveBackOrHold(
	ctx context.Context, session *cacheSession, key string, name *string, unsettled bool,
) {
	persist := func() error { return s.persistSession(session) }

	err := s.discardCandidate(ctx, key, name, unsettled, persist)
	if err == nil {
		return
	}

	s.log.Warn("could not give back the candidate of an abandoned cache publication; the session's cleanup asks "+
		"again", "instance", session.instance, "key", key, "error", err)

	session.candidates = append(session.candidates, &heldCandidate{Key: key, Name: *name})
	*name = ""

	if err := persist(); err != nil {
		s.log.Warn("could not record a cache candidate to give back; the store's eviction takes it once no "+
			"session names it", "instance", session.instance, "key", key, "error", err)
	}
}

// holdCandidate starts holding a candidate of key on session, its name to come.
func holdCandidate(session *cacheSession, key string) *heldCandidate {
	held := &heldCandidate{Key: key}
	session.candidates = append(session.candidates, held)

	return held
}

// giveBack gives back a held candidate, unless its publication is unsettled, and stops
// holding it once it is gone or was never named; a discard that fails is said and keeps
// it for the session's cleanup.
func (s *CacheService) giveBack(ctx context.Context, session *cacheSession, held *heldCandidate) {
	persist := func() error { return s.persistSession(session) }
	if err := s.discardCandidate(ctx, held.Key, &held.Name, held.Unsettled, persist); err != nil {
		s.log.Warn("could not give back a cache candidate whose publication was given up; the session's cleanup "+
			"asks again", "instance", session.instance, "key", held.Key, "error", err)

		return
	}

	if held.Name == "" {
		s.forgetCandidate(session, held)
	}
}

// forgetCandidate stops holding held, persisted; a record that cannot be written keeps
// naming it, which only keeps it from eviction until the session ends.
func (s *CacheService) forgetCandidate(session *cacheSession, held *heldCandidate) {
	session.candidates = slices.DeleteFunc(session.candidates, func(c *heldCandidate) bool { return c == held })

	if err := s.persistSession(session); err != nil {
		s.log.Warn("could not record a settled cache candidate", "instance", session.instance, "error", err)
	}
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
