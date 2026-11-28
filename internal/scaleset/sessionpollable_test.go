package scaleset

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/server"
)

const unusableSessionID = "3a2b1c00-0000-4000-8000-0000000000aa"

// A SESSION GITHUB OPENS THAT CANNOT BE POLLED IS REFUSED, AND CLOSED.
//
// Measured on 2026-11-27: GitHub's broker answered an open with a session whose
// message queue URL was empty, and every poll of it failed within a second with
// `unsupported protocol scheme ""` (#943). Refused as ErrSessionUnusable, the
// control plane opens another soon; closed, it does not hold the scale set
// against that open. Neither the URL nor the token is quoted.
func TestASessionThatCannotBePolledIsRefusedAndClosed(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		url   func(base string) string
		token string
		says  string
	}{
		"no queue URL": {
			url: func(string) string { return "" }, token: "queue-token-secret",
			says: "it has no message queue URL",
		},
		"a relative URL": {
			url: func(string) string { return "/messages" }, token: "queue-token-secret",
			says: "not an absolute http(s) URL",
		},
		"no scheme or host": {
			url: func(string) string { return "messages.example" }, token: "queue-token-secret",
			says: "not an absolute http(s) URL",
		},
		"no queue token": {
			url: func(base string) string { return base + "/messages" }, token: "",
			says: "it has no message queue token",
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				closed atomic.Int32
				polled atomic.Int32
				fake   *fakeActions
			)

			fake = newFakeActions(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
					writeJSON(t, w, map[string]any{
						"sessionId":               unusableSessionID,
						"ownerName":               "billet-test",
						"runnerScaleSet":          scaleSetJSON(1),
						"messageQueueUrl":         c.url(fake.URL),
						"messageQueueAccessToken": c.token,
						"statistics":              map[string]any{},
					})
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/sessions/"+unusableSessionID):
					closed.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case strings.HasPrefix(r.URL.Path, "/messages"):
					polled.Add(1)
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})

			client, err := New(fake.config(t), nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			sess, err := client.Session(t.Context(), 1, "billet-test")
			if err == nil {
				t.Fatalf("a session with %s was accepted: %+v", name, sess)
			}

			if !errors.Is(err, server.ErrSessionUnusable) {
				t.Errorf("a session with %s came back as %v, want ErrSessionUnusable, which "+
					"the control plane opens again rather than reports", name, err)
			}

			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("the refusal of a session with %s does not say %q: %v", name, c.says, err)
			}

			if strings.Contains(err.Error(), "queue-token-secret") || strings.Contains(err.Error(), "messages.example") {
				t.Errorf("the refusal quotes what GitHub sent: %v", err)
			}

			if got := closed.Load(); got != 1 {
				t.Errorf("the refused session was closed %d times, want once, so it does not "+
					"hold the scale set against the next open", got)
			}

			if got := polled.Load(); got != 0 {
				t.Errorf("the refused session was polled %d times", got)
			}
		})
	}
}

// AND ONE THAT LOSES ITS URL MID-LIFE SAYS SO. The vendored client replaces the
// session with whatever a refresh returns, so a poll answered 401 is refreshed into
// a session with no URL, and the retried poll fails as one with no scheme. The
// error names the cause for the poll recovery's log.
func TestAPollOfASessionThatLostItsURLNamesTheCause(t *testing.T) {
	t.Parallel()

	var fake *fakeActions

	session := func(url string) map[string]any {
		return map[string]any{
			"sessionId":               unusableSessionID,
			"ownerName":               "billet-test",
			"runnerScaleSet":          scaleSetJSON(1),
			"messageQueueUrl":         url,
			"messageQueueAccessToken": "queue-token",
			"statistics":              map[string]any{},
		}
	}

	fake = newFakeActions(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			writeJSON(t, w, session(fake.URL+"/messages"))
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/sessions/"+unusableSessionID):
			writeJSON(t, w, session(""))
		case strings.HasPrefix(r.URL.Path, "/messages"):
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client, err := New(fake.config(t), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sess, err := client.Session(t.Context(), 1, "billet-test")
	if err != nil {
		t.Fatalf("Session: %v", err)
	}

	_, err = sess.GetMessage(t.Context(), 0, 1)
	if !errors.Is(err, server.ErrSessionUnusable) {
		t.Fatalf("a poll of a session refreshed into one with no URL = %v, want it named "+
			"ErrSessionUnusable", err)
	}
}

// A CLOSE THAT DOES NOT ANSWER DOES NOT HOLD THE OPEN. The vendored close can wait
// behind another tier's request on the target's shared mutex, which no context
// reaches, so the close here ignores its context as that wait does. The open is
// still given back within the bound, so the control plane can open another.
//
// NOT PARALLEL: it shortens a package variable.
func TestAnUnusableSessionsCloseDoesNotHoldTheOpen(t *testing.T) {
	original := unusableCloseFor
	unusableCloseFor = 50 * time.Millisecond

	t.Cleanup(func() { unusableCloseFor = original })

	release := make(chan struct{})
	defer close(release)

	var called atomic.Bool

	c := &Client{log: slog.New(slog.DiscardHandler), tokens: &tokenFailures{}}

	returned := make(chan struct{})

	go func() {
		defer close(returned)

		c.closeUnusable(t.Context(), func(context.Context) error {
			called.Store(true)
			<-release

			return nil
		}, 1)
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	select {
	case <-returned:
	case <-timer.C:
		t.Fatalf("the open waited past %v for a close that never answered, want about %v",
			5*time.Second, unusableCloseFor)
	}

	if !called.Load() {
		t.Error("the unusable session was never closed")
	}
}
