package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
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

// PoolReading is what `ceph df` and `ceph osd dump` say of the cache pool at one moment.
type PoolReading struct {
	// Fill is the cache pool's percent_used, 0 to 1.
	Fill float64
	// Stored is the bytes the pool's images hold, before replication.
	Stored uint64
	// Ceiling is the fill at which the fullest OSD the pool maps to would reach Ceph's
	// nearfull ratio, were the pool alone to grow; zero when CeilingUnread says why it
	// could not be told.
	Ceiling       float64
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

// cephDumpPool is one pool of `ceph osd dump`.
type cephDumpPool struct {
	Name string `json:"pool_name"`
	Size *int   `json:"size"`
}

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
		reading.Stored = *pool.Stored
	}

	reading.Ceiling, reading.CeilingUnread = c.poolCeiling(ctx, df, i)
	if reading.CeilingUnread != nil {
		reading.Ceiling = 0
	}

	return reading, nil
}

// fillAgreement is how far the fill this arithmetic computes from `ceph df`'s bytes may
// be from the percent_used it gives, before the ceiling is could-not-tell: a Ceph that
// computes either differently is not the one this was measured on.
const fillAgreement = 0.01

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
// reads only `ceph df` and `ceph osd dump`. Growth of the pool alone takes from its raw
// room byte for byte, so at nearfull the room left is (full - nearfull) of the total
// and what the pool uses is the rest of what it uses and has room for now. More than
// one device class, or a fill this arithmetic does not reproduce, is could-not-tell.
func (c *Client) poolCeiling(ctx context.Context, df cephDF, i int) (float64, error) {
	pool := df.Pools[i].Stats
	if pool.BytesUsed == nil || pool.MaxAvail == nil || df.Stats.TotalBytes == nil || *df.Stats.TotalBytes == 0 {
		return 0, errors.New("`ceph df` gave no total, used or available bytes to compute it from")
	}

	if len(df.StatsByClass) > 1 {
		return 0, fmt.Errorf("the cluster has %d device classes, and `ceph df` does not say which the pool maps to",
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

	if dump.FullRatio == nil || dump.NearfullRatio == nil ||
		!(*dump.NearfullRatio > 0 && *dump.NearfullRatio < *dump.FullRatio && *dump.FullRatio <= 1) {
		return 0, errors.New("`ceph osd dump` gives no nearfull ratio below a full ratio of at most 1")
	}

	used := float64(*pool.BytesUsed)
	room := float64(*pool.MaxAvail) * float64(*dump.Pools[j].Size)
	total := float64(*df.Stats.TotalBytes)

	if used+room <= 0 || math.Abs(used/(used+room)-*pool.PercentUsed) > fillAgreement {
		return 0, fmt.Errorf("`ceph df`'s bytes do not give pool %s the fill it reports", c.cfg.CachePool)
	}

	roomAtNearfull := (*dump.FullRatio - *dump.NearfullRatio) * total
	usedAtNearfull := used + room - roomAtNearfull

	if usedAtNearfull <= 0 {
		return 0, nil
	}

	return usedAtNearfull / (usedAtNearfull + roomAtNearfull), nil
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
	if reading.CeilingUnread == nil && reading.Ceiling < target {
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

// Met says reading is at or below the goal.
func (g EvictGoal) Met(reading PoolReading) bool {
	if g.Stored > 0 {
		return reading.Stored <= g.Stored
	}

	return reading.Fill <= g.Fill
}

// EvictToReport is what EvictTo read and did.
type EvictToReport struct {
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

	report.Before, report.After = reading, reading

	var failures error
	for range evictToSteps {
		if goal.Met(reading) {
			report.Met = true

			return report, failures
		}

		c.prunePressureDeferred()
		c.prunePressureLineage()

		removed, err := c.evictInRounds(ctx, pressureIdle, evictToStepBudget, evictPressure, evictToStepLimit)
		c.deferPressureTried()
		report.Evicted += removed
		failures = errors.Join(failures, err)

		if ctx.Err() != nil {
			report.Stopped = "it was cancelled"

			return report, ctx.Err()
		}

		if removed == 0 {
			report.Stopped = "nothing more could be taken: what is left is held by a job, was used within " +
				"the hour, could not be removed, or waits for the node's purge of its trashed writers"

			return report, failures
		}

		settle := evictToSettle
		if c.evictSettle > 0 {
			settle = c.evictSettle
		}

		if !sleepFor(ctx, settle) {
			report.Stopped = "it was cancelled"

			return report, ctx.Err()
		}

		if reading, err = c.PoolFill(ctx); err != nil {
			report.Stopped = "the pool could not be read again"

			return report, errors.Join(failures, err)
		}

		report.After = reading
	}

	report.Met = goal.Met(reading)
	if !report.Met {
		report.Stopped = fmt.Sprintf("its %d steps ran out", evictToSteps)
	}

	return report, failures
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
