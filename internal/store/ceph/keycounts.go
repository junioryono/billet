package ceph

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// KeyGenerations is one cache key's generations in the pool, as the cache index
// records them.
type KeyGenerations struct {
	Key string
	// Generations is how many of the key's recorded generations are still images
	// in the pool. Superseded is how many of those its pointer positively no longer
	// names: a key with no pointer has superseded nothing anyone can tell.
	Generations int
	Superseded  int
	// Of the superseded, Fresh is how many were used within the superseded grace,
	// which eviction waits out, and Held how many a live active record names, which
	// eviction keeps: the index's own reasons (#1523). The rest wait for a later
	// generation of their lineage to go, each being the clone parent of the writer the
	// next one was published from, or for the sweep; SupersededReasons says which.
	Fresh int
	Held  int
	// Current is the generation the key's pointer names, "" when none does.
	Current string
	// LastUsed is the latest use any of its records gives.
	LastUsed time.Time
}

// GenerationReport is the pool's generations by key.
type GenerationReport struct {
	// Keys are most generations first.
	Keys []KeyGenerations
	// Generations is how many distinct generations the pool holds that a record
	// names: one shared by two keys counts once here and once in each key's row.
	Generations int
	// Unrecorded is how many generation images the pool holds that no record names:
	// candidates whose publication has not recorded them yet or never will. One a
	// node abandoned keeps every superseded generation of its lineage behind it until
	// eviction takes it, an hour after it was made once no session names it (#1523).
	Unrecorded int
	// Unreadable is how many pointer and generation records could not be read, so
	// how far the counts may fall short.
	Unreadable int
}

// KeyGenerations counts each key's generations from the cache index and the pool's
// listing: two commands whatever the pool holds, neither taking the cache lock.
//
// SAID BEFORE CEPH SAYS IT. On 2026-11-07 one key held 845 generations and most of a
// full pool (#799); eviction now bounds that, and this is how an operator sees a key
// that eviction cannot keep up with, or whose generations something still pins.
//
// A record whose image is gone is not counted: eviction removes the image before
// its record, and an interrupted pass leaves the record for the next. A record that
// cannot be read is counted as unreadable, never as nothing.
func (c *Client) KeyGenerations(ctx context.Context) (GenerationReport, error) {
	return c.keyGenerationsAt(ctx, c.now())
}

func (c *Client) keyGenerationsAt(ctx context.Context, now time.Time) (GenerationReport, error) {
	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return GenerationReport{}, err
	}

	images, err := c.cacheImages(ctx)
	if err != nil {
		return GenerationReport{}, err
	}

	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[c.cfg.CachePool+"/"+name] = true
	}

	var report GenerationReport

	current := map[string]string{}
	byKey := map[string]*KeyGenerations{}
	handles := map[string]map[string]bool{}
	all := map[string]bool{}
	held := map[string]bool{}
	used := map[string]time.Time{}

	entry := func(key string) *KeyGenerations {
		if byKey[key] == nil {
			byKey[key] = &KeyGenerations{Key: key}
			handles[key] = map[string]bool{}
		}

		return byKey[key]
	}

	for name, value := range metadata {
		pointer := strings.HasPrefix(name, cacheMetaPrefix+"pointer.")
		generation := strings.HasPrefix(name, cacheMetaPrefix+"generation.")

		if strings.HasPrefix(name, cacheMetaPrefix+"active.") {
			var active cacheActive
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Handle] = true
			}

			continue
		}

		if !pointer && !generation {
			continue
		}

		var record cachePointer
		if json.Unmarshal([]byte(value), &record) != nil || record.Key == "" || record.Handle == "" {
			report.Unreadable++

			continue
		}

		if record.UsedAt.After(used[record.Handle]) {
			used[record.Handle] = record.UsedAt
		}

		e := entry(record.Key)
		if record.UsedAt.After(e.LastUsed) {
			e.LastUsed = record.UsedAt
		}

		if pointer {
			current[record.Key] = record.Handle

			continue
		}

		if present[record.Handle] {
			handles[record.Key][record.Handle] = true
			all[record.Handle] = true
		}
	}

	// UNRECORDED AS EVICTION READS IT: no text of the index names it, an active record or
	// a record that does not decode included.
	var text strings.Builder
	for key, value := range metadata {
		text.WriteString(key + " " + value + "\n")
	}

	index := text.String()

	for _, name := range images {
		if kind, _, ok := cacheImageName(name); ok && kind == "g" && !strings.Contains(index, name) {
			report.Unrecorded++
		}
	}

	report.Generations = len(all)
	report.Keys = make([]KeyGenerations, 0, len(byKey))

	for key, e := range byKey {
		e.Current = current[key]
		e.Generations = len(handles[key])

		// SUPERSEDED ONLY ON A POSITIVE READING, as eviction reads it: the key's
		// pointer names another generation. A first publication stopped between its
		// generation record and its pointer has superseded nothing.
		if e.Current != "" {
			for handle := range handles[key] {
				if handle == e.Current {
					continue
				}

				e.Superseded++

				switch {
				case held[handle]:
					e.Held++
				case now.Sub(used[handle]) < supersededGrace:
					e.Fresh++
				}
			}
		}

		if e.Generations > 0 || e.Current != "" {
			report.Keys = append(report.Keys, *e)
		}
	}

	slices.SortFunc(report.Keys, func(a, b KeyGenerations) int {
		if n := cmp.Compare(b.Generations, a.Generations); n != 0 {
			return n
		}

		return cmp.Compare(a.Key, b.Key)
	})

	return report, nil
}

// SupersededReason is why a superseded generation is still in the pool.
type SupersededReason string

// The reasons, from the index first and then from rbd. A reason that cannot be read is
// ReasonUnread, never one that says the generation could go.
const (
	ReasonHeld     SupersededReason = "held by a job's active record"
	ReasonOtherKey SupersededReason = "kept by another key"
	ReasonFresh    SupersededReason = "used within the superseded grace"
	ReasonMapped   SupersededReason = "mapped on this host"
	ReasonClone    SupersededReason = "read by a clone"
	ReasonSweep    SupersededReason = "nothing holds it; the next sweep takes it"
	ReasonUnread   SupersededReason = "could not tell"
	// ReasonGone is a generation whose image is no longer in the pool, which a report
	// leaves out: eviction removes the image before its record.
	ReasonGone SupersededReason = "gone"
)

// GenerationReason is one superseded generation of a key and why it is kept.
type GenerationReason struct {
	Handle string
	Reason SupersededReason
	// Detail is what holds it: the clone that reads it, and whether that clone is in
	// the trash, a retired writer waiting for the generation published from it to go;
	// or why rbd could not tell.
	Detail string
}

// SupersededReasons says why each superseded generation of key is still in the pool:
// the index's reasons, then this host's mappings, then the clones that read each of its
// snapshots (`rbd children --all`, the trash included). Asked of one key, since it costs
// a few rbd commands a generation.
func (c *Client) SupersededReasons(ctx context.Context, key string) ([]GenerationReason, error) {
	if err := checkCacheKey(key); err != nil {
		return nil, err
	}

	now := c.now()

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return nil, err
	}

	held := map[string]bool{}
	// pointers is each key's current generation; recordedBy the keys whose records name
	// each generation, which eviction asks every one of.
	pointers := map[string]string{}
	recordedBy := map[string][]string{}
	unreadable := 0

	var handles []string

	for name, value := range metadata {
		pointer := strings.HasPrefix(name, cacheMetaPrefix+"pointer.")

		switch {
		case strings.HasPrefix(name, cacheMetaPrefix+"active."):
			var active cacheActive
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Handle] = true
			}
		case pointer, strings.HasPrefix(name, cacheMetaPrefix+"generation."):
			var record cachePointer
			if json.Unmarshal([]byte(value), &record) != nil || record.Key == "" || record.Handle == "" {
				// ONE OF THIS KEY'S OWN RECORDS UNREAD IS COULD-NOT-TELL, never a key with
				// nothing superseded.
				if name == pointerKey(key) || strings.HasPrefix(name, cacheMetaPrefix+"generation."+cacheDigest(key)+".") {
					unreadable++
				}

				continue
			}

			if pointer {
				pointers[record.Key] = record.Handle

				continue
			}

			recordedBy[record.Handle] = append(recordedBy[record.Handle], record.Key)
			if record.Key != key {
				continue
			}

			handles = append(handles, record.Handle)
		}
	}

	if unreadable > 0 {
		return nil, fmt.Errorf("ceph: %d of %s's index records could not be read, so what keeps its generations "+
			"cannot be told", unreadable, key)
	}

	current := pointers[key]
	if current == "" {
		return nil, nil
	}

	// ANOTHER KEY KEEPS IT, as eviction reads it, when that key's pointer names it or that
	// key has no pointer at all.
	keptByAnother := func(handle string) string {
		for other, at := range pointers {
			if other != key && at == handle {
				return "the current generation of " + other
			}
		}

		for _, other := range recordedBy[handle] {
			if _, ok := pointers[other]; !ok {
				return "recorded by " + other + ", which has no pointer"
			}
		}

		return ""
	}

	slices.Sort(handles)
	handles = slices.Compact(handles)

	var reasons []GenerationReason

	// ONLY WHAT THE POOL STILL LISTS: eviction removes an image before its record, and a
	// record that outlived its image keeps nothing.
	images, err := c.cacheImages(ctx)
	if err != nil {
		return nil, err
	}

	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[c.cfg.CachePool+"/"+name] = true
	}

	for _, handle := range handles {
		if handle == current || !present[handle] {
			continue
		}

		reason := GenerationReason{Handle: handle}

		other := keptByAnother(handle)

		switch {
		case held[handle]:
			reason.Reason = ReasonHeld
		case other != "":
			reason.Reason, reason.Detail = ReasonOtherKey, other
		default:
			reason.Reason, reason.Detail = c.supersededUse(ctx, handle, now)
		}

		if reason.Reason != ReasonGone {
			reasons = append(reasons, reason)
		}
	}

	return reasons, nil
}

// supersededUse judges a superseded generation nothing in the index holds as eviction
// does (evictGeneration): fresh by the image's own use, or its name's time where it
// records none, never the index's; a use it cannot date is could-not-tell, which
// eviction keeps too; and past the grace, what rbd says keeps it.
func (c *Client) supersededUse(ctx context.Context, handle string, now time.Time) (SupersededReason, string) {
	_, name, _ := strings.Cut(handle, "/")
	usedAt, dated := cacheTimeFromName(name)

	value, found, err := c.metaGet(ctx, handle, cacheMetaPrefix+"used_at")
	if err != nil {
		return ReasonUnread, err.Error()
	}

	if found {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, value); parseErr == nil {
			usedAt, dated = parsed, true
		}
	}

	switch {
	case !dated:
		return ReasonUnread, "when it was last used cannot be told"
	case now.Sub(usedAt) < supersededGrace:
		return ReasonFresh, ""
	default:
		return c.supersededHold(ctx, handle)
	}
}

// supersededHold asks rbd what keeps a superseded generation nothing in the index
// holds.
func (c *Client) supersededHold(ctx context.Context, handle string) (SupersededReason, string) {
	_, name, _ := strings.Cut(handle, "/")

	mapped, err := c.mappedDevices(ctx, name)
	if err != nil {
		return ReasonUnread, err.Error()
	}

	if len(mapped) > 0 {
		return ReasonMapped, strings.Join(mapped, ", ")
	}

	out, err := c.rbdCmd(ctx, true, "snap", "ls", "--all", handle)
	if err != nil && isNoSuchFile(err) {
		return ReasonGone, ""
	}

	if err != nil {
		return ReasonUnread, err.Error()
	}

	var snapshots []struct {
		ID *uint64 `json:"id"`
	}
	if err := json.Unmarshal(out, &snapshots); err != nil || snapshots == nil {
		return ReasonUnread, "rbd did not list its snapshots as json"
	}

	for _, snapshot := range snapshots {
		if snapshot.ID == nil {
			return ReasonUnread, "rbd listed a snapshot without its id"
		}

		out, err := c.rbdCmd(ctx, true, "children", "--all", handle, "--snap-id",
			strconv.FormatUint(*snapshot.ID, 10))
		if err != nil {
			// GONE BETWEEN THE TWO READS only as the pool's own listing says.
			if isNoSuchFile(err) {
				if listed, listErr := c.cacheImages(ctx); listErr == nil &&
					!slices.Contains(listed, strings.TrimPrefix(handle, c.cfg.CachePool+"/")) {
					return ReasonGone, ""
				}
			}

			return ReasonUnread, err.Error()
		}

		var children []struct {
			Image string `json:"image"`
			Trash bool   `json:"trash"`
		}
		if err := json.Unmarshal(out, &children); err != nil || children == nil {
			return ReasonUnread, "rbd did not list its clones as json"
		}

		if len(children) > 0 {
			where := ""
			if children[0].Trash {
				where = " (in the trash)"
			}

			return ReasonClone, children[0].Image + where
		}
	}

	return ReasonSweep, ""
}
