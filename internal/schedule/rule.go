// Package schedule is the words a workspace schedule is described in (#1321): when it runs
// (a Rule, and the next slot it names), what one run of it may be (its states, its outcome
// and why), what its owner may hold (its quotas and the one rule that admits against them),
// and the words a person reads it in. A schedule records its owner's request in advance to
// open a workspace and start its coding agent on a prompt, on a calendar the deployment's
// timezone keeps.
//
// It is a leaf of the standard library: the ledger's rows and every write are
// internal/alloc's, and carrying a run out (the workspace, the agent, its end) is
// internal/schedulectl's.
package schedule

import (
	"errors"
	"fmt"
	"time"
)

// Unit is what a rule's interval counts.
type Unit string

// The units a rule counts in, as the editor offers them.
const (
	UnitDay   Unit = "day"
	UnitWeek  Unit = "week"
	UnitMonth Unit = "month"
)

// Days is a set of weekdays, Monday the lowest bit.
type Days uint8

// The weekdays, and the sets the editor names.
const (
	Monday Days = 1 << iota
	Tuesday
	Wednesday
	Thursday
	Friday
	Saturday
	Sunday

	Weekdays = Monday | Tuesday | Wednesday | Thursday | Friday
	Weekends = Saturday | Sunday
	AllDays  = Weekdays | Weekends
)

// Has says d holds w's weekday.
func (d Days) Has(w time.Weekday) bool { return d&dayOf(w) != 0 }

// dayOf is w as a member of Days.
func dayOf(w time.Weekday) Days {
	// time.Weekday is Sunday zero; Days is Monday first.
	return Days(1) << ((int(w) + 6) % 7)
}

// Position is which matching day of a month a monthly rule names.
type Position string

// The positions, as the editor offers them.
const (
	PositionFirst  Position = "first"
	PositionSecond Position = "second"
	PositionThird  Position = "third"
	PositionFourth Position = "fourth"
	PositionLast   Position = "last"
)

// positions is each position's index among a month's matching days, the last -1.
var positions = map[Position]int{PositionFirst: 0, PositionSecond: 1, PositionThird: 2, PositionFourth: 3,
	PositionLast: -1}

// DayKind is the kind of day a monthly rule's position counts among: one weekday, any day,
// or a day from Monday to Friday.
type DayKind string

// The kinds of day, as the editor offers them.
const (
	KindMonday    DayKind = "monday"
	KindTuesday   DayKind = "tuesday"
	KindWednesday DayKind = "wednesday"
	KindThursday  DayKind = "thursday"
	KindFriday    DayKind = "friday"
	KindSaturday  DayKind = "saturday"
	KindSunday    DayKind = "sunday"
	KindDay       DayKind = "day"
	KindWeekday   DayKind = "weekday"
)

// kinds is the days each kind counts.
var kinds = map[DayKind]Days{KindMonday: Monday, KindTuesday: Tuesday, KindWednesday: Wednesday,
	KindThursday: Thursday, KindFriday: Friday, KindSaturday: Saturday, KindSunday: Sunday, KindDay: AllDays,
	KindWeekday: Weekdays}

// The bounds of a rule.
const (
	// MaxInterval is the largest interval the editor offers.
	MaxInterval = 12
	// AtStep is the step of a run's time of day, in minutes: the editor offers the day's 48
	// half hours.
	AtStep = 30
	// minutesInDay bounds At.
	minutesInDay = 24 * 60
)

// Rule is when a schedule runs: every Interval Units, on the days it names, at At minutes
// past midnight in the deployment's timezone.
//
//   - A day rule of interval 1 runs on the Days it names; past 1 it names none and runs every
//     Interval days whatever their weekday.
//   - A week rule runs on the Days it names, in every Interval-th week, a week beginning on
//     Monday.
//   - A month rule runs on the Position-th day of Kind in every Interval-th month.
//
// Intervals count from the schedule's anchor: its day, its week or its month.
type Rule struct {
	Interval int
	Unit     Unit
	Days     Days
	Position Position
	Kind     DayKind
	At       int
}

// Check says r is a rule billet keeps, naming the first thing that is not.
func (r Rule) Check() error {
	switch {
	case r.Interval < 1 || r.Interval > MaxInterval:
		return fmt.Errorf("schedule: a rule's interval is 1 to %d, not %d", MaxInterval, r.Interval)
	case r.At < 0 || r.At >= minutesInDay || r.At%AtStep != 0:
		return fmt.Errorf("schedule: a rule's time is a half hour of the day, not minute %d", r.At)
	case r.Days&^AllDays != 0:
		return errors.New("schedule: a rule's days are weekdays from Monday to Sunday")
	}

	switch r.Unit {
	case UnitDay:
		switch {
		case r.Position != "" || r.Kind != "":
			return errors.New("schedule: a daily rule names no position in a month")
		case r.Interval == 1 && r.Days == 0:
			return errors.New("schedule: a daily rule names at least one day")
		case r.Interval > 1 && r.Days != 0:
			return errors.New("schedule: a rule every few days runs whatever the weekday, and names none")
		}
	case UnitWeek:
		switch {
		case r.Position != "" || r.Kind != "":
			return errors.New("schedule: a weekly rule names no position in a month")
		case r.Days == 0:
			return errors.New("schedule: a weekly rule names at least one day")
		}
	case UnitMonth:
		if _, ok := positions[r.Position]; !ok {
			return fmt.Errorf("schedule: a monthly rule's position is first, second, third, fourth or last, not %q",
				bounded(string(r.Position)))
		}

		if _, ok := kinds[r.Kind]; !ok {
			return fmt.Errorf("schedule: a monthly rule counts a weekday, day or weekday, not %q",
				bounded(string(r.Kind)))
		}

		if r.Days != 0 {
			return errors.New("schedule: a monthly rule names its day by position, and no weekdays")
		}
	default:
		return fmt.Errorf("schedule: a rule's unit is day, week or month, not %q", bounded(string(r.Unit)))
	}

	return nil
}

// WithUnit is r counted in u, with the days the editor gives a rule changed to it: a day
// rule weekdays, a week rule Monday, a month rule the first Monday; and a day rule past an
// interval of 1 no days.
func (r Rule) WithUnit(u Unit) Rule {
	r.Unit, r.Days, r.Position, r.Kind = u, 0, "", ""

	switch u {
	case UnitDay:
		if r.Interval <= 1 {
			r.Days = Weekdays
		}
	case UnitWeek:
		r.Days = Monday
	case UnitMonth:
		r.Position, r.Kind = PositionFirst, KindMonday
	}

	return r
}

// searchDays bounds how far Next looks: past the longest gap any rule has, twelve months
// and a month's days.
const searchDays = 14 * 31

// Next is r's first slot after after, and at or after anchor, the schedule's start, its
// time of day read in loc; false when it has none within searchDays (a rule that Check
// refuses). A time of day that a change of clock skips or repeats in loc is whichever
// instant time.Date gives it, which is one instant a slot, and later slots later.
func (r Rule) Next(anchor, after time.Time, loc *time.Location) (time.Time, bool) {
	if r.Check() != nil {
		return time.Time{}, false
	}

	a := anchor.In(loc)
	from := after.In(loc)

	if from.Before(a) {
		from = a
	}

	start := civil(from)
	origin := civil(a)

	for i := range searchDays {
		day := start + i
		if !r.matches(day, origin) {
			continue
		}

		y, m, d := dateOf(day)

		slot := time.Date(y, m, d, r.At/60, r.At%60, 0, 0, loc)
		if !slot.Before(anchor) && slot.After(after) {
			return slot, true
		}
	}

	return time.Time{}, false
}

// matches says the civil day day is one of r's, its intervals counted from origin's.
func (r Rule) matches(day, origin int) bool {
	y, m, d := dateOf(day)
	weekday := time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Weekday()

	switch r.Unit {
	case UnitDay:
		if (day-origin)%r.Interval != 0 {
			return false
		}

		return r.Interval > 1 || r.Days.Has(weekday)
	case UnitWeek:
		if (monday(day)-monday(origin))/7%r.Interval != 0 {
			return false
		}

		return r.Days.Has(weekday)
	case UnitMonth:
		oy, om, _ := dateOf(origin)
		if ((y-oy)*12+int(m-om))%r.Interval != 0 {
			return false
		}

		return chosen(y, m, r.Position, r.Kind) == d
	}

	return false
}

// chosen is the day of y's month m that position names among its days of kind, or 0 when
// the month has no such day.
func chosen(y int, m time.Month, position Position, kind DayKind) int {
	want, last := kinds[kind], daysIn(y, m)

	var days []int

	for d := 1; d <= last; d++ {
		if want.Has(time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Weekday()) {
			days = append(days, d)
		}
	}

	i := positions[position]
	if i < 0 {
		i = len(days) + i
	}

	if i < 0 || i >= len(days) {
		return 0
	}

	return days[i]
}

// daysIn is how many days y's month m has.
func daysIn(y int, m time.Month) int {
	return time.Date(y, m+1, 0, 12, 0, 0, 0, time.UTC).Day()
}

// civil is t's calendar day, read where t is, as a count of days: one a day, whatever the
// clock does that day.
func civil(t time.Time) int {
	return int(time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, time.UTC).Unix() / 86400)
}

// dateOf is the date of civil day day.
func dateOf(day int) (int, time.Month, int) {
	t := time.Unix(int64(day)*86400+12*3600, 0).UTC()

	return t.Year(), t.Month(), t.Day()
}

// monday is the civil day of the Monday that begins day's week.
func monday(day int) int {
	y, m, d := dateOf(day)

	return day - (int(time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Weekday())+6)%7
}

// bounded is s cut for an error's words.
func bounded(s string) string {
	const limit = 32

	if len(s) > limit {
		return s[:limit] + "..."
	}

	return s
}
