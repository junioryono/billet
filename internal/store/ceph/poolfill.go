package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// WithPoolFillPercent sets the cache pool's fill, in percent of Ceph's percent_used, past
// which pressure evicts (#1524); zero or anything outside 1 to 100 leaves pressureFill.
func WithPoolFillPercent(percent int) Option {
	return func(c *Client) {
		if percent >= 1 && percent <= 100 {
			c.poolFill = float64(percent) / 100
		}
	}
}

// fillTarget is the fill this client evicts past: its configured one, else pressureFill.
func (c *Client) fillTarget() float64 {
	if c.poolFill > 0 {
		return c.poolFill
	}

	return pressureFill
}

// PoolReading is what Ceph says of the cache pool at one moment.
type PoolReading struct {
	// Fill is the cache pool's percent_used, 0 to 1.
	Fill float64
	// Stored is the bytes the pool's images hold, before replication, when StoredRead
	// says `ceph df` gave them.
	Stored     uint64
	StoredRead bool
	// Ceiling is the fill at which the fullest OSD the pool maps to would reach Ceph's
	// nearfull ratio, were the pool alone to grow, zero when that OSD is past it
	// already; it counts only when CeilingRead says it was read, and CeilingUnread
	// says why it was not.
	Ceiling       float64
	CeilingRead   bool
	CeilingUnread error
}

// cephDF is the part of `ceph df --format json` a reading uses.
type cephDF struct {
	Stats struct {
		TotalBytes *uint64 `json:"total_bytes"`
	} `json:"stats"`
	StatsByClass map[string]json.RawMessage `json:"stats_by_class"`
	Pools        []cephDFPool               `json:"pools"`
}

// cephDFPool is one pool of `ceph df`.
type cephDFPool struct {
	Name  string `json:"name"`
	Stats struct {
		PercentUsed *float64 `json:"percent_used"`
		Stored      *uint64  `json:"stored"`
		BytesUsed   *uint64  `json:"bytes_used"`
		MaxAvail    *uint64  `json:"max_avail"`
	} `json:"stats"`
}

// cephOSDDump is the part of `ceph osd dump --format json` a ceiling uses.
type cephOSDDump struct {
	FullRatio     *float64       `json:"full_ratio"`
	NearfullRatio *float64       `json:"nearfull_ratio"`
	Pools         []cephDumpPool `json:"pools"`
}

// cephOSDTree is the part of `ceph osd tree --format json` a ceiling uses: each OSD's
// CRUSH weight, its reweight (zero when it is out) and whether it is up.
type cephOSDTree struct {
	Nodes []struct {
		ID          int      `json:"id"`
		Type        string   `json:"type"`
		CrushWeight *float64 `json:"crush_weight"`
		Reweight    *float64 `json:"reweight"`
		Status      string   `json:"status"`
	} `json:"nodes"`
}

// cephOSDMetadata is one OSD of `ceph osd metadata --format json`, its device's size in
// bytes as a decimal string.
type cephOSDMetadata struct {
	ID       int    `json:"id"`
	BdevSize string `json:"bluestore_bdev_size"`
}

// weightAgreement is how far apart two OSDs' CRUSH weights per byte may be before the
// ceiling is could-not-tell: Ceph's default weight is the device's size in TiB, and the
// reference cluster's matched it exactly (2026-12-05).
const weightAgreement = 0.01

// cephDumpPool is one pool of `ceph osd dump`.
type cephDumpPool struct {
	Name string `json:"pool_name"`
	Type *int   `json:"type"`
	Size *int   `json:"size"`
}

// cephReplicatedPool is `ceph osd dump`'s type of a replicated pool; an erasure-coded
// one's size is k+m, which the ceiling's raw room cannot be worked from.
const cephReplicatedPool = 1

// PoolFill reads the cache pool's fill and the ceiling Ceph's nearfull puts on it.
func (c *Client) PoolFill(ctx context.Context) (PoolReading, error) {
	out, err := c.cephCmd(ctx, true, "df")
	if err != nil {
		return PoolReading{}, fmt.Errorf("ceph: read how full the cache pool is: %w", err)
	}

	var df cephDF
	if err := json.Unmarshal(out, &df); err != nil {
		return PoolReading{}, fmt.Errorf("ceph: %s did not describe the pools as json; is it the ceph command?", c.ceph)
	}

	i := slices.IndexFunc(df.Pools, func(p cephDFPool) bool { return p.Name == c.cfg.CachePool })
	if i < 0 {
		return PoolReading{}, fmt.Errorf("ceph: `ceph df` does not list pool %s", c.cfg.CachePool)
	}

	pool := df.Pools[i].Stats
	if pool.PercentUsed == nil || *pool.PercentUsed < 0 || *pool.PercentUsed > 1 {
		return PoolReading{}, fmt.Errorf("ceph: `ceph df` gave pool %s no fill between 0 and 1", c.cfg.CachePool)
	}

	reading := PoolReading{Fill: *pool.PercentUsed}
	if pool.Stored != nil {
		reading.Stored, reading.StoredRead = *pool.Stored, true
	}

	reading.Ceiling, reading.CeilingUnread = c.poolCeiling(ctx, df, i)
	if reading.CeilingRead = reading.CeilingUnread == nil; !reading.CeilingRead {
		reading.Ceiling = 0
	}

	return reading, nil
}

// fillAgreement is how far the fill this arithmetic computes from `ceph df`'s bytes may
// be from the percent_used it gives, before the ceiling is could-not-tell: a Ceph that
// computes either differently is not the one this was measured on.
const fillAgreement = 0.001

// poolCeiling is the fill at which the fullest OSD the cache pool maps to would reach
// the nearfull ratio, were the pool alone to grow.
//
// MEASURED ON THE REFERENCE CLUSTER ON 2026-12-05 (Ceph 19, two OSDs of one class and
// CRUSH weights equal to their sizes, one rule for every pool). A pool's max_avail times
// its size, its raw room, was the same for every pool, 3,342,066,515,968 bytes; its
// percent_used was bytes_used / (bytes_used + raw room) to 1e-9; and the fullest OSD's
// utilization was the full ratio less raw room over the cluster's total bytes: 0.532
// predicted, 0.531 from an admin's `ceph osd df` 33 s later. The node's own identity
// is refused `ceph osd df` (it needs mgr caps; EACCES, the same day), so the ceiling
// is worked from `ceph df` and `ceph osd dump`. Growth of the pool alone takes from its raw
// room byte for byte, so at nearfull the room left is (full - nearfull) of the total
// and what the pool uses is the rest of what it uses and has room for now.
//
// THE ROOM IS THE TOTAL'S SHARE OF THE FULLEST OSD only while each OSD's share of the
// data is its share of the bytes, so it is checked from what the node's identity may
// read (measured the same day): `ceph osd tree`'s CRUSH weights proportional to `ceph
// osd metadata`'s device sizes (Ceph's default, a weight of the size in TiB, and the
// reference cluster's to the byte), every OSD in at a reweight of 1, since `ceph osd
// reweight-by-utilization` lowers the fullest OSD's and would put the ceiling too high,
// and every OSD in up, since a down one's statistics are stale and its recovery to
// come is counted nowhere. Not exactly one device class, an erasure-coded pool, any of
// those, or a fill this arithmetic does not reproduce, is could-not-tell.
func (c *Client) poolCeiling(ctx context.Context, df cephDF, i int) (float64, error) {
	pool := df.Pools[i].Stats
	if pool.BytesUsed == nil || pool.MaxAvail == nil || df.Stats.TotalBytes == nil || *df.Stats.TotalBytes == 0 {
		return 0, errors.New("`ceph df` gave no total, used or available bytes to compute it from")
	}

	if len(df.StatsByClass) != 1 {
		return 0, fmt.Errorf("`ceph df` names %d device classes, and the ceiling is worked for one",
			len(df.StatsByClass))
	}

	out, err := c.cephCmd(ctx, true, "osd", "dump")
	if err != nil {
		return 0, fmt.Errorf("could not read the cluster's ratios: %w", err)
	}

	var dump cephOSDDump
	if err := json.Unmarshal(out, &dump); err != nil {
		return 0, errors.New("`ceph osd dump` did not answer as json")
	}

	j := slices.IndexFunc(dump.Pools, func(p cephDumpPool) bool { return p.Name == c.cfg.CachePool })
	if j < 0 || dump.Pools[j].Size == nil || *dump.Pools[j].Size < 1 {
		return 0, fmt.Errorf("`ceph osd dump` gives pool %s no size", c.cfg.CachePool)
	}

	if dump.Pools[j].Type == nil || *dump.Pools[j].Type != cephReplicatedPool {
		return 0, fmt.Errorf("`ceph osd dump` does not say pool %s is replicated", c.cfg.CachePool)
	}

	counted, err := c.osdsShareByBytes(ctx)
	if err != nil {
		return 0, err
	}

	// THE TOTAL IS THE OSDS THE RULE SPREADS OVER: on the reference cluster the in OSDs'
	// devices summed to `ceph df`'s total to the byte, and an OSD whose bytes are counted
	// apart from its device's (a dedicated DB device's) would not. An OSD under a second
	// root is in both and is osdsShareByBytes' to refuse.
	if total := float64(*df.Stats.TotalBytes); math.Abs(counted-total) > total*weightAgreement {
		return 0, errors.New("the OSDs that take data do not hold `ceph df`'s total bytes")
	}

	if err := c.placementSettled(ctx); err != nil {
		return 0, err
	}

	if dump.FullRatio == nil || dump.NearfullRatio == nil ||
		!(*dump.NearfullRatio > 0 && *dump.NearfullRatio < *dump.FullRatio && *dump.FullRatio <= 1) {
		return 0, errors.New("`ceph osd dump` gives no nearfull ratio below a full ratio of at most 1")
	}

	used := float64(*pool.BytesUsed)
	room := float64(*pool.MaxAvail) * float64(*dump.Pools[j].Size)
	total := float64(*df.Stats.TotalBytes)

	// ONE RULE OVER EVERY OSD THE TOTAL COUNTS, as measured: a pool whose rule maps to
	// fewer, or a quota that caps its room, gives it a room the others do not have.
	for _, other := range df.Pools {
		k := slices.IndexFunc(dump.Pools, func(p cephDumpPool) bool { return p.Name == other.Name })
		if other.Stats.MaxAvail == nil || k < 0 || dump.Pools[k].Size == nil ||
			math.Abs(float64(*other.Stats.MaxAvail)*float64(*dump.Pools[k].Size)-room) > room*weightAgreement {
			return 0, fmt.Errorf("pool %s's room is not pool %s's, so they are not on one rule over every OSD",
				other.Name, c.cfg.CachePool)
		}
	}

	if used+room <= 0 || math.Abs(used/(used+room)-*pool.PercentUsed) > fillAgreement {
		return 0, fmt.Errorf("`ceph df`'s bytes do not give pool %s the fill it reports", c.cfg.CachePool)
	}

	roomAtNearfull := (*dump.FullRatio - *dump.NearfullRatio) * total
	usedAtNearfull := used + room - roomAtNearfull

	// PAST NEARFULL ALREADY: everything pressure may take, from any fill.
	if usedAtNearfull <= 0 {
		return 0, nil
	}

	return usedAtNearfull / (usedAtNearfull + roomAtNearfull), nil
}

// osdsShareByBytes says every OSD in takes data in proportion to its bytes: up, at a
// reweight of 1, its CRUSH weight per byte the others', and answers the bytes of those
// OSDs' devices together. An answer it cannot read, or an OSD it cannot judge, is an
// error.
func (c *Client) osdsShareByBytes(ctx context.Context) (float64, error) {
	out, err := c.cephCmd(ctx, true, "osd", "tree")
	if err != nil {
		return 0, fmt.Errorf("could not read the OSDs' weights: %w", err)
	}

	var tree cephOSDTree
	if err := json.Unmarshal(out, &tree); err != nil {
		return 0, errors.New("`ceph osd tree` did not answer as json")
	}

	out, err = c.cephCmd(ctx, true, "osd", "metadata")
	if err != nil {
		return 0, fmt.Errorf("could not read the OSDs' sizes: %w", err)
	}

	var metadata []cephOSDMetadata
	if err := json.Unmarshal(out, &metadata); err != nil {
		return 0, errors.New("`ceph osd metadata` did not answer as json")
	}

	sizes := make(map[int]float64, len(metadata))
	for _, m := range metadata {
		if size, err := strconv.ParseUint(m.BdevSize, 10, 64); err == nil && size > 0 {
			sizes[m.ID] = float64(size)
		}
	}

	lowest, highest, counted, in, roots := math.Inf(1), 0.0, 0.0, 0, 0
	for _, osd := range tree.Nodes {
		if osd.Type == "root" {
			roots++
		}

		if osd.Type != "osd" {
			continue
		}

		switch {
		case osd.Reweight == nil || osd.CrushWeight == nil:
			return 0, fmt.Errorf("`ceph osd tree` gives osd.%d no weight", osd.ID)
		case *osd.Reweight == 0 && *osd.CrushWeight == 0:
			// OUT AND DRAINED: neither the total nor any room counts it, and whether its
			// data has landed elsewhere is placementSettled's to say.
			continue
		case *osd.Reweight == 0:
			// OUT WITH ITS CRUSH WEIGHT: Ceph counts the weight in each pool's room and
			// not its bytes, so the room is no longer the total's share of the fullest.
			return 0, fmt.Errorf("osd.%d is out and keeps its CRUSH weight, so the room Ceph gives counts what "+
				"it cannot hold", osd.ID)
		case *osd.CrushWeight == 0:
			// IN AT NO WEIGHT, staged or draining: its bytes are in the total and in no room.
			return 0, fmt.Errorf("osd.%d is in at no CRUSH weight, so its bytes are in the total and in no "+
				"pool's room", osd.ID)
		case *osd.Reweight != 1:
			return 0, fmt.Errorf("osd.%d is reweighted from 1, so its share of the data is not its share of "+
				"the bytes", osd.ID)
		case osd.Status != "up":
			return 0, fmt.Errorf("osd.%d is in and not up, so its statistics are not its own now", osd.ID)
		case sizes[osd.ID] == 0:
			return 0, fmt.Errorf("`ceph osd metadata` gives osd.%d no size", osd.ID)
		}

		perByte := *osd.CrushWeight / sizes[osd.ID]
		lowest, highest, counted, in = min(lowest, perByte), max(highest, perByte), counted+sizes[osd.ID], in+1
	}

	// ONE ROOT, as measured: an OSD under a second is counted in the total and in no pool's
	// room, and its device holds its share of the total, so no other check would see it.
	if roots != 1 {
		return 0, fmt.Errorf("`ceph osd tree` has %d CRUSH roots, and the ceiling is worked for one", roots)
	}

	if in == 0 {
		return 0, errors.New("`ceph osd tree` lists no OSD in")
	}

	if highest > lowest*(1+weightAgreement) {
		return 0, errors.New("the OSDs' CRUSH weights are not in proportion to their sizes, so each one's share " +
			"of the data is not its share of the bytes")
	}

	return counted, nil
}

// placementSettled says every placement group is active and clean, as `ceph status`
// gives them: data still moving after an OSD went out, was drained or was reweighted is
// counted in no pool's room. `ceph pg stat` is refused the node's identity (it needs mgr
// caps) where `ceph status` is not (2026-12-05).
func (c *Client) placementSettled(ctx context.Context) error {
	out, err := c.cephCmd(ctx, true, "status")
	if err != nil {
		return fmt.Errorf("could not read the cluster's status: %w", err)
	}

	var status struct {
		PGMap struct {
			NumPGs     *int `json:"num_pgs"`
			PGsByState []struct {
				Name  string `json:"state_name"`
				Count int    `json:"count"`
			} `json:"pgs_by_state"`
		} `json:"pgmap"`
	}
	if err := json.Unmarshal(out, &status); err != nil || status.PGMap.NumPGs == nil {
		return errors.New("`ceph status` did not say how many placement groups there are")
	}

	clean := 0
	for _, state := range status.PGMap.PGsByState {
		if pgSettled(state.Name) {
			clean += state.Count
		}
	}

	if *status.PGMap.NumPGs == 0 || clean != *status.PGMap.NumPGs {
		return fmt.Errorf("%d of %d placement groups are active and clean, so data is still moving",
			clean, *status.PGMap.NumPGs)
	}

	return nil
}

// pgSettledStates are the parts of a placement group's state that leave its data where
// it is: active and clean, and the scrubs and snapshot trims that run while it is.
var pgSettledStates = map[string]bool{
	"active": true, "clean": true, "scrubbing": true, "deep": true, "snaptrim": true, "snaptrim_wait": true,
	"laggy": true,
}

// pgSettled says a state Ceph names, such as active+clean+scrubbing+deep, is active and
// clean with nothing in it that moves data: every part is one of pgSettledStates.
func pgSettled(state string) bool {
	parts := strings.Split(state, "+")
	if !slices.Contains(parts, "active") || !slices.Contains(parts, "clean") {
		return false
	}

	for _, part := range parts {
		if !pgSettledStates[part] {
			return false
		}
	}

	return true
}

// FillTarget is the fill this client's pressure evicts past when no lower ceiling binds.
func (c *Client) FillTarget() float64 { return c.fillTarget() }

// Threshold is the fill pressure evicts past at reading: the configured target, or a
// ceiling that was read and is lower.
func (c *Client) Threshold(reading PoolReading) float64 { return c.threshold(reading) }

// threshold is the fill pressure evicts past: the configured target, or a ceiling that
// was read and is lower.
func (c *Client) threshold(reading PoolReading) float64 {
	target := c.fillTarget()
	if reading.CeilingRead && reading.Ceiling < target {
		return reading.Ceiling
	}

	return target
}

// EvictGoal is where EvictTo stops: a fill, or the bytes the pool stores.
type EvictGoal struct {
	// Fill, 0 to 1, when Stored is zero.
	Fill float64
	// Stored, in bytes, when non-zero.
	Stored uint64
}

// Met says reading is at or below the goal; a goal of bytes stored is never met by a
// reading that did not give them.
func (g EvictGoal) Met(reading PoolReading) bool {
	if g.Stored > 0 {
		return reading.StoredRead && reading.Stored <= g.Stored
	}

	return reading.Fill <= g.Fill
}

// EvictToReport is what EvictTo read and did.
type EvictToReport struct {
	// Read says Before and After were read; nothing else of a report that was not is.
	Read          bool
	Before, After PoolReading
	// Evicted is how many generations it removed.
	Evicted int
	// Met says the goal was reached; Stopped says why not, when it was not.
	Met     bool
	Stopped string
}

// evictToStepBudget is how long each step of EvictTo holds the cache lock, and
// evictToStepLimit the most generations it removes, so what it removes past the goal is at
// most a step's.
const (
	evictToStepBudget = 30 * time.Second
	evictToStepLimit  = 8
)

// evictToSettle is how long EvictTo waits after a step before it reads the pool again:
// Ceph's manager publishes the pools' statistics every few seconds, so a reading taken
// at once could still count what the step removed.
const evictToSettle = 15 * time.Second

// evictToSteps bounds how many steps one EvictTo takes.
const evictToSteps = 360

// EvictTo removes what pressure would, least recently used first, never a generation a
// job holds or that was used within the hour, in short steps under the cache lock, reading
// the pool again after each, until goal is met, a step removes nothing, or its steps run
// out (#1524). A reading it cannot make stops it.
func (c *Client) EvictTo(ctx context.Context, goal EvictGoal) (EvictToReport, error) {
	var report EvictToReport

	reading, err := c.PoolFill(ctx)
	if err != nil {
		return report, err
	}

	report.Read, report.Before, report.After = true, reading, reading

	if goal.Stored > 0 && !reading.StoredRead {
		report.Stopped = "`ceph df` did not say how many bytes the pool stores"

		return report, errors.New("ceph: `ceph df` gave the cache pool no bytes stored, so a goal of bytes cannot be told")
	}

	// EVERY STEP'S FAILURES ARE KEPT ONCE EACH, leaf by leaf and capped as a pass's are; a
	// stop that ends the eviction is returned beside them whole.
	var failures evictionFailures
	seen := map[string]bool{}
	var keep func(err error)
	keep = func(err error) {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, leaf := range joined.Unwrap() {
				keep(leaf)
			}

			return
		}

		if err != nil && !seen[err.Error()] {
			seen[err.Error()] = true
			failures.add(err)
		}
	}
	failed := failures.err

	for range evictToSteps {
		if goal.Met(reading) {
			report.Met = true

			return report, failed()
		}

		c.prunePressureDeferred()
		c.prunePressureLineage()

		removed, err := c.evictInRounds(ctx, pressureIdle, evictToStepBudget, evictPressure, evictToStepLimit)
		c.deferPressureTried()
		report.Evicted += removed
		keep(err)
		stepErr := err

		// A RELEASE THAT FAILED MAY LEAVE THE LOCK HELD, and every writer waits on it, so no
		// further step takes it; its stale age recovers it.
		if errors.Is(err, errCacheLockMayBeHeld) {
			report.Stopped = "the cache lock may still be held, so the pool was not read after its last step"

			return report, errors.Join(err, failed())
		}

		// THE TRASHED WRITERS A STEP'S GENERATIONS LEAVE HOLD MOST OF THEIR BYTES, and a
		// round purges only before itself, so a step that reached its limit is purged here,
		// or the next reading would not count it and the goal would be passed by two.
		if ctx.Err() == nil {
			if _, err := c.PurgeTrash(ctx); err != nil {
				keep(fmt.Errorf("ceph: purge the trash after an eviction step: %w", err))
			}
		}

		settle := evictToSettle
		if c.evictSettle > 0 {
			settle = c.evictSettle
		}

		if ctx.Err() != nil || !sleepFor(ctx, settle) {
			report.Stopped = "it was cancelled"

			return report, errors.Join(ctx.Err(), failed())
		}

		if reading, err = c.PoolFill(ctx); err != nil {
			report.Stopped = "the pool could not be read again"

			return report, errors.Join(failed(), err)
		}

		report.After = reading

		if goal.Stored > 0 && !reading.StoredRead {
			report.Stopped = "`ceph df` stopped saying how many bytes the pool stores"

			return report, errors.Join(failed(),
				errors.New("ceph: `ceph df` stopped giving the cache pool's bytes stored, so a goal of bytes cannot be told"))
		}

		// A STEP THAT TOOK NOTHING ENDS IT, on the reading its purge left.
		if removed == 0 {
			report.Met = goal.Met(reading)

			switch {
			case report.Met:
			case stepErr != nil:
				report.Stopped = "its last step took nothing and failed"
			default:
				report.Stopped = "nothing more could be taken: what is left is held by a job, was used " +
					"within the hour, or waits for the node's purge of its trashed writers"
			}

			return report, failed()
		}
	}

	report.Met = goal.Met(reading)
	if !report.Met {
		report.Stopped = fmt.Sprintf("its %d steps ran out", evictToSteps)
	}

	return report, failed()
}

// PlannedGeneration is a generation pressure would consider, as the index alone says.
type PlannedGeneration struct {
	Handle   string
	Keys     []string
	LastUsed time.Time
	// Held says a job's active record names it; Fresh that it was used within the hour.
	Held, Fresh bool
}

// PressurePlan is what pressure would consider now, least recently used first, from the
// index alone and with no lock: each key's current generation, with whether a job holds
// it or it was used within the hour. It does not say how many bytes each frees, which
// only rbd could, and a clone frees only what it does not share with its parent.
func (c *Client) PressurePlan(ctx context.Context) ([]PlannedGeneration, error) {
	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return nil, err
	}

	now := c.now()
	plan := map[string]*PlannedGeneration{}
	held := map[string]bool{}
	recordUse := map[string]time.Time{}

	for key, value := range metadata {
		switch {
		case strings.HasPrefix(key, cacheMetaPrefix+"active."):
			var active cacheActive
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Handle] = true
			}
		case strings.HasPrefix(key, cacheMetaPrefix+"generation."):
			var generation cachePointer
			if json.Unmarshal([]byte(value), &generation) == nil && generation.Handle != "" &&
				generation.UsedAt.After(recordUse[generation.Handle]) {
				recordUse[generation.Handle] = generation.UsedAt
			}
		case strings.HasPrefix(key, cacheMetaPrefix+"pointer."):
			var pointer cachePointer
			if json.Unmarshal([]byte(value), &pointer) != nil || pointer.Handle == "" {
				continue
			}

			p := plan[pointer.Handle]
			if p == nil {
				p = &PlannedGeneration{Handle: pointer.Handle}
				plan[pointer.Handle] = p
			}

			p.Keys = append(p.Keys, pointer.Key)
			if pointer.UsedAt.After(p.LastUsed) {
				p.LastUsed = pointer.UsedAt
			}
		}
	}

	out := make([]PlannedGeneration, 0, len(plan))
	for handle, p := range plan {
		if recordUse[handle].After(p.LastUsed) {
			p.LastUsed = recordUse[handle]
		}

		slices.Sort(p.Keys)
		p.Held = held[handle]
		p.Fresh = now.Sub(p.LastUsed) < pressureIdle
		out = append(out, *p)
	}

	slices.SortStableFunc(out, func(a, b PlannedGeneration) int {
		if n := a.LastUsed.Compare(b.LastUsed); n != 0 {
			return n
		}

		return strings.Compare(a.Handle, b.Handle)
	})

	return out, nil
}
