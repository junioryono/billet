package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// abandonedCandidateAge is how long after it was made a candidate no record names, and
// no session of the node that made it names, is taken as abandoned (#1523): longer than
// any Snapshot takes (a compaction is bounded at cacheCompactionLimit, ten minutes) and
// than the CAS merge or deferred publication that follows it waits (the node's
// publishWindow, thirty minutes), which is what a candidate in flight and not yet
// recorded in a session's record could be waiting on. An Actions receipt's candidate
// is in its session's record from before it was made, as every other candidate is
// since the name is written ahead, so this bound is not what keeps one.
const abandonedCandidateAge = time.Hour

// candidateJudge decides, for one round of eviction, which unrecorded generation images
// are candidates abandoned on this node. What it reads once for the round (this node's
// cache sessions and the cluster's clock) is read only when a candidate needs it.
type candidateJudge struct {
	c      *Client
	images []OrphanImage

	inSession  func(name string) bool
	sessionErr error
	read       bool

	clusterNow time.Time
	clusterErr error
	dated      bool
}

// candidateJudge is a judge over the pool's cache images, as one round listed them.
func (c *Client) candidateJudge(names []string) *candidateJudge {
	images := make([]OrphanImage, 0, len(names))

	for _, name := range names {
		if _, named, ok := cacheImageName(name); ok {
			images = append(images, OrphanImage{Name: name, Named: named})
		}
	}

	// clusterNow asks the newest-named images, so they are last.
	slices.SortStableFunc(images, func(a, b OrphanImage) int { return a.Named.Compare(b.Named) })

	// ANOTHER NODE'S CANDIDATE IS FORGOTTEN ONCE IT IS GONE, so the memory is bounded by
	// what the pool lists.
	listed := make(map[string]bool, len(names))
	for _, name := range names {
		listed[name] = true
	}

	c.evictMu.Lock()
	for name := range c.foreignCandidates {
		if !listed[name] {
			delete(c.foreignCandidates, name)
		}
	}
	c.evictMu.Unlock()

	return &candidateJudge{c: c, images: images}
}

// clusterClockReuse is how long a reading of the cluster's clock serves the candidates'
// judgements, so a sweep under the cache lock asks rbd for it at most this often.
const clusterClockReuse = 10 * time.Minute

// candidateClusterNow is clusterNow, read again at most once a clusterClockReuse. AN
// OLDER READING IS STILL A LOWER BOUND on the cluster's clock, only a lower one, so
// using it can keep a candidate a while longer and never take one sooner.
func (c *Client) candidateClusterNow(ctx context.Context, images []OrphanImage) (time.Time, error) {
	c.evictMu.Lock()
	reading, readAt := c.clusterClock, c.clusterClockAt
	c.evictMu.Unlock()

	if !reading.IsZero() && c.now().Sub(readAt) < clusterClockReuse {
		return reading, nil
	}

	reading, err := c.clusterNow(ctx, images)
	if err != nil {
		return time.Time{}, err
	}

	c.evictMu.Lock()
	c.clusterClock, c.clusterClockAt = reading, c.now()
	c.evictMu.Unlock()

	return reading, nil
}

// foreignCandidate says this process read that name records another node as its maker.
func (c *Client) foreignCandidate(name string) bool {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	return c.foreignCandidates[name]
}

// noteForeignCandidate remembers that name records another node as its maker.
func (c *Client) noteForeignCandidate(name string) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	if c.foreignCandidates == nil {
		c.foreignCandidates = map[string]bool{}
	}

	c.foreignCandidates[name] = true
}

// abandoned reports whether the generation image name, which no record of the cache
// index names, is a candidate abandoned on this node: it records this node as the one
// that mapped the writer it was cloned from (mapperKey, which a clone copies from its
// parent and Create and Clone write before they map), no cache session of this node
// names it, and the cluster made it abandonedCandidateAge ago or more, by this node's
// clock and before the newest creation the cluster reports.
//
// A SESSION'S RECORD NAMES EVERY CANDIDATE IT MAY STILL PUBLISH, written before the
// candidate is made (storecontract.NamedCandidates), so a candidate no session of the
// node that made it names is one nothing will publish: the record of a publication that
// landed is what keeps a published one. Another node's candidate, or one whose maker
// cannot be read, is never this node's to judge, and could-not-tell is never abandoned.
func (j *candidateJudge) abandoned(ctx context.Context, name string, now time.Time) (bool, error) {
	c := j.c

	if c.owner == "" {
		return false, nil
	}

	_, named, ok := cacheImageName(name)
	if !ok || now.Sub(named) < abandonedCandidateAge || c.foreignCandidate(name) {
		return false, nil
	}

	handle := c.cfg.CachePool + "/" + name

	// WHO MADE IT FIRST, which never changes, so a candidate of another node's is asked
	// about once a process, and this node's sessions are read only for one of its own.
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", handle)
	if err != nil && isNoSuchFile(err) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("read the metadata of %s: %w", handle, err)
	}

	metadata := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &metadata); err != nil || metadata == nil {
			return false, fmt.Errorf("%s did not answer with the metadata of %s as a json object", c.bin, handle)
		}
	}

	// A MAKER NOT RECORDED is not remembered: the clone copies it from its writer, and a
	// read that comes before that copy is not the image's last word.
	if maker, recorded := metadata[mapperKey]; !recorded {
		return false, nil
	} else if maker != c.owner {
		c.noteForeignCandidate(name)

		return false, nil
	}

	if !j.read {
		j.read = true

		if c.sessions == nil {
			j.sessionErr = errors.New("this client was given no way to read the node's cache sessions")
		} else {
			j.inSession, j.sessionErr = c.sessions()
			if j.sessionErr == nil && j.inSession == nil {
				j.sessionErr = errors.New("the reader returned none")
			}
		}
	}

	if j.sessionErr != nil {
		return false, fmt.Errorf("which candidates this node's cache sessions name could not be told: %w",
			j.sessionErr)
	}

	if j.inSession(name) {
		return false, nil
	}

	if !j.dated {
		j.dated = true
		j.clusterNow, j.clusterErr = c.candidateClusterNow(ctx, j.images)
	}

	if j.clusterErr != nil {
		return false, j.clusterErr
	}

	created, err := c.createdAt(ctx, handle)
	if err != nil && isNoSuchFile(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	recent, err := youngerThan(created, now, j.clusterNow, abandonedCandidateAge, "its creation")
	if err != nil {
		return false, err
	}

	return !recent, nil
}
