package node

import (
	"context"
	"encoding/base64"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/dispatch"
)

// hintedPlane is a control plane that proves a job early from the run its token
// names (#948): it answers the run it is given provisionally, and the bound
// authority once boundAfter questions have been asked.
type hintedPlane struct {
	mu         sync.Mutex
	run        int64
	boundAfter int
	asked      int
	hints      []int64
}

func (p *hintedPlane) CacheAuthority(ctx context.Context, leaseID string) (dispatch.CacheAuthority, error) {
	return p.CacheAuthorityFor(ctx, leaseID, 0)
}

func (p *hintedPlane) CacheAuthorityFor(_ context.Context, _ string, runHint int64,
) (dispatch.CacheAuthority, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.asked++
	p.hints = append(p.hints, runHint)

	switch {
	case p.boundAfter > 0 && p.asked > p.boundAfter:
		return pullRequestAuthority(), nil
	case runHint == p.run:
		return provisionalAnswer(), nil
	default:
		return unboundAnswer(), nil
	}
}

// provisionalAnswer is the plane's early answer: the run's refs, for reads only.
func provisionalAnswer() dispatch.CacheAuthority {
	return dispatch.CacheAuthority{LeaseID: scopedLease, JobID: "github-job-9", RunID: 31, Owner: "acme",
		Repository: "api", Event: "pull_request", Ref: "refs/pull/7/merge", BaseRef: "refs/heads/release",
		DefaultRef: "refs/heads/main", Proven: true, Provisional: true}
}

// A RESTORE THAT NAMES ITS RUN IS SERVED FROM THE STORE AT ONCE, FOR READS ONLY: the
// plane proves it early, so the call does not wait for JobStarted, and nothing it
// is given can write.
func TestARestoreNamingItsRunIsServedAtOnceForReadsOnly(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31}
		service, session := defaultBranchActions(t, nil, &fakeCacheStore{})
		service.SetAuthorityReader(plane)

		start := time.Now()
		keys, disposition := service.actionsKeysForCall(t.Context(), session, authorityCall{runHint: 31})
		if disposition != "" || time.Since(start) != 0 {
			t.Fatalf("a restore naming its run was %q after %v, want served at once", disposition,
				time.Since(start))
		}
		if len(plane.hints) != 1 || plane.hints[0] != 31 {
			t.Fatalf("the plane was named runs %v, want [31]", plane.hints)
		}
		if got := keys.read("v1"); len(got) != 3 || got[0] != refPrefix("refs/pull/7/merge") {
			t.Fatalf("read the scopes %v, want the pull request's, its base's and the default branch's", got)
		}
		if keys.write != nil {
			t.Fatal("a provisional answer could write")
		}
	})
}

// A SAVE THAT HOLDS ONLY A PROVISIONAL ANSWER WAITS FOR THE BOUND ONE, which is what
// can grant it a write, instead of going to GitHub.
func TestASaveHoldingAProvisionalAnswerWaitsForTheBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 4}
		service, session := defaultBranchActions(t, nil, &fakeCacheStore{})
		service.SetAuthorityReader(plane)

		if _, disposition := service.actionsKeysForCall(t.Context(), session,
			authorityCall{runHint: 31}); disposition != "" {
			t.Fatalf("the restore was %q, want served", disposition)
		}

		start := time.Now()
		keys, disposition := service.actionsKeysForCall(t.Context(), session, authorityCall{write: true})
		if disposition != "" || keys.write == nil {
			t.Fatalf("the save was %q with a write %v, want one that can write", disposition, keys.write != nil)
		}
		// THE RESTORE ASKED ONCE, so the plane binds on the save's fourth poll.
		if waited := time.Since(start); waited != 4*actionsBindingPoll {
			t.Fatalf("the save waited %v, want the four polls until the job was bound", waited)
		}
		// THE RUN IS NAMED ON EVERY QUESTION, so the plane can answer it early again
		// until the job is bound.
		for i, hint := range plane.hints {
			if hint != 31 {
				t.Fatalf("question %d named run %d, want 31", i+1, hint)
			}
		}
	})
}

// THE SAVE'S WAIT IS ONCE A SESSION: a job the plane never binds waits once, and its
// later saves go to GitHub at once rather than each waiting a minute.
func TestASaveWaitsForTheBindingOnlyOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31}
		service, session := defaultBranchActions(t, nil, &fakeCacheStore{})
		service.SetAuthorityReader(plane)

		service.actionsKeysForCall(t.Context(), session, authorityCall{runHint: 31})

		start := time.Now()
		keys, _ := service.actionsKeysForCall(t.Context(), session, authorityCall{write: true})
		if keys.write != nil || time.Since(start) != actionsBindingWait {
			t.Fatalf("the first save could write %v after %v, want no write after the whole wait",
				keys.write != nil, time.Since(start))
		}

		again := time.Now()
		keys, _ = service.actionsKeysForCall(t.Context(), session, authorityCall{write: true})
		if keys.write != nil || time.Since(again) != 0 {
			t.Fatalf("the second save could write %v after %v, want no write and no wait",
				keys.write != nil, time.Since(again))
		}
	})
}

// A JOB WHOSE TOKEN NAMES NO RUN WAITS FOR THE BINDING AS IT ALWAYS DID: the plane is
// never named a run, so it cannot answer early.
func TestAJobNamingNoRunWaitsForTheBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 3}
		service, session := defaultBranchActions(t, nil, &fakeCacheStore{})
		service.SetAuthorityReader(plane)

		start := time.Now()
		if _, ok := service.sessionAuthorityFor(t.Context(), session, authorityCall{}); !ok {
			t.Fatal("the job was not proven once bound")
		}
		if time.Since(start) != 3*actionsBindingPoll {
			t.Fatalf("waited %v, want the three polls until the job was bound", time.Since(start))
		}
		for _, hint := range plane.hints {
			if hint != 0 {
				t.Fatalf("the plane was named run %d by a job that named none", hint)
			}
		}
	})
}

func bearer(payload string) http.Header {
	header := http.Header{}
	header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9."+
		base64.RawURLEncoding.EncodeToString([]byte(payload))+".c2lnbmF0dXJl")

	return header
}

// THE RUN IS READ FROM THE TOKEN'S PAYLOAD ALONE, as a string or a number, and
// anything else names none.
func TestTheRunHintIsTheTokensRunIDClaim(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		header http.Header
		want   int64
	}{
		{"a string claim", bearer(`{"run_id":"46249493048","runner_id":5}`), 46249493048},
		{"a number claim", bearer(`{"run_id":46249493048}`), 46249493048},
		{"a lower-case scheme", func() http.Header {
			h := bearer(`{"run_id":"7"}`)
			h.Set("Authorization", "bearer"+h.Get("Authorization")[len("Bearer"):])

			return h
		}(), 7},
		{"no claim", bearer(`{"runner_id":5}`), 0},
		{"a zero run", bearer(`{"run_id":"0"}`), 0},
		{"a negative run", bearer(`{"run_id":-3}`), 0},
		{"not a number", bearer(`{"run_id":"abc"}`), 0},
		{"not JSON", bearer(`run_id=7`), 0},
		{"not a JWT", http.Header{"Authorization": {"Bearer opaque-token"}}, 0},
		{"basic auth", http.Header{"Authorization": {"Basic dXNlcjpwYXNz"}}, 0},
		{"a token under another scheme", func() http.Header {
			h := bearer(`{"run_id":"7"}`)
			h.Set("Authorization", "Token"+h.Get("Authorization")[len("Bearer"):])

			return h
		}(), 0},
		{"no header", http.Header{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := actionsRunHint(&http.Request{Header: tc.header}); got != tc.want {
				t.Fatalf("read run %d, want %d", got, tc.want)
			}
		})
	}
}
