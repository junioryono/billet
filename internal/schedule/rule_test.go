package schedule

import (
	"strings"
	"testing"
	"time"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()

	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}

	return loc
}

// THE NEXT SLOT IS THE REFERENCE EDITOR'S, as measured on 2026-12-02 from a schedule begun on
// Wednesday at 19:00 Pacific: each interval counted from the anchor's day, week (Monday its
// first) or month, and a slot before the anchor never one.
func TestTheNextSlotIsTheReferencesMeasuredOne(t *testing.T) {
	t.Parallel()

	la := zone(t, "America/Los_Angeles")
	anchor := time.Date(2026, 12, 2, 19, 0, 0, 0, la)
	at := 19 * 60

	for name, c := range map[string]struct {
		rule Rule
		want time.Time
	}{
		"weekly on Monday": {Rule{Interval: 1, Unit: UnitWeek, Days: Monday, At: at},
			time.Date(2026, 12, 7, 19, 0, 0, 0, la)},
		"every 2 weeks on Monday": {Rule{Interval: 2, Unit: UnitWeek, Days: Monday, At: at},
			time.Date(2026, 12, 14, 19, 0, 0, 0, la)},
		"every 3 weeks on Monday": {Rule{Interval: 3, Unit: UnitWeek, Days: Monday, At: at},
			time.Date(2026, 12, 21, 19, 0, 0, 0, la)},
		"monthly on the first Monday": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionFirst,
			Kind: KindMonday, At: at}, time.Date(2026, 12, 7, 19, 0, 0, 0, la)},
		"monthly on the fourth Friday": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionFourth,
			Kind: KindFriday, At: at}, time.Date(2026, 12, 25, 19, 0, 0, 0, la)},
		"monthly on the last Sunday": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionLast,
			Kind: KindSunday, At: at}, time.Date(2026, 12, 27, 19, 0, 0, 0, la)},
		"monthly on the first day": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionFirst, Kind: KindDay,
			At: at}, time.Date(2027, 1, 1, 19, 0, 0, 0, la)},
		"every 2 days": {Rule{Interval: 2, Unit: UnitDay, At: at}, time.Date(2026, 12, 4, 19, 0, 0, 0, la)},
		"daily on weekdays": {Rule{Interval: 1, Unit: UnitDay, Days: Weekdays, At: at},
			time.Date(2026, 12, 3, 19, 0, 0, 0, la)},
		"daily on weekends": {Rule{Interval: 1, Unit: UnitDay, Days: Weekends, At: at},
			time.Date(2026, 12, 5, 19, 0, 0, 0, la)},
		"monthly on the last weekday": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionLast,
			Kind: KindWeekday, At: at}, time.Date(2026, 12, 31, 19, 0, 0, 0, la)},
		"every 2 months on the first Monday": {Rule{Interval: 2, Unit: UnitMonth, Position: PositionFirst,
			Kind: KindMonday, At: at}, time.Date(2026, 12, 7, 19, 0, 0, 0, la)},
	} {
		got, ok := c.rule.Next(anchor, anchor, la)
		if !ok || !got.Equal(c.want) {
			t.Errorf("%s: Next = %v (%t), want %v", name, got, ok, c.want)
		}
	}
}

// AN INTERVAL COUNTS FROM THE ANCHOR, NEVER FROM THE LAST SLOT ASKED: the slot after one is the
// next of the same series, so slots never drift.
func TestSlotsKeepTheirSeries(t *testing.T) {
	t.Parallel()

	la := zone(t, "America/Los_Angeles")
	anchor := time.Date(2026, 12, 2, 19, 0, 0, 0, la)

	for name, c := range map[string]struct {
		rule Rule
		want []time.Time
	}{
		"every 2 weeks on Monday and Thursday": {Rule{Interval: 2, Unit: UnitWeek, Days: Monday | Thursday, At: 540},
			[]time.Time{time.Date(2026, 12, 3, 9, 0, 0, 0, la), time.Date(2026, 12, 14, 9, 0, 0, 0, la),
				time.Date(2026, 12, 17, 9, 0, 0, 0, la), time.Date(2026, 12, 28, 9, 0, 0, 0, la)}},
		"every 3 days": {Rule{Interval: 3, Unit: UnitDay, At: 1200}, []time.Time{
			time.Date(2026, 12, 2, 20, 0, 0, 0, la), time.Date(2026, 12, 5, 20, 0, 0, 0, la),
			time.Date(2026, 12, 8, 20, 0, 0, 0, la)}},
		"every 5 months on the second Tuesday": {Rule{Interval: 5, Unit: UnitMonth, Position: PositionSecond,
			Kind: KindTuesday, At: 0}, []time.Time{time.Date(2026, 12, 8, 0, 0, 0, 0, la),
			time.Date(2027, 5, 11, 0, 0, 0, 0, la), time.Date(2027, 10, 12, 0, 0, 0, 0, la)}},
	} {
		after := anchor
		for i, want := range c.want {
			got, ok := c.rule.Next(anchor, after, la)
			if !ok || !got.Equal(want) {
				t.Errorf("%s: slot %d = %v (%t), want %v", name, i, got, ok, want)

				break
			}

			after = got
		}
	}
}

// NO SLOT COMES BEFORE THE SCHEDULE BEGAN, however early it is asked: the anchor's own day at
// a time before the anchor is no slot.
func TestNoSlotComesBeforeTheAnchor(t *testing.T) {
	t.Parallel()

	la := zone(t, "America/Los_Angeles")
	anchor := time.Date(2026, 12, 2, 19, 0, 0, 0, la)
	r := Rule{Interval: 2, Unit: UnitDay, At: 9 * 60}

	got, ok := r.Next(anchor, anchor.Add(-48*time.Hour), la)
	if want := time.Date(2026, 12, 4, 9, 0, 0, 0, la); !ok || !got.Equal(want) {
		t.Errorf("asked before the anchor, Next = %v (%t), want %v", got, ok, want)
	}
}

// A CHANGE OF CLOCK NEITHER LOSES A DAY'S SLOT NOR GIVES IT TWO: a time the change skips is one
// instant, a time it repeats is one instant, and the slots go on in order.
func TestAChangeOfClockKeepsOneSlotADay(t *testing.T) {
	t.Parallel()

	ny := zone(t, "America/New_York")
	anchor := time.Date(2027, 3, 12, 0, 0, 0, 0, ny)

	for name, at := range map[string]int{"a time the spring change skips": 2*60 + 30, "an ordinary time": 9 * 60} {
		r := Rule{Interval: 1, Unit: UnitDay, Days: AllDays, At: at}
		after := anchor

		for day := range 4 {
			got, ok := r.Next(anchor, after, ny)
			if !ok || !got.After(after) {
				t.Fatalf("%s: day %d's slot is %v (%t), not after %v", name, day, got, ok, after)
			}

			if want := 12 + day; got.Day() != want {
				t.Errorf("%s: day %d's slot is on the %d, want the %d", name, day, got.Day(), want)
			}

			after = got
		}
	}

	// THE AUTUMN CHANGE REPEATS 1:30; its slot is one instant of the two.
	fall := time.Date(2027, 11, 6, 12, 0, 0, 0, ny)
	r := Rule{Interval: 1, Unit: UnitDay, Days: AllDays, At: 90}

	first, ok := r.Next(fall, fall, ny)
	if !ok || first.Day() != 7 {
		t.Fatalf("the repeated time's slot is %v (%t)", first, ok)
	}

	if second, ok := r.Next(fall, first, ny); !ok || second.Day() != 8 {
		t.Errorf("the slot after a repeated time is %v (%t), want the next day's", second, ok)
	}
}

// A RULE IS ONE THE EDITOR CAN MAKE, OR REFUSED, naming why; and one refused has no slot.
func TestARuleIsOneTheEditorCanMake(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		rule Rule
		want string
	}{
		"daily on weekdays": {Rule{Interval: 1, Unit: UnitDay, Days: Weekdays, At: 540}, ""},
		"every 12 months":   {Rule{Interval: 12, Unit: UnitMonth, Position: PositionLast, Kind: KindDay}, ""},
		"interval 0":        {Rule{Interval: 0, Unit: UnitWeek, Days: Monday}, "interval"},
		"interval 13":       {Rule{Interval: 13, Unit: UnitWeek, Days: Monday}, "interval"},
		"a quarter past":    {Rule{Interval: 1, Unit: UnitWeek, Days: Monday, At: 15}, "half hour"},
		"midnight's end":    {Rule{Interval: 1, Unit: UnitWeek, Days: Monday, At: 1440}, "half hour"},
		"no day":            {Rule{Interval: 1, Unit: UnitWeek}, "at least one day"},
		"daily with no day": {Rule{Interval: 1, Unit: UnitDay}, "at least one day"},
		"days every 2 days": {Rule{Interval: 2, Unit: UnitDay, Days: Monday}, "names none"},
		"a weekly position": {Rule{Interval: 1, Unit: UnitWeek, Days: Monday, Position: PositionFirst}, "position"},
		"a fifth Monday":    {Rule{Interval: 1, Unit: UnitMonth, Position: "fifth", Kind: KindMonday}, "position"},
		"a monthly holiday": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionFirst, Kind: "holiday"}, "counts"},
		"monthly with days": {Rule{Interval: 1, Unit: UnitMonth, Position: PositionFirst, Kind: KindDay, Days: Monday}, "no weekdays"},
		"a yearly rule":     {Rule{Interval: 1, Unit: "year"}, "unit"},
		"an eighth day":     {Rule{Interval: 1, Unit: UnitWeek, Days: 1 << 7}, "weekdays"},
	} {
		err := c.rule.Check()

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: Check = %v, want a refusal naming %q", name, err, c.want)
		}

		if _, ok := c.rule.Next(time.Now(), time.Now(), time.UTC); ok != (c.want == "") {
			t.Errorf("%s: Next answered %t for a rule Check judged %v", name, ok, err)
		}
	}
}

// A UNIT CHANGE GIVES THE EDITOR'S DAYS: weekdays for a day, Monday for a week, the first
// Monday for a month, and none for a day past an interval of 1.
func TestAUnitChangeGivesTheEditorsDays(t *testing.T) {
	t.Parallel()

	base := Rule{Interval: 1, Unit: UnitWeek, Days: Friday | Saturday, At: 540}

	for name, c := range map[string]struct {
		got, want Rule
	}{
		"to day":          {base.WithUnit(UnitDay), Rule{Interval: 1, Unit: UnitDay, Days: Weekdays, At: 540}},
		"to week":         {base.WithUnit(UnitWeek), Rule{Interval: 1, Unit: UnitWeek, Days: Monday, At: 540}},
		"to month":        {base.WithUnit(UnitMonth), Rule{Interval: 1, Unit: UnitMonth, Position: PositionFirst, Kind: KindMonday, At: 540}},
		"to every 3 days": {Rule{Interval: 3, Unit: UnitWeek, Days: Monday}.WithUnit(UnitDay), Rule{Interval: 3, Unit: UnitDay}},
	} {
		if c.got != c.want {
			t.Errorf("%s: %+v, want %+v", name, c.got, c.want)
		}

		if err := c.got.Check(); err != nil {
			t.Errorf("%s: the editor's rule is refused: %v", name, err)
		}
	}
}
