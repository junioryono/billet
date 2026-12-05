package ceph

import (
	"encoding/json"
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
// more it can take, in a cluster of total bytes and classes device classes; its fill
// is what Ceph computes from them.
func syntheticDF(total, used, room uint64, classes int) string {
	byClass := make([]string, 0, classes)
	for i := range classes {
		byClass = append(byClass, fmt.Sprintf(`"class%d":{"total_bytes":%d}`, i, total))
	}

	return fmt.Sprintf(`{"stats":{"total_bytes":%d},"stats_by_class":{%s},"pools":[`+
		`{"name":"billet-cache","stats":{"stored":%d,"bytes_used":%d,"max_avail":%d,"percent_used":%v}}]}`,
		total, strings.Join(byClass, ","), used, used, room, float64(used)/float64(used+room))
}

// syntheticDump is a `ceph osd dump` of Ceph's default ratios and a cache pool of size 1.
const syntheticDump = `{"full_ratio":0.95,"nearfull_ratio":0.85,"pools":[{"pool_name":"billet-cache","size":1}]}`

// THE CEILING IS THE FILL AT WHICH THE FULLEST OSD WOULD REACH NEARFULL, from `ceph df`
// and `ceph osd dump` alone, which the node's own identity may read where `ceph osd df`
// is refused it.
func TestTheCeilingIsTheFillAtWhichTheFullestOSDReachesNearfull(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.dfOut = readFixture(t, "df-2026-12-05.json")
	f.osdDump = readFixture(t, "osd-dump-2026-12-05.json")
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
		df, dump, want string
	}{
		"the dump refused": {syntheticDF(1000, 300, 300, 1), "", "could not read the cluster's ratios"},
		"two device classes": {syntheticDF(1000, 300, 300, 2), syntheticDump,
			"the cluster has 2 device classes"},
		"a fill the bytes do not give": {strings.Replace(syntheticDF(1000, 300, 300, 1), `"percent_used":0.5`,
			`"percent_used":0.45`, 1), syntheticDump, "do not give pool billet-cache the fill it reports"},
		"no size": {syntheticDF(1000, 300, 300, 1), `{"full_ratio":0.95,"nearfull_ratio":0.85,"pools":[]}`,
			"gives pool billet-cache no size"},
		"no nearfull below full": {syntheticDF(1000, 300, 300, 1),
			strings.Replace(syntheticDump, `"nearfull_ratio":0.85`, `"nearfull_ratio":0.97`, 1),
			"no nearfull ratio below a full ratio"},
		"no bytes": {`{"stats":{"total_bytes":1000},"pools":[{"name":"billet-cache","stats":{"percent_used":0.5}}]}`,
			syntheticDump, "gave no total, used or available bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.dfOut, f.osdDump = tc.df, tc.dump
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
		"the default, with room":  {df: syntheticDF(1000, 300, 300, 1), threshold: 0.75},
		"a configured 40 percent": {percent: 40, df: syntheticDF(1000, 300, 300, 1), threshold: 0.4, pressed: true},
		// FILL 0.65, CEILING 100/200.
		"a ceiling below the target": {df: syntheticDF(1000, 130, 70, 1), threshold: 0.5, pressed: true, bound: true},
		// TWO COPIES: 300 raw bytes used and 150 available a copy, so 300 of raw room, fill
		// 0.5; ceiling 500/600 again, and a configured 90 bound by it.
		"a pool of two copies": {percent: 90, size: 2, df: `{"stats":{"total_bytes":1000},"pools":[{"name":` +
			`"billet-cache","stats":{"stored":150,"bytes_used":300,"max_avail":150,"percent_used":0.5}}]}`,
			threshold: 500.0 / 600, bound: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.dfOut, f.osdDump = tc.df, syntheticDump
			if tc.size > 0 {
				f.osdDump = strings.Replace(syntheticDump, `"size":1`, fmt.Sprintf(`"size":%d`, tc.size), 1)
			}
			c := evictingClient(t, f, f.run)
			WithPoolFillPercent(tc.percent)(c)

			report, err := c.EvictUnderPressure(t.Context())
			if err != nil {
				t.Fatalf("EvictUnderPressure: %v", err)
			}

			if math.Abs(report.Threshold-tc.threshold) > 1e-9 || report.Pressed() != tc.pressed ||
				(report.Threshold < report.Target) != tc.bound || report.CeilingUnread != nil {
				t.Errorf("report %+v, want the threshold %v, pressed %t, bound by the ceiling %t", report,
					tc.threshold, tc.pressed, tc.bound)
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
	if !report.Met || report.Evicted != evictToStepLimit || report.Before.Fill != 0.6 || report.After.Fill != 0.2 {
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
