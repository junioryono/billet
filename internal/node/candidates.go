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
// GIVEN BACK BY THE SESSION'S CLEANUP ALONE, after every writer is released and under a
// bound of its own: a publication that gives its candidate up holds its name on the
// session (holdName), so no publication, and no guest's request, waits on the store's
// cache lock for it.
//
// UNSETTLED IS STICKY: it is set before every PublishCAS and put back as it was by an
// answer that says that call wrote nothing, so a later refusal never clears what an
// earlier unanswered call may have left. A candidate whose publication is unsettled is
// never given back by the node; the session's record names it until the session ends,
// and the store's eviction takes it once no session names it.

// heldCandidate is a candidate the session holds for its cleanup to give back: one an
// inline commit made, once its slot no longer holds the volume it was made from, and
// one any publication gave up.
type heldCandidate struct {
	Key       string `json:"key"`
	Name      string `json:"name,omitempty"`
	Unsettled bool   `json:"unsettled,omitempty"`
}

// snapshotNamed snapshots volume as a candidate whose name is in *name, written to the
// session's record before it is made. A name an earlier attempt left is held on the
// session in the same write, for its cleanup to give back; one whose publication is
// unsettled refuses the snapshot, since no caller snapshots again after an unanswered
// publication and its name must stay where it is.
func (s *CacheService) snapshotNamed(
	ctx context.Context, session *cacheSession, volume storecontract.Volume, name *string, unsettled *bool,
) (storecontract.Candidate, error) {
	named, ok := s.store.(storecontract.NamedCandidates)
	if !ok {
		return s.store.Snapshot(ctx, volume)
	}

	if *name != "" && *unsettled {
		return storecontract.Candidate{}, errors.New("an earlier candidate's publication is unsettled, so no " +
			"other is made in its place")
	}

	next, err := named.CandidateName(volume.Key)
	if err != nil {
		return storecontract.Candidate{}, err
	}

	candidates, previous, wasUnsettled := session.candidates, *name, *unsettled
	if previous != "" {
		session.candidates = append(slices.Clip(session.candidates), &heldCandidate{Key: volume.Key, Name: previous})
	}

	*name, *unsettled = next, false

	if err := s.persistSession(session); err != nil {
		session.candidates, *name, *unsettled = candidates, previous, wasUnsettled

		return storecontract.Candidate{}, err
	}

	return named.SnapshotAs(ctx, volume, next)
}

// holdName moves the name of a candidate whose publication was given up from the
// record that named it, which this pass lets go of, to the session's held candidates,
// with its unsettled mark: the session's cleanup gives back a settled one.
func (s *CacheService) holdName(session *cacheSession, key string, name *string, unsettled bool) {
	if *name == "" {
		return
	}

	session.candidates = append(session.candidates, &heldCandidate{Key: key, Name: *name, Unsettled: unsettled})
	*name = ""

	if err := s.persistSession(session); err != nil {
		s.log.Warn("could not record a cache candidate to give back; the store's eviction takes it once no "+
			"session names it", "instance", session.instance, "key", key, "error", err)
	}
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

// holdCandidate starts holding a candidate of key on session, its name to come.
func holdCandidate(session *cacheSession, key string) *heldCandidate {
	held := &heldCandidate{Key: key}
	session.candidates = append(session.candidates, held)

	return held
}

// giveBack gives back a held candidate, unless its publication is unsettled, and stops
// holding it once it is gone or was never named; a discard that fails is said and kept
// held, asked again only if the session has a next cleanup pass, and otherwise left to
// the store's eviction. Only the session's cleanup calls it.
func (s *CacheService) giveBack(ctx context.Context, session *cacheSession, held *heldCandidate) {
	persist := func() error { return s.persistSession(session) }
	if err := s.discardCandidate(ctx, held.Key, &held.Name, held.Unsettled, persist); err != nil {
		s.log.Warn("could not give back a cache candidate whose publication was given up; the store's eviction "+
			"takes it once this session has ended", "instance", session.instance, "key", held.Key, "error", err)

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
