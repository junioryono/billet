package schedule

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// dayNames are the weekdays' names, Monday first, as Days orders them.
var dayNames = [7]string{time.Monday.String(), time.Tuesday.String(), time.Wednesday.String(),
	time.Thursday.String(), time.Friday.String(), time.Saturday.String(), time.Sunday.String()}

// DaysLabel is how the editor names a rule's days: a weekday by its name, weekdays and
// weekends by those words, every day as "Monday to Sunday", any other set by its count, and
// none as the prompt to choose one.
func DaysLabel(d Days) string {
	switch d &= AllDays; d {
	case 0:
		return "Select at least one day"
	case Weekdays:
		return "on weekdays"
	case Weekends:
		return "on weekends"
	case AllDays:
		return "on Monday to Sunday"
	}

	count, name := 0, ""

	for i, n := range dayNames {
		if d&(Days(1)<<i) != 0 {
			count, name = count+1, n
		}
	}

	if count == 1 {
		return "on " + name
	}

	return "on " + strconv.Itoa(count) + " days"
}

// TimeLabel is minute of day at as the editor shows it: "9:00 AM", "12:30 PM".
func TimeLabel(at int) string {
	hour, minute := at/60%24, at%60

	half := "AM"
	if hour >= 12 {
		half = "PM"
	}

	if hour %= 12; hour == 0 {
		hour = 12
	}

	return fmt.Sprintf("%d:%02d %s", hour, minute, half)
}

// kindNames are each kind of day's words in a monthly rule.
var kindNames = map[DayKind]string{KindMonday: dayNames[0], KindTuesday: dayNames[1], KindWednesday: dayNames[2],
	KindThursday: dayNames[3], KindFriday: dayNames[4], KindSaturday: dayNames[5], KindSunday: dayNames[6],
	KindDay: "day", KindWeekday: "weekday"}

// Describe is r as the editor's row reads: "Every 1 day on weekdays at 9:00 AM", "Every 2
// weeks on Monday at 9:00 AM", "Every 1 month on the first Monday at 9:00 AM".
func (r Rule) Describe() string {
	var b strings.Builder

	b.WriteString("Every " + strconv.Itoa(r.Interval) + " " + string(r.Unit))

	if r.Interval != 1 {
		b.WriteString("s")
	}

	switch {
	case r.Unit == UnitMonth:
		b.WriteString(" on the " + string(r.Position) + " " + kindNames[r.Kind])
	case r.Unit == UnitDay && r.Interval > 1:
	default:
		b.WriteString(" " + DaysLabel(r.Days))
	}

	b.WriteString(" at " + TimeLabel(r.At))

	return b.String()
}

// relativeStep is one of the editor's thresholds: below limit (rounded) of unit, the words
// say one or many of it.
type relativeStep struct {
	one, many string
	limit     float64
	diff      func(from, to time.Time) float64
}

// steps are dayjs's relative-time thresholds, the editor's, in its order: each unit's count
// is rounded, and the first whose rounded count is within its limit gives the words, a
// count of at most 1 taking the step before it.
var steps = []relativeStep{
	{one: "a few seconds", limit: 44, diff: func(f, t time.Time) float64 { return t.Sub(f).Seconds() }},
	{one: "a minute", limit: 89},
	{many: "%d minutes", limit: 44, diff: func(f, t time.Time) float64 { return t.Sub(f).Minutes() }},
	{one: "an hour", limit: 89},
	{many: "%d hours", limit: 21, diff: func(f, t time.Time) float64 { return t.Sub(f).Hours() }},
	{one: "a day", limit: 35},
	{many: "%d days", limit: 25, diff: dayDiff},
	{one: "a month", limit: 45},
	{many: "%d months", limit: 10, diff: monthDiff},
	{one: "a year", limit: 17},
	{many: "%d years", diff: func(f, t time.Time) float64 { return monthDiff(f, t) / 12 }},
}

// Relative is how far to is from from in the editor's words, "in 14 hours", "in a day",
// "in a few seconds": its rounding and thresholds, so the next run reads as the reference
// shows it. A to before from is "a few seconds ago" and so on.
func Relative(from, to time.Time) string {
	var count float64

	for i, s := range steps {
		if s.diff != nil {
			count = s.diff(from, to)
		}

		n := math.Round(math.Abs(count))
		if s.limit != 0 && n > s.limit {
			continue
		}

		if n <= 1 && i > 0 {
			s = steps[i-1]
		}

		words := s.one
		if s.many != "" {
			words = fmt.Sprintf(s.many, int(n))
		}

		if count < 0 {
			return words + " ago"
		}

		return "in " + words
	}

	return ""
}

// dayDiff is how many days to is after from, as dayjs counts them: the instants' difference
// less any change of the zone's offset between them.
func dayDiff(from, to time.Time) float64 {
	_, fo := from.Zone()
	_, toff := to.Zone()

	return (to.Sub(from) + time.Duration(toff-fo)*time.Second).Hours() / 24
}

// monthDiff is how many months to is after from, as dayjs counts them: whole calendar
// months, and the part of the month the rest is.
func monthDiff(from, to time.Time) float64 {
	if to.Day() < from.Day() {
		return -monthDiff(to, from)
	}

	whole := (from.Year()-to.Year())*12 + int(from.Month()-to.Month())
	anchor := addMonths(to, whole)

	before := from.Before(anchor)

	step := 1
	if before {
		step = -1
	}

	other := addMonths(to, whole+step)

	span := other.Sub(anchor)
	if before {
		span = anchor.Sub(other)
	}

	if span == 0 {
		return -float64(whole)
	}

	return -(float64(whole) + float64(from.Sub(anchor))/float64(span))
}

// addMonths is t n months on, its day held to the last of a shorter month, as dayjs adds
// them (time.AddDate would carry January 31st into March).
func addMonths(t time.Time, n int) time.Time {
	first := time.Date(t.Year(), t.Month()+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(),
		t.Location())

	return first.AddDate(0, 0, min(t.Day(), daysIn(first.Year(), first.Month()))-1)
}
