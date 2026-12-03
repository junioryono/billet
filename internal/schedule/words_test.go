package schedule

import (
	"testing"
	"time"
)

// THE DAYS ARE NAMED AS THE EDITOR NAMES THEM.
func TestTheDaysAreNamedAsTheEditorNamesThem(t *testing.T) {
	t.Parallel()

	for d, want := range map[Days]string{
		0:                          "Select at least one day",
		Monday:                     "on Monday",
		Sunday:                     "on Sunday",
		Weekdays:                   "on weekdays",
		Weekends:                   "on weekends",
		AllDays:                    "on Monday to Sunday",
		Monday | Wednesday:         "on 2 days",
		Weekdays &^ Friday:         "on 4 days",
		Weekdays | Saturday:        "on 6 days",
		AllDays | 1<<7:             "on Monday to Sunday",
		Monday | Saturday | Sunday: "on 3 days",
	} {
		if got := DaysLabel(d); got != want {
			t.Errorf("DaysLabel(%07b) = %q, want %q", d, got, want)
		}
	}
}

// A TIME OF DAY READS AS THE EDITOR SHOWS IT, AND A RULE AS ITS ROW.
func TestARuleReadsAsTheEditorsRow(t *testing.T) {
	t.Parallel()

	for at, want := range map[int]string{0: "12:00 AM", 30: "12:30 AM", 540: "9:00 AM", 720: "12:00 PM",
		750: "12:30 PM", 1140: "7:00 PM", 1410: "11:30 PM"} {
		if got := TimeLabel(at); got != want {
			t.Errorf("TimeLabel(%d) = %q, want %q", at, got, want)
		}
	}

	for want, r := range map[string]Rule{
		"Every 1 day on weekdays at 9:00 AM":            {Interval: 1, Unit: UnitDay, Days: Weekdays, At: 540},
		"Every 3 days at 12:00 AM":                      {Interval: 3, Unit: UnitDay},
		"Every 2 weeks on Monday at 7:00 PM":            {Interval: 2, Unit: UnitWeek, Days: Monday, At: 1140},
		"Every 1 week on 2 days at 9:30 AM":             {Interval: 1, Unit: UnitWeek, Days: Monday | Friday, At: 570},
		"Every 1 month on the first Monday at 9:00 AM":  {Interval: 1, Unit: UnitMonth, Position: PositionFirst, Kind: KindMonday, At: 540},
		"Every 6 months on the last weekday at 5:00 PM": {Interval: 6, Unit: UnitMonth, Position: PositionLast, Kind: KindWeekday, At: 1020},
	} {
		if got := r.Describe(); got != want {
			t.Errorf("Describe(%+v) = %q, want %q", r, got, want)
		}
	}
}

// HOW FAR THE NEXT RUN IS READS AS THE EDITOR'S RELATIVE TIME: each threshold met at its
// boundary and passed just after it, with its rounding.
func TestHowFarTheNextRunIsReadsAsTheEditorsWords(t *testing.T) {
	t.Parallel()

	from := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	for d, want := range map[time.Duration]string{
		30 * time.Second:     "in a few seconds",
		44 * time.Second:     "in a few seconds",
		45 * time.Second:     "in a minute",
		89 * time.Second:     "in a minute",
		90 * time.Second:     "in 2 minutes",
		44 * time.Minute:     "in 44 minutes",
		45 * time.Minute:     "in an hour",
		89 * time.Minute:     "in an hour",
		90 * time.Minute:     "in 2 hours",
		14 * time.Hour:       "in 14 hours",
		21 * time.Hour:       "in 21 hours",
		22 * time.Hour:       "in a day",
		35 * time.Hour:       "in a day",
		36 * time.Hour:       "in 2 days",
		25 * 24 * time.Hour:  "in 25 days",
		26 * 24 * time.Hour:  "in a month",
		45 * 24 * time.Hour:  "in a month",
		46 * 24 * time.Hour:  "in 2 months", // January 17th: 1.5 months, rounded up
		60 * 24 * time.Hour:  "in 2 months",
		300 * 24 * time.Hour: "in 10 months",
		340 * 24 * time.Hour: "in a year",
		-30 * time.Second:    "a few seconds ago",
		-14 * time.Hour:      "14 hours ago",
	} {
		if got := Relative(from, from.Add(d)); got != want {
			t.Errorf("Relative(%v) = %q, want %q", d, got, want)
		}
	}
}

// A MONTH IS COUNTED AS THE EDITOR COUNTS IT, its day held to a shorter month's last.
func TestAMonthIsCountedAsTheEditorCountsIt(t *testing.T) {
	t.Parallel()

	jan31 := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

	if got := addMonths(jan31, 1); !got.Equal(time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("January 31st and a month is %v, want February 28th", got)
	}

	if got := monthDiff(jan31, time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)); got != 2 {
		t.Errorf("January 31st to March 31st is %v months, want 2", got)
	}

	if got := monthDiff(time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC), jan31); got != -2 {
		t.Errorf("March 31st back to January 31st is %v months, want -2", got)
	}
}
