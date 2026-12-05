package apiwire

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A START IS FOLLOWED UNTIL ITS GUEST SAYS WHAT BECAME OF IT (#1462), every interval and no longer
// than its bound: a show of another start, of this one still starting, of an outcome outside the
// set, or a read its guest did not answer is waited past, and so is a show that fails, asked again;
// one that may no longer be shown ends the follow with its error; and nothing is answered beside an
// outcome it did not settle.
func TestAStartIsFollowedWithinItsBound(t *testing.T) {
	t.Parallel()

	const request = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

	type shown struct {
		agent AgentState
		err   error
	}

	shows := func(answers ...shown) func(context.Context) (*AgentState, error) {
		return func(context.Context) (*AgentState, error) {
			a := answers[0]
			if len(answers) > 1 {
				answers = answers[1:]
			}

			if a.err != nil {
				return nil, a.err
			}

			return &a.agent, nil
		}
	}
	read := func(request, outcome string) shown {
		return shown{agent: AgentState{Read: AgentRead, Session: "up", StartRequest: request, StartOutcome: outcome}}
	}
	refused := fmtStop()

	for name, tc := range map[string]struct {
		shows   []shown
		outcome string
		took    time.Duration
		shown   bool
		stopped bool
	}{
		"settled at once": {shows: []shown{read(request, AgentStartEnded)}, outcome: AgentStartEnded, shown: true},
		"settled later": {shows: []shown{read(request, AgentStartStarting), read(strings.Repeat("ab", 16),
			AgentStartStarted), read(request, AgentStartNotStarted)}, outcome: AgentStartNotStarted,
			took: 2 * time.Second, shown: true},
		"never settled": {shows: []shown{read(request, AgentStartStarting)}, outcome: AgentStartStarting,
			took: 10 * time.Second},
		"an outcome outside the set": {shows: []shown{read(request, "done")}, outcome: AgentStartStarting,
			took: 10 * time.Second},
		"an unknown read": {shows: []shown{{agent: AgentState{Read: AgentUnknown, StartRequest: request,
			StartOutcome: AgentStartStarted}}}, outcome: AgentStartStarting, took: 10 * time.Second},
		"a show that fails, then settles": {shows: []shown{read(request, AgentStartStarting),
			{err: errors.New("503")}, read(request, AgentStartUnknown)}, outcome: AgentStartUnknown,
			took: 2 * time.Second, shown: true},
		"a show that keeps failing": {shows: []shown{{err: errors.New("503")}}, outcome: AgentStartStarting,
			took: 10 * time.Second},
		"a show that may no longer be shown": {shows: []shown{read(request, AgentStartStarting), {err: refused}},
			outcome: AgentStartStarting, took: time.Second, stopped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				begun := time.Now()

				outcome, agent, err := FollowStart(t.Context(), request, shows(tc.shows...), 10*time.Second, time.Second)
				if outcome != tc.outcome || (agent != nil) != tc.shown || errors.Is(err, ErrStopFollowing) != tc.stopped {
					t.Fatalf("followed to %s, agent %+v, %v; want %s, shown %t, stopped %t", outcome, agent, err,
						tc.outcome, tc.shown, tc.stopped)
				}

				if took := time.Since(begun); took != tc.took {
					t.Fatalf("followed for %v, want %v", took, tc.took)
				}
			})
		})
	}

	// NO START NAMED IS NONE SETTLED.
	if _, settled := StartOutcomeOf(&AgentState{Read: AgentRead, StartOutcome: AgentStartStarted}, ""); settled {
		t.Error("a start with no identity was judged settled")
	}
}

// fmtStop is a show refused as one that may no longer be shown, wrapped as a follower wraps it.
func fmtStop() error { return errors.Join(errors.New("404"), ErrStopFollowing) }

// A FOLLOW WHOSE CALLER STOPS ASKING ENDS WITH ITS CALLER'S ERROR, never as its own bound passing:
// a follower whose grant ended is told nothing settled, and no start as followed to its end.
func TestAFollowWhoseCallerStopsAskingSaysSo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		shows := 0

		outcome, agent, err := FollowStart(ctx, "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", func(context.Context) (*AgentState, error) {
			if shows++; shows == 2 {
				cancel()
			}

			return &AgentState{Read: AgentRead, StartRequest: "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", StartOutcome: AgentStartStarting}, nil
		}, time.Minute, time.Second)
		if !errors.Is(err, context.Canceled) || outcome != AgentStartStarting || agent != nil {
			t.Fatalf("a follow whose caller stopped answered %q, %+v, %v; want starting and its error", outcome,
				agent, err)
		}

		// ITS OWN BOUND PASSING IS NO ERROR.
		outcome, _, err = FollowStart(t.Context(), "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", func(context.Context) (*AgentState, error) {
			return &AgentState{Read: AgentRead, StartRequest: "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", StartOutcome: AgentStartStarting}, nil
		}, time.Minute, time.Second)
		if err != nil || outcome != AgentStartStarting {
			t.Fatalf("a follow past its own bound answered %q, %v", outcome, err)
		}
	})
}
