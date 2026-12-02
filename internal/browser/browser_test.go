package browser

import (
	"testing"
	"time"
)

// A TIMEOUT ASKS ONLY OF A SESSION THAT MAY STILL BE ASKED, AND SAYS WHICH: a start not
// proved by its bound, a deadline passed, an idle running session; never one already
// asked or ended, and never an idle timeout of one still starting.
func TestATimeoutAsksForTheReleaseItIsFor(t *testing.T) {
	t.Parallel()

	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	base := Session{State: StateRunning, CreatedAt: created, LastActivity: created.Add(time.Minute),
		IdleTimeout: 5 * time.Minute, Deadline: created.Add(time.Hour), StartBy: created.Add(2 * time.Minute)}

	cases := []struct {
		name string
		edit func(*Session)
		at   time.Duration
		want ReleaseReason
	}{
		{"running and active", func(*Session) {}, 3 * time.Minute, ""},
		{"idle from its last activity", func(*Session) {}, 6 * time.Minute, ReleaseIdleTimeout},
		{"idle from its creation when it had none", func(s *Session) { s.LastActivity = time.Time{} },
			5 * time.Minute, ReleaseIdleTimeout},
		// FROM ITS LAST ACTIVITY, NOT ITS CREATION: five minutes after creation, but only
		// four and a half after it was last used.
		{"active a minute in, five and a half minutes after creation", func(*Session) {}, 5*time.Minute + 30*time.Second,
			""},
		// AND NOT FROM THE ZERO TIME when it had none.
		{"no activity yet, four minutes in", func(s *Session) { s.LastActivity = time.Time{} }, 4 * time.Minute, ""},
		{"past its deadline", func(s *Session) { s.LastActivity = created.Add(59 * time.Minute) }, time.Hour,
			ReleaseAbsoluteTimeout},
		{"starting past its bound", func(s *Session) { s.State = StateStarting }, 2 * time.Minute,
			ReleaseFailedStart},
		{"starting is never idle", func(s *Session) { s.State, s.StartBy = StateStarting, created.Add(time.Hour) },
			10 * time.Minute, ""},
		{"already asked", func(s *Session) { s.Request = RequestRelease }, 2 * time.Hour, ""},
		{"releasing", func(s *Session) { s.State = StateReleasing }, 2 * time.Hour, ""},
		{"ended", func(s *Session) { s.State = StateReleased }, 2 * time.Hour, ""},
	}

	for _, tc := range cases {
		s := base
		tc.edit(&s)

		got, due := s.Due(created.Add(tc.at))
		if got != tc.want || due != (tc.want != "") {
			t.Errorf("%s: Due = %q, %t; want %q", tc.name, got, due, tc.want)
		}
	}
}

// THE VOCABULARIES ARE CLOSED, and the zero request is none.
func TestTheVocabulariesAreClosed(t *testing.T) {
	t.Parallel()

	for _, s := range []State{StateStarting, StateRunning, StateReleasing, StateReleased, StateFailed} {
		if !s.Valid() {
			t.Errorf("state %q is not valid", s)
		}
	}

	if State("suspended").Valid() || Request("suspend").Valid() || ReleaseReason("").Valid() {
		t.Error("a word outside the vocabulary is valid")
	}

	if !RequestNone.Valid() || StateRunning.Terminal() || !StateFailed.Terminal() {
		t.Error("the zero request or the terminal states are wrong")
	}
}
