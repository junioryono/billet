package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// readFixture reads one of the reference cluster's answers under testdata/poolfill:
// `ceph df` and `ceph osd dump`, as client.billet read them at 2026-12-05T17:02:53Z
// (Ceph 19, two OSDs of class ssd whose CRUSH weights are their sizes), trimmed to
// the fields billet reads and a few beside them.
func readFixture(t *testing.T, name string) string {
	t.Helper()

	body, err := os.ReadFile("testdata/poolfill/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}

	return string(body)
}

// syntheticDF is a `ceph df` of one cache pool of size 1 using used bytes, with room
// more it can take, in a cluster of 1000 bytes and classes device classes; its fill is
// what Ceph computes from them.
func syntheticDF(used, room uint64, classes int) string {
	const total = 1000

	byClass := make([]string, 0, classes)
	for i := range classes {
		byClass = append(byClass, fmt.Sprintf(`"class%d":{"total_bytes":%d}`, i, total))
	}

	return fmt.Sprintf(`{"stats":{"total_bytes":%d},"stats_by_class":{%s},"pools":[`+
		`{"name":"billet-cache","stats":{"stored":%d,"bytes_used":%d,"max_avail":%d,"percent_used":%v}}]}`,
		total, strings.Join(byClass, ","), used, used, room, float64(used)/float64(used+room))
}

// syntheticDump is a `ceph osd dump` of Ceph's default ratios and a replicated cache pool
// of size 1.
const syntheticDump = `{"full_ratio":0.95,"nearfull_ratio":0.85,` +
	`"pools":[{"pool_name":"billet-cache","type":1,"size":1}]}`

// refused is a case's answer for a command the node's identity is refused.
const refused = "refused"

// syntheticTree and syntheticMetadata are two OSDs, up and in at a reweight of 1, of one
// size and one CRUSH weight, holding the 1000 bytes syntheticDF's cluster has, and a third
// out and drained to a CRUSH weight of zero; syntheticStatus has every placement group
// active and clean.
const (
	syntheticTree = `{"nodes":[{"id":-1,"type":"root"},` +
		`{"id":0,"type":"osd","crush_weight":3.6386871337890625,"reweight":1,"status":"up"},` +
		`{"id":1,"type":"osd","crush_weight":3.6386871337890625,"reweight":1,"status":"up"},` +
		`{"id":2,"type":"osd","crush_weight":0,"reweight":0,"status":"down"}]}`
	syntheticMetadata = `[{"id":0,"bluestore_bdev_size":"500"},{"id":1,"bluestore_bdev_size":"500"},` +
		`{"id":2,"bluestore_bdev_size":"2000000000000"}]`
	syntheticStatus = `{"pgmap":{"num_pgs":65,"pgs_by_state":[{"state_name":"active+clean","count":65}]}}`
)

// unequalTree and unequalMetadata are an OSD of 250 bytes and one of 750, each weighted
// for its size, and offTree has the first 1.5% off its size's weight.
const (
	unequalTree = `{"nodes":[{"id":-1,"type":"root"},` +
		`{"id":0,"type":"osd","crush_weight":0.5,"reweight":1,"status":"up"},` +
		`{"id":1,"type":"osd","crush_weight":1.5,"reweight":1,"status":"up"}]}`
	unequalMetadata = `[{"id":0,"bluestore_bdev_size":"250"},{"id":1,"bluestore_bdev_size":"750"}]`
	offTree         = `{"nodes":[{"id":-1,"type":"root"},` +
		`{"id":0,"type":"osd","crush_weight":0.5075,"reweight":1,"status":"up"},` +
		`{"id":1,"type":"osd","crush_weight":1.5,"reweight":1,"status":"up"}]}`
)

// THE CEILING IS THE FILL AT WHICH THE FULLEST OSD WOULD REACH NEARFULL, from `ceph df`
// and `ceph osd dump` alone, which the node's own identity may read where `ceph osd df`
// is refused it.
func TestTheCeilingIsTheFillAtWhichTheFullestOSDReachesNearfull(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.dfOut = readFixture(t, "df-2026-12-05.json")
	f.osdDump = readFixture(t, "osd-dump-2026-12-05.json")
	f.osdTree = readFixture(t, "osd-tree-2026-12-05.json")
	f.osdMetadata = readFixture(t, "osd-metadata-2026-12-05.json")
	f.cephStatus = readFixture(t, "status-2026-12-05.json")
	c := evictingClient(t, f, f.run)

	reading, err := c.PoolFill(t.Context())
	if err != nil {
		t.Fatalf("PoolFill: %v", err)
	}

	// THE FILL CEPH GAVE, THE BYTES STORED, AND THE CEILING: 3,029,343,530,062 bytes used
	// and 3,342,066,515,968 of room, on 8,001,566,015,488 bytes at a full ratio of 0.95 and
	// a nearfull of 0.85, which leave 800 GB of room at nearfull for 5.57 TB used.
	if reading.Fill != 0.47545889019966125 || reading.Stored != 3029303630926 || reading.CeilingUnread != nil ||
		math.Abs(reading.Ceiling-0.8744145629) > 1e-6 {
		t.Errorf("reading %+v, want the fill 0.4755, 3029303630926 bytes stored and a ceiling of 0.8744", reading)
	}

	// THE ARITHMETIC'S PREMISE, as measured: the full ratio less the pool's raw room over
	// the total is the fullest OSD's utilization, 53.23% against the 53.12% an admin's
	// `ceph osd df` gave osd.1 33 seconds later.
	if fullest := 0.949999988079071 - 3342066515968.0/8001566015488; math.Abs(fullest-0.5312386818955409) > 0.002 {
		t.Errorf("the fixture puts the fullest OSD at %.4f, not the 0.5312 measured beside it", fullest)
	}
}

// A CEILING IT CANNOT TELL IS SAID, and the configured target stands alone.
func TestACeilingItCannotTellIsSaidAndTheTargetStands(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		df, dump, tree, metadata, status, want string
	}{
		"the dump refused": {df: syntheticDF(300, 300, 1), want: "could not read the cluster's ratios"},
		"two device classes": {df: syntheticDF(300, 300, 2), dump: syntheticDump,
			want: "`ceph df` names 2 device classes"},
		"no device class": {df: syntheticDF(300, 300, 0), dump: syntheticDump, want: "`ceph df` names 0 device classes"},
		// REWEIGHTED BY UTILIZATION, as `ceph osd reweight-by-utilization` does to the
		// fullest, whose share of the data is then not its share of the bytes.
		"a reweighted OSD": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `"id":1,"type":"osd","crush_weight":3.6386871337890625,"reweight":1`,
				`"id":1,"type":"osd","crush_weight":3.6386871337890625,"reweight":0.7`, 1),
			want: "osd.1 is reweighted from 1"},
		"a CRUSH weight not its size's": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `"id":1,"type":"osd","crush_weight":3.6386871337890625`,
				`"id":1,"type":"osd","crush_weight":1.2`, 1),
			want: "CRUSH weights are not in proportion to their sizes"},
		"an OSD in and down": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `"reweight":1,"status":"up"},{"id":2`, `"reweight":1,"status":"down"},{"id":2`, 1),
			want: "is in and not up"},
		"an OSD with no size": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			metadata: `[{"id":0,"bluestore_bdev_size":"4000783007744"}]`, want: "gives osd.1 no size"},
		"the tree refused": {df: syntheticDF(300, 300, 1), dump: syntheticDump, tree: refused,
			want: "could not read the OSDs' weights"},
		"the metadata refused": {df: syntheticDF(300, 300, 1), dump: syntheticDump, metadata: refused,
			want: "could not read the OSDs' sizes"},
		"an erasure-coded pool": {df: syntheticDF(300, 300, 1),
			dump: strings.Replace(syntheticDump, `"type":1`, `"type":3`, 1),
			want: "does not say pool billet-cache is replicated"},
		"no OSD in": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: `{"nodes":[{"id":-1,"type":"root"},{"id":2,"type":"osd","crush_weight":0,"reweight":0,"status":"down"}]}`,
			want: "lists no OSD in"},
		// A SECOND ROOT, as a staged migration's: its OSDs are in the total and in no room.
		"two CRUSH roots": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `{"id":-1,"type":"root"},`,
				`{"id":-1,"type":"root"},{"id":-9,"type":"root"},`, 1),
			want: "`ceph osd tree` has 2 CRUSH roots"},
		// MORE BYTES THAN THE TOTAL, past the 1% the sum is held to.
		"OSDs holding more than the total": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			metadata: `[{"id":0,"bluestore_bdev_size":"506"},{"id":1,"bluestore_bdev_size":"506"}]`,
			want:     "the OSDs that take data do not hold `ceph df`'s total bytes"},
		"no placement groups": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			status: `{"pgmap":{"num_pgs":0,"pgs_by_state":[]}}`, want: "0 of 0 placement groups"},
		"no count of placement groups": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			status: `{"pgmap":{"pgs_by_state":[]}}`, want: "did not say how many placement groups there are"},
		// STAGED AT NO WEIGHT, OR DRAINING TO NONE: in, its bytes in the total and in no room.
		"an OSD in at no weight": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `"crush_weight":0,"reweight":0,"status":"down"`,
				`"crush_weight":0,"reweight":1,"status":"up"`, 1),
			want: "osd.2 is in at no CRUSH weight"},
		// A STRAY OSD, OR ONE UNDER ANOTHER ROOT: the total holds more than the OSDs it counts.
		"a total the OSDs do not hold": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			metadata: `[{"id":0,"bluestore_bdev_size":"450"},{"id":1,"bluestore_bdev_size":"450"}]`,
			want:     "the OSDs that take data do not hold `ceph df`'s total bytes"},
		// DATA STILL MOVING after an OSD went out, was drained or was reweighted.
		"placement groups still moving": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			status: `{"pgmap":{"num_pgs":65,"pgs_by_state":[{"state_name":"active+clean","count":60},` +
				`{"state_name":"active+remapped+backfilling","count":5}]}}`,
			want: "60 of 65 placement groups are active and clean"},
		"the status refused": {df: syntheticDF(300, 300, 1), dump: syntheticDump, status: refused,
			want: "could not read the cluster's status"},
		"a fill half a point off": {df: strings.Replace(syntheticDF(300, 300, 1), `"percent_used":0.5`,
			`"percent_used":0.505`, 1), dump: syntheticDump, want: "do not give pool billet-cache the fill it reports"},
		"a pool the dump does not name": {df: strings.Replace(syntheticDF(300, 300, 1), `"pools":[`,
			`"pools":[{"name":"going","stats":{"stored":1,"bytes_used":1,"max_avail":300,"percent_used":0.01}},`, 1),
			dump: syntheticDump, want: "pool going's room is not pool billet-cache's"},
		// OUT AND STILL WEIGHTED, as an OSD is ten minutes after it goes down: Ceph counts its
		// weight in every pool's room and none of its bytes.
		"an out OSD keeping its weight": {df: syntheticDF(300, 300, 1), dump: syntheticDump,
			tree: strings.Replace(syntheticTree, `"crush_weight":0,"reweight":0`, `"crush_weight":1.8,"reweight":0`, 1),
			want: "osd.2 is out and keeps its CRUSH weight"},
		"a weight 1.5% off its size's": {df: syntheticDF(300, 300, 1), dump: syntheticDump, tree: offTree,
			metadata: unequalMetadata, want: "CRUSH weights are not in proportion to their sizes"},
		// ANOTHER POOL ON ANOTHER RULE, OR A QUOTA: a room the cache pool's is not.
		"another pool's room": {df: strings.Replace(syntheticDF(300, 300, 1), `"pools":[`,
			`"pools":[{"name":"billet-images","stats":{"stored":10,"bytes_used":20,"max_avail":100,"percent_used":0.1}},`, 1),
			dump: strings.Replace(syntheticDump, `"pools":[`, `"pools":[{"pool_name":"billet-images","type":1,"size":2},`, 1),
			want: "pool billet-images's room is not pool billet-cache's"},
		"a fill the bytes do not give": {df: strings.Replace(syntheticDF(300, 300, 1), `"percent_used":0.5`,
			`"percent_used":0.45`, 1), dump: syntheticDump, want: "do not give pool billet-cache the fill it reports"},
		"no size": {df: syntheticDF(300, 300, 1), dump: strings.Replace(syntheticDump, `"size":1`, `"size":0`, 1),
			want: "gives pool billet-cache no size"},
		"no nearfull below full": {df: syntheticDF(300, 300, 1),
			dump: strings.Replace(syntheticDump, `"nearfull_ratio":0.85`, `"nearfull_ratio":0.97`, 1),
			want: "no nearfull ratio below a full ratio"},
		"no bytes": {df: `{"stats":{"total_bytes":1000},"pools":[{"name":"billet-cache","stats":{"percent_used":0.5}}]}`,
			dump: syntheticDump, want: "gave no total, used or available bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.dfOut, f.osdDump, f.osdTree, f.osdMetadata = tc.df, tc.dump, syntheticTree, syntheticMetadata
			f.cephStatus = syntheticStatus
			if tc.status != "" {
				f.cephStatus = strings.TrimPrefix(tc.status, refused)
			}
			if tc.tree != "" {
				f.osdTree = strings.TrimPrefix(tc.tree, refused)
			}
			if tc.metadata != "" {
				f.osdMetadata = strings.TrimPrefix(tc.metadata, refused)
			}
			c := evictingClient(t, f, f.run)

			report, err := c.EvictUnderPressure(t.Context())
			if err != nil {
				t.Fatalf("EvictUnderPressure: %v", err)
			}

			if report.CeilingUnread == nil || !strings.Contains(report.CeilingUnread.Error(), tc.want) ||
				report.Ceiling != 0 || report.Threshold != pressureFill || report.Fill == 0 {
				t.Errorf("report %+v, want the ceiling unread because %q and the threshold the target's", report,
					tc.want)
			}
		})
	}
}

// THE CONFIGURED TARGET IS WHAT PRESSURE EVICTS PAST, and a ceiling that was read and is
// lower binds instead.
func TestPressureEvictsPastTheTargetOrALowerCeiling(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		percent, size  int
		df             string
		threshold      float64
		pressed, bound bool
	}{
		// FILL 0.5, CEILING 500/600.
		"the default, with room":  {df: syntheticDF(300, 300, 1), threshold: 0.75},
		"a configured 40 percent": {percent: 40, df: syntheticDF(300, 300, 1), threshold: 0.4, pressed: true},
		// FILL 0.65, CEILING 100/200.
		"a ceiling below the target": {df: syntheticDF(130, 70, 1), threshold: 0.5, pressed: true, bound: true},
		// TWO COPIES: 300 raw bytes used and 150 available a copy, so 300 of raw room, fill
		// 0.5; ceiling 500/600 again, and a configured 90 bound by it.
		"a pool of two copies": {percent: 90, size: 2, df: `{"stats":{"total_bytes":1000},` +
			`"stats_by_class":{"ssd":{"total_bytes":1000}},"pools":[{"name":` +
			`"billet-cache","stats":{"stored":150,"bytes_used":300,"max_avail":150,"percent_used":0.5}}]}`,
			threshold: 500.0 / 600, bound: true},
		// THE FULLEST OSD PAST NEARFULL ALREADY: 60 used and 15 of room leave less than the
		// 100 nearfull keeps, so the ceiling is zero and every fill is pressed.
		"past nearfull already": {df: syntheticDF(60, 15, 1), threshold: 0, pressed: true, bound: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.dfOut, f.osdDump, f.osdTree, f.osdMetadata = tc.df, syntheticDump, syntheticTree, syntheticMetadata
			f.cephStatus = syntheticStatus
			if tc.size > 0 {
				f.osdDump = strings.Replace(syntheticDump, `"size":1`, fmt.Sprintf(`"size":%d`, tc.size), 1)
			}
			c := evictingClient(t, f, f.run)
			WithPoolFillPercent(tc.percent)(c)

			// ONE GENERATION NOTHING HOLDS, UNUSED FOR DAYS: taken when the pool is pressed,
			// and only then.
			now := time.Now().UTC()
			old := expiredGeneration(now.Add(-96*time.Hour), 'a')
			f.addVolume(old)
			setIndexRecord(t, f, c, pointerKey("acme/api/go"), cachePointer{Key: "acme/api/go", Generation: "gen-a",
				Handle: old, UsedAt: now.Add(-72 * time.Hour), RetentionHours: 7 * 24})

			report, err := c.EvictUnderPressure(t.Context())
			if err != nil {
				t.Fatalf("EvictUnderPressure: %v", err)
			}

			if math.Abs(report.Threshold-tc.threshold) > 1e-9 || report.Pressed() != tc.pressed ||
				(report.Threshold < report.Target) != tc.bound || report.CeilingUnread != nil {
				t.Errorf("report %+v, want the threshold %v, pressed %t, bound by the ceiling %t", report,
					tc.threshold, tc.pressed, tc.bound)
			}

			if taken := !f.images[old]; taken != tc.pressed || (report.Evicted == 1) != tc.pressed {
				t.Errorf("the old generation taken %t, %d evicted; want it taken only when pressed (%t)", taken,
					report.Evicted, tc.pressed)
			}

			// AND WHAT `billet check` AND --json READ ARE THE SAME.
			reading, err := c.PoolFill(t.Context())
			if err != nil {
				t.Fatalf("PoolFill: %v", err)
			}
			if c.Threshold(reading) != report.Threshold || c.FillTarget() != report.Target {
				t.Errorf("Threshold %v and FillTarget %v, want the sweep's %v and %v", c.Threshold(reading),
					c.FillTarget(), report.Threshold, report.Target)
			}
		})
	}
}

// evictToFake is a pool of n generations no job holds and nothing has used for days,
// each a key's current one, whose fill is a twentieth for each the pool still lists.
func evictToFake(t *testing.T, n int) (*cacheFake, *Client, []string) {
	t.Helper()

	now := time.Now().UTC()
	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	c.evictSettle = time.Millisecond
	f.freshVolume(now)

	handles := make([]string, 0, n)
	for i := range n {
		handle := expiredGeneration(now.Add(-time.Duration(200-i)*time.Hour), "0123456789abcdef"[i])
		key := fmt.Sprintf("acme/api/k%02d", i)
		used := now.Add(-time.Duration(100-i) * time.Hour)
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
		record := cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
		setIndexRecord(t, f, c, pointerKey(key), record)
		setIndexRecord(t, f, c, generationKey(key, "gen-"+handle), record)
		handles = append(handles, handle)
	}

	f.dfAnswer = func() string {
		left := 0
		for _, handle := range handles {
			if f.images[handle] {
				left++
			}
		}

		return fmt.Sprintf(`{"pools":[{"name":"billet-cache","stats":{"percent_used":%v,"stored":%d}}]}`,
			float64(left)/20, left<<30)
	}

	return f, c, handles
}

// EVICTING TO A GOAL GOES IN STEPS OF A FEW GENERATIONS, the oldest unused first, reading
// the pool again after each, and stops once the goal is met.
func TestEvictingToAGoalStopsWithinAStepOfIt(t *testing.T) {
	t.Parallel()

	f, c, handles := evictToFake(t, 12)

	plan, err := c.PressurePlan(t.Context())
	if err != nil {
		t.Fatalf("PressurePlan: %v", err)
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3})
	if err != nil {
		t.Fatalf("EvictTo: %v", err)
	}

	// TWELVE AT 0.6; A STEP OF EIGHT LEAVES FOUR, AT 0.2, which meets 0.3: no second step.
	if !report.Read || !report.Met || report.Evicted != evictToStepLimit || report.Before.Fill != 0.6 || report.After.Fill != 0.2 {
		t.Errorf("report %+v, want the goal met by one step of %d", report, evictToStepLimit)
	}

	// THE ORDER THE PLAN SAID, which is the oldest unused first.
	var removed []string
	for _, call := range f.calls {
		if slices.Contains(call, "rm") && !slices.Contains(call, "lock") {
			removed = append(removed, call[len(call)-1])
		}
	}

	planned := make([]string, 0, len(plan))
	for _, p := range plan {
		planned = append(planned, p.Handle)
	}

	if !slices.Equal(planned, handles) || !slices.Equal(removed, handles[:evictToStepLimit]) {
		t.Errorf("planned %v and removed %v, want the plan in the order of use and its first %d removed",
			planned, removed, evictToStepLimit)
	}
}

// A GOAL OF BYTES STORED IS MET BY THEM, and one nothing more can reach stops and says so.
func TestEvictingToAGoalSaysWhyItStopped(t *testing.T) {
	t.Parallel()

	t.Run("bytes stored", func(t *testing.T) {
		t.Parallel()

		_, c, _ := evictToFake(t, 12)

		report, err := c.EvictTo(t.Context(), EvictGoal{Stored: 5 << 30})
		if err != nil {
			t.Fatalf("EvictTo: %v", err)
		}

		// TWELVE GIB; A STEP OF EIGHT LEAVES FOUR, which meets five.
		if !report.Met || report.Evicted != evictToStepLimit || report.After.Stored != 4<<30 {
			t.Errorf("report %+v, want the goal met at 4 GiB stored after one step", report)
		}
	})

	t.Run("nothing more to take", func(t *testing.T) {
		t.Parallel()

		// THE NEWEST WAS USED A MINUTE AGO, so pressure keeps it and the pool stays at 0.05.
		f, c, handles := evictToFake(t, 3)
		setIndexRecord(t, f, c, pointerKey("acme/api/k02"), cachePointer{Key: "acme/api/k02",
			Generation: "gen-" + handles[2], Handle: handles[2], UsedAt: time.Now().UTC().Add(-time.Minute)})

		report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0})
		if err != nil {
			t.Fatalf("EvictTo: %v", err)
		}

		if report.Met || report.Evicted != 2 || report.After.Fill != 0.05 || !f.images[handles[2]] ||
			!strings.Contains(report.Stopped, "nothing more could be taken") {
			t.Errorf("report %+v, want two removed, the fresh one kept, and a stop that says nothing more could "+
				"be taken", report)
		}
	})

	t.Run("met already", func(t *testing.T) {
		t.Parallel()

		f, c, _ := evictToFake(t, 3)

		report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.5})
		if err != nil {
			t.Fatalf("EvictTo: %v", err)
		}

		if !report.Met || report.Evicted != 0 || f.ranWith("rm") {
			t.Errorf("report %+v, want a goal already met to remove nothing", report)
		}
	})
}

// THE PLAN SAYS WHAT A JOB HOLDS AND WHAT WAS USED WITHIN THE HOUR, which pressure keeps.
func TestThePressurePlanSaysWhatIsHeldOrFresh(t *testing.T) {
	t.Parallel()

	f, c, handles := evictToFake(t, 3)
	now := time.Now().UTC()

	setIndexRecord(t, f, c, pointerKey("acme/api/k01"), cachePointer{Key: "acme/api/k01",
		Generation: "gen-" + handles[1], Handle: handles[1], UsedAt: now.Add(-time.Minute)})

	active, err := json.Marshal(cacheActive{Key: "acme/api/k00", Handle: handles[0], Generation: "gen-" + handles[0],
		Expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("encode active record: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-1")] = string(active)

	plan, err := c.PressurePlan(t.Context())
	if err != nil {
		t.Fatalf("PressurePlan: %v", err)
	}

	want := []PlannedGeneration{
		{Handle: handles[0], Keys: []string{"acme/api/k00"}, Held: true},
		{Handle: handles[2], Keys: []string{"acme/api/k02"}},
		{Handle: handles[1], Keys: []string{"acme/api/k01"}, Fresh: true},
	}
	if len(plan) != len(want) {
		t.Fatalf("plan %+v, want %d generations", plan, len(want))
	}

	for i := range want {
		got := plan[i]
		if got.Handle != want[i].Handle || !slices.Equal(got.Keys, want[i].Keys) || got.Held != want[i].Held ||
			got.Fresh != want[i].Fresh {
			t.Errorf("plan[%d] = %+v, want %+v", i, got, want[i])
		}
	}
}

// A GOAL OF BYTES IS NEVER MET BY A READING THAT DID NOT GIVE THEM: it stops before it
// takes anything, and says why.
func TestAGoalOfBytesNeedsTheBytesStored(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 3)
	f.dfAnswer = func() string { return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.15}}]}` }

	report, err := c.EvictTo(t.Context(), EvictGoal{Stored: 1 << 40})
	if err == nil || !strings.Contains(err.Error(), "gave the cache pool no bytes stored") || report.Met ||
		report.Evicted != 0 || f.ranWith("rm") {
		t.Errorf("EvictTo = %+v, %v; want it refused, unmet, having taken nothing", report, err)
	}

	if (EvictGoal{Stored: 1 << 40}).Met(PoolReading{Fill: 0.1}) {
		t.Error("a goal of bytes was met by a reading that gave none")
	}
}

// EVERY STEP IS PURGED BEFORE THE POOL IS READ AGAIN, so the reading counts the trashed
// writers the step's generations leave, even a step that stopped at its limit with no
// round after it to purge: without it the step would be judged by the reading before it.
func TestEveryEvictionStepIsPurgedBeforeThePoolIsRead(t *testing.T) {
	t.Parallel()

	f, c, handles := evictToFake(t, 12)

	// THE TRASH HOLDS A STEP'S BYTES UNTIL A PURGE LISTS IT: until then `ceph df` says what
	// it said before the step.
	stale, removedSince := "", false
	answer := f.dfAnswer
	f.dfAnswer = func() string {
		if !removedSince {
			stale = answer()
		}

		return stale
	}
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "rm") && !slices.Contains(args, "lock"):
			removedSince = true
		case slices.Contains(args, "trash") && slices.Contains(args, "list"):
			removedSince = false
		}

		return run(ctx, bin, args)
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3})
	if err != nil {
		t.Fatalf("EvictTo: %v", err)
	}

	if !report.Met || report.Evicted != evictToStepLimit || report.After.Fill != 0.2 ||
		!f.images[handles[evictToStepLimit]] {
		t.Errorf("report %+v; want one step of %d judged by the reading its purge left", report, evictToStepLimit)
	}
}

// A STEP'S REMOVALS ARE READ ONLY AFTER THE SETTLE: a reading taken at once would not count
// them, so a step that ran on it would take another step's worth past the goal.
func TestAnEvictionWaitsForThePoolsReadingToCountAStep(t *testing.T) {
	t.Parallel()

	f, c, handles := evictToFake(t, 12)
	c.evictSettle = 50 * time.Millisecond

	// THE MANAGER'S STATISTICS LAG: until 40 ms after the purge that follows a step's
	// removals listed the trash, `ceph df` still says what it said before the step.
	// Counted from that listing, the purge's first command, so with the settle removed a
	// reading taken right after the purge still falls inside the lag on any host that
	// purges an empty trash in less than 40 ms.
	var purged time.Time
	stale := ""
	answer := f.dfAnswer
	f.dfAnswer = func() string {
		if !purged.IsZero() && time.Since(purged) < 40*time.Millisecond {
			return stale
		}

		stale = answer()

		return stale
	}
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		out, err := run(ctx, bin, args)
		if slices.Contains(args, "trash") && slices.Contains(args, "list") {
			purged = time.Now()
		}

		return out, err
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3})
	if err != nil {
		t.Fatalf("EvictTo: %v", err)
	}

	if !report.Met || report.Evicted != evictToStepLimit || f.images[handles[evictToStepLimit-1]] ||
		!f.images[handles[evictToStepLimit]] {
		t.Errorf("report %+v, want one step of %d judged by the reading after it", report, evictToStepLimit)
	}
}

// A READING THAT FAILS AFTER A STEP ENDS IT UNMET, said, never as a goal met by nothing.
func TestAnEvictionWhosePoolCannotBeReadAgainStopsUnmet(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 12)
	answer, reads := f.dfAnswer, 0
	f.dfAnswer = func() string {
		reads++
		if reads > 1 {
			return "not json"
		}

		return answer()
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3})
	if err == nil || report.Met || report.Stopped != "the pool could not be read again" ||
		report.Evicted != evictToStepLimit {
		t.Errorf("EvictTo = %+v, %v; want one step, then a stop unmet that says the pool could not be read", report, err)
	}
}

// A STEP'S REMOVAL THAT FAILS IS SAID, even when nothing else stops it.
func TestAnEvictionSaysWhatItCouldNotRemove(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 3)
	f.failRemove = true

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0})
	if err == nil || !strings.Contains(err.Error(), "injected remove failure") || report.Met || report.Evicted != 0 ||
		report.Stopped != "its last step took nothing and failed" {
		t.Errorf("EvictTo = %+v, %v; want the removal's failure said and nothing taken", report, err)
	}
}

// THE PLAN DATES A GENERATION BY ITS RECORD'S USE TOO, which a restore by name refreshes
// alone, and an expired active record holds nothing.
func TestThePressurePlanReadsEveryUseAndOnlyLiveHolds(t *testing.T) {
	t.Parallel()

	f, c, handles := evictToFake(t, 2)
	now := time.Now().UTC()

	setIndexRecord(t, f, c, generationKey("acme/api/k01", "gen-"+handles[1]), cachePointer{Key: "acme/api/k01",
		Generation: "gen-" + handles[1], Handle: handles[1], UsedAt: now.Add(-time.Minute)})

	expired, err := json.Marshal(cacheActive{Key: "acme/api/k00", Handle: handles[0], Generation: "gen-" + handles[0],
		Expires: now.Add(-time.Minute)})
	if err != nil {
		t.Fatalf("encode active record: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-1")] = string(expired)

	plan, err := c.PressurePlan(t.Context())
	if err != nil {
		t.Fatalf("PressurePlan: %v", err)
	}

	if len(plan) != 2 || plan[0].Handle != handles[0] || plan[0].Held || plan[1].Handle != handles[1] || !plan[1].Fresh {
		t.Errorf("plan %+v, want the expired hold ignored and the restored generation fresh, last", plan)
	}
}

// OSDS OF UNEQUAL SIZES WEIGHTED FOR THEM ARE IN PROPORTION, and a pool beside the cache
// pool on the same room is no bar: the ceiling is read.
func TestUnequalOSDsWeightedForTheirSizesGiveACeiling(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.dfOut = strings.Replace(syntheticDF(300, 300, 1), `"pools":[`,
		`"pools":[{"name":"billet-images","stats":{"stored":10,"bytes_used":20,"max_avail":151,"percent_used":0.0621}},`, 1)
	f.osdDump = strings.Replace(syntheticDump, `"pools":[`, `"pools":[{"pool_name":"billet-images","type":1,"size":2},`, 1)
	f.osdTree, f.osdMetadata, f.cephStatus = unequalTree, unequalMetadata, syntheticStatus
	c := evictingClient(t, f, f.run)

	reading, err := c.PoolFill(t.Context())
	if err != nil {
		t.Fatalf("PoolFill: %v", err)
	}

	if !reading.CeilingRead || math.Abs(reading.Ceiling-500.0/600) > 1e-9 {
		t.Errorf("reading %+v, want the ceiling read, 500/600", reading)
	}
}

// A GOAL OF BYTES STOPS WHEN `ceph df` STOPS GIVING THEM, never taking steps toward a goal
// it can no longer tell.
func TestAGoalOfBytesStopsWhenTheBytesStopComing(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 12)
	answer, reads := f.dfAnswer, 0
	f.dfAnswer = func() string {
		reads++
		if reads > 1 {
			return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.2}}]}`
		}

		return answer()
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Stored: 1 << 30})
	if err == nil || !strings.Contains(err.Error(), "stopped giving the cache pool's bytes stored") || report.Met ||
		report.Evicted != evictToStepLimit || report.Stopped != "`ceph df` stopped saying how many bytes the pool stores" {
		t.Errorf("EvictTo = %+v, %v; want one step, then a stop that says the bytes stopped coming", report, err)
	}
}

// A STEP WHOSE LOCK'S RELEASE FAILED ENDS THE EVICTION: the lock may still be held, every
// writer waits on it, and no further step takes it.
func TestAnEvictionStopsWhenItsLockMayStillBeHeld(t *testing.T) {
	t.Parallel()

	_, c, _ := evictToFake(t, 12)
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "lock") && slices.Contains(args, "rm") {
			return nil, errors.New("rbd: lock rm timed out")
		}

		return run(ctx, bin, args)
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0})
	if !errors.Is(err, errCacheLockMayBeHeld) ||
		report.Stopped != "the cache lock may still be held, so the pool was not read after its last step" ||
		report.Evicted != evictToStepLimit {
		t.Errorf("EvictTo = %+v, %v; want one step, then a stop that says the lock may still be held", report, err)
	}
}

// A PLACEMENT GROUP SCRUBBING OR TRIMMING SNAPSHOTS IS SETTLED, and one whose data moves,
// or whose state is anything else, is not.
func TestOnlyPlacementGroupsWhoseDataStaysAreSettled(t *testing.T) {
	t.Parallel()

	for state, want := range map[string]bool{
		"active+clean": true, "active+clean+scrubbing": true, "active+clean+scrubbing+deep": true,
		"active+clean+snaptrim": true, "active+clean+snaptrim_wait": true, "active+clean+laggy": true,
		"active+clean+remapped": false, "active+remapped+backfilling": false, "active+recovering": false,
		"active+undersized+degraded": false, "active+clean+inconsistent": false, "clean": false, "active": false,
		"peering": false, "": false,
	} {
		if got := pgSettled(state); got != want {
			t.Errorf("pgSettled(%q) = %t, want %t", state, got, want)
		}
	}
}

// A SUM OF DEVICES WITHIN 1% OF THE TOTAL IS THE TOTAL, as rounding and BlueStore's own
// reservations leave it.
func TestDevicesWithinAPercentOfTheTotalGiveACeiling(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.dfOut, f.osdDump, f.cephStatus = syntheticDF(300, 300, 1), syntheticDump, syntheticStatus
	f.osdTree = syntheticTree
	f.osdMetadata = `[{"id":0,"bluestore_bdev_size":"496"},{"id":1,"bluestore_bdev_size":"496"}]`
	c := evictingClient(t, f, f.run)

	reading, err := c.PoolFill(t.Context())
	if err != nil {
		t.Fatalf("PoolFill: %v", err)
	}

	if !reading.CeilingRead {
		t.Errorf("reading %+v, want the ceiling read on devices within 1%% of the total", reading)
	}
}
