package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// A SESSION'S IDENTITY IS SPLIT INTO WHAT WAS CHOSEN AND WHAT THE GUEST REPORTED: a
// guest field is the guest's word only once its engine read it, never from what the
// start asked, and one it left empty is no word at all.
func TestASessionsIdentityIsSplitIntoChosenAndTheGuestsReport(t *testing.T) {
	t.Parallel()

	starting := browser.Session{Asked: `{"locale":"en-US","timezone":"UTC","chrome":"","cpus":0}`}

	v := sessionView(starting)
	if v.Identity["locale"] != "en-US" || v.GuestReport != nil {
		t.Errorf("a starting session's view is %+v, want its chosen fields and no guest report", v)
	}

	running := browser.Session{Asked: starting.Asked,
		Identity: `{"locale":"en-US","timezone":"UTC","chrome":"158.0.8127.88","cpus":2,"fonts":""}`}

	v = sessionView(running)
	if _, ok := v.Identity["chrome"]; ok || v.Identity["timezone"] != "UTC" {
		t.Errorf("the chosen identity is %v, want no guest field in it", v.Identity)
	}

	if v.GuestReport["chrome"] != "158.0.8127.88" || v.GuestReport["cpus"] != float64(2) {
		t.Errorf("the guest's report is %v, want its chrome and cpus", v.GuestReport)
	}

	if _, ok := v.GuestReport["fonts"]; ok {
		t.Errorf("the guest's report carries an empty field: %v", v.GuestReport)
	}
}

// A REFUSAL'S OWN WORDS ARE KEPT, its sentinels dropped.
func TestARefusalKeepsItsOwnWords(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("%w: the identity's cpus is not one a browser can be given", alloc.ErrBrowserRefused)

	if got := refusalWords(err); got != "the identity's cpus is not one a browser can be given" {
		t.Errorf("refusalWords = %q", got)
	}

	if got := refusalWords(errors.New("something else")); got == "something else" {
		t.Errorf("an error that is no refusal was quoted: %q", got)
	}
}

// AN APPLICATION REMOVED WHILE ITS START WAS ADMITTED IS ONE THAT DOES NOT STAND, and a
// refusal of what a start asked carries its own words alone.
func TestAStartsRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	removed := fmt.Errorf("browserctl: %w", fmt.Errorf("%w: application a1", alloc.ErrApplicationRemoved))
	if err := startRefusal(removed); !errors.Is(err, api.ErrNoApplication) {
		t.Errorf("a start of a removed application = %v, want ErrNoApplication", err)
	}

	refused := fmt.Errorf("%w: a lifetime of 1s is outside 30s to 1h0m0s", alloc.ErrBrowserRefused)

	var r *api.BrowserRefusal
	if err := startRefusal(refused); !errors.As(err, &r) || r.Reason != "a lifetime of 1s is outside 30s to 1h0m0s" {
		t.Errorf("a refused start = %v, want its own words", err)
	}
}

// A LIVE VIEW MINT'S REFUSALS ARE THE API'S WORDS: each of the ledger's, and anything
// else as it is, could-not-tell.
func TestALiveViewMintsRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]error{
		alloc.ErrBrowserSessionNotFound:                                                api.ErrNoBrowserSession,
		fmt.Errorf("x: %w", alloc.ErrBrowserSessionEnding):                             api.ErrBrowserSessionEnding,
		fmt.Errorf("x: %w", alloc.ErrTooManyBrowserLiveViews):                          api.ErrTooManyLiveViews,
		fmt.Errorf("x: %w", alloc.ErrBrowserLiveViewsHeld):                             api.ErrLiveViewsHeld,
		fmt.Errorf("x: %w", alloc.ErrBrowserLiveViewOfContext):                         api.ErrLiveViewOfContext,
		alloc.ErrApplicationNotFound:                                                   api.ErrNoApplication,
		fmt.Errorf("%w: application a1", alloc.ErrApplicationRemoved):                  api.ErrNoApplication,
		fmt.Errorf("%w: a live view opens for 30s to 1h0m0s", alloc.ErrBrowserRefused): api.ErrBrowserRefused,
	} {
		if got := mintRefusal(err); !errors.Is(got, want) {
			t.Errorf("mintRefusal(%v) = %v, want %v", err, got, want)
		}
	}

	odd := errors.New("the ledger could not be read")
	if got := mintRefusal(odd); !errors.Is(got, odd) || got.Error() != odd.Error() {
		t.Errorf("mintRefusal of could-not-tell = %v, want it as it is", got)
	}
}

// viewLedgerFake records the live view a mint asked the ledger to keep.
type viewLedgerFake struct {
	asked     alloc.NewBrowserLiveView
	revoked   []string // each as view/application/key
	revokeErr error
}

func (v *viewLedgerFake) MintBrowserLiveView(_ context.Context, n alloc.NewBrowserLiveView) (browser.LiveView, error) {
	v.asked = n

	return browser.LiveView{ID: "v1", SessionID: n.SessionID, Mode: n.Mode}, nil
}

func (v *viewLedgerFake) RevokeBrowserLiveView(_ context.Context, id, applicationID, keyID, _ string,
) (browser.LiveView, error) {
	v.revoked = append(v.revoked, id+"/"+applicationID+"/"+keyID)

	return browser.LiveView{}, v.revokeErr
}

// A REVOKE'S REFUSALS ARE THE API'S WORDS: another application's token is none, and a
// key that no longer stands is no application.
func TestALiveViewRevokesRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]error{
		alloc.ErrBrowserLiveViewNotFound: api.ErrNoLiveView,
		alloc.ErrApplicationNotFound:     api.ErrNoApplication,
	} {
		ledger := &viewLedgerFake{revokeErr: err}
		e := &edgeBrowsers{views: ledger}

		if _, got := e.RevokeLiveView(t.Context(), "a1", "k1", "v1", "application"); !errors.Is(got, want) {
			t.Errorf("a revoke the ledger refused with %v = %v, want %v", err, got, want)
		}

		if len(ledger.revoked) != 1 || ledger.revoked[0] != "v1/a1/k1" {
			t.Errorf("the revoke asked the ledger %v, want the view, its application and the caller's key",
				ledger.revoked)
		}
	}
}

// THE TOKEN A MINT ANSWERS IS THE ONE WHOSE HASH IT KEEPS: blv_ and 256 bits, whole.
func TestALiveViewsTokenIsWhatItsHashIsOf(t *testing.T) {
	t.Parallel()

	ledger := &viewLedgerFake{}
	e := &edgeBrowsers{views: ledger}

	minted, err := e.MintLiveView(t.Context(), api.LiveViewMint{ApplicationID: "a1", KeyID: "k1", SessionID: "s1",
		Mode: browser.ViewInput, TTL: browser.DefaultViewTTL})
	if err != nil {
		t.Fatal(err)
	}

	token := minted.Token.Reveal()
	if !strings.HasPrefix(token, webauth.LiveViewTokenPrefix) || len(token) != len(webauth.LiveViewTokenPrefix)+43 ||
		ledger.asked.Hash != webauth.HashOf(token) {
		t.Errorf("the token answered (%d bytes) is not the one whose hash was kept", len(token))
	}
}

// cdpLedgerFake is a ledger of one session, s1 of application app1 on compute c1, whose
// reads a test can turn, and which counts the uses recorded.
type cdpLedgerFake struct {
	mu      sync.Mutex
	session browser.Session
	unread  bool
	stall   bool
	uses    int
	// hang, when set, holds a read until it is closed, whatever its context says; then the
	// read fails, or with lateRunning answers the session running.
	hang        chan struct{}
	lateRunning bool
	// onUse runs, under the fake's lock, as each use is recorded.
	onUse func(*cdpLedgerFake)
}

func newCDPLedger() *cdpLedgerFake {
	return &cdpLedgerFake{session: browser.Session{ID: "s1", ApplicationID: "app1", ComputeID: "c1",
		State: browser.StateRunning}}
}

func (l *cdpLedgerFake) BrowserSession(ctx context.Context, id string) (browser.Session, error) {
	l.mu.Lock()
	stall, hang, lateRunning, session := l.stall, l.hang, l.lateRunning, l.session
	l.mu.Unlock()

	// A READ THAT WAITS ON SOMETHING NO CONTEXT REACHES.
	if hang != nil {
		<-hang

		if lateRunning {
			return session, nil
		}

		return browser.Session{}, errors.New("the ledger answered late")
	}

	// A LEDGER THAT DOES NOT ANSWER, until its caller stops waiting.
	if stall {
		<-ctx.Done()

		return browser.Session{}, ctx.Err()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	switch {
	case l.unread:
		return browser.Session{}, errors.New("the ledger could not be read")
	case id != l.session.ID:
		return browser.Session{}, alloc.ErrBrowserSessionNotFound
	}

	return l.session, nil
}

func (l *cdpLedgerFake) WorkspaceCompute(_ context.Context, id string) (workspace.Compute, error) {
	return workspace.Compute{ID: id, Node: "n1"}, nil
}

func (l *cdpLedgerFake) RecordBrowserActivity(context.Context, string, time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.onUse != nil {
		l.onUse(l)
	}

	l.uses++

	return nil
}

func (l *cdpLedgerFake) edit(f func(*cdpLedgerFake)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	f(l)
}

// resettableStream is a relay stream that says whether it was reset, and how, or closed.
type resettableStream struct {
	io.ReadWriteCloser

	mu     sync.Mutex
	resets []byte
	closed bool
}

func (r *resettableStream) Reset(code byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.resets = append(r.resets, code)
}

func (r *resettableStream) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true

	return nil
}

// cdpStreamsFake opens resettable streams, or answers err, and runs during before it
// answers: what happens while a stream opens.
type cdpStreamsFake struct {
	mu      sync.Mutex
	err     error
	during  func()
	streams []*resettableStream
}

func (s *cdpStreamsFake) OpenNodeStream(context.Context, string, nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	if s.during != nil {
		s.during()
	}

	if s.err != nil {
		return nil, s.err
	}

	near, _ := net.Pipe()
	st := &resettableStream{ReadWriteCloser: near}

	s.mu.Lock()
	s.streams = append(s.streams, st)
	s.mu.Unlock()

	return st, nil
}

func applicationGrant(app string) *webauth.Grant {
	return &webauth.Grant{Principal: webauth.Principal{Kind: webauth.KindApplication, ApplicationID: app}}
}

// WHAT CHANGED WHILE A CDP STREAM OPENED, OR WHILE ITS USE WAS RECORDED, ADMITS NO
// STREAM: the session is read last before the stream is handed over, answered as the
// first read answers, and the stream is reset as lost, so nothing queued reaches the
// browser.
func TestWhatChangedWhileACDPStreamOpenedAdmitsNoStream(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*cdpLedgerFake)
		want   *api.Refusal
	}{
		"released":          {func(l *cdpLedgerFake) { l.session.State = browser.StateReleasing }, refuseCDPNotRunning},
		"moved":             {func(l *cdpLedgerFake) { l.session.ComputeID = "c2" }, refuseCDPNotRunning},
		"another's":         {func(l *cdpLedgerFake) { l.session.ApplicationID = "app2" }, refuseCDPNotFound},
		"gone":              {func(l *cdpLedgerFake) { l.session.ID = "s9" }, refuseCDPNotFound},
		"could not be read": {func(l *cdpLedgerFake) { l.unread = true }, refuseCDPUnread},
	} {
		for _, when := range []string{"while it opened", "while its use was recorded"} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()

				l := newCDPLedger()
				streams := &cdpStreamsFake{}

				if when == "while it opened" {
					streams.during = func() { l.edit(tc.change) }
				} else {
					l.onUse = func(l *cdpLedgerFake) {
						tc.change(l)
						l.onUse = nil
					}
				}

				e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
					log: slog.New(slog.DiscardHandler)}

				st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
				if st != nil || refused != tc.want {
					t.Fatalf("a stream opened as its session changed = %v, %v; want %v", st, refused, tc.want)
				}

				streams.mu.Lock()
				defer streams.mu.Unlock()

				if len(streams.streams) != 1 {
					t.Fatalf("%d streams were opened", len(streams.streams))
				}

				got := streams.streams[0]
				if len(got.resets) != 1 || got.resets[0] != mux.ResetLost || got.closed {
					t.Errorf("the stream was reset %v and closed %v, want reset as lost and never closed",
						got.resets, got.closed)
				}
			})
		}
	}
}

// ANOTHER APPLICATION'S SESSION IS ONE THAT DOES NOT EXIST, and nothing is opened for it.
func TestAnotherApplicationsCDPIsNotFound(t *testing.T) {
	t.Parallel()

	l := newCDPLedger()
	streams := &cdpStreamsFake{}
	e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
		log: slog.New(slog.DiscardHandler)}

	if _, refused := e.OpenCDP(t.Context(), applicationGrant("app2"), "s1"); refused != refuseCDPNotFound {
		t.Errorf("another application's session answered %v, want not found", refused)
	}

	if len(streams.streams) != 0 {
		t.Errorf("%d streams were opened for another application's session", len(streams.streams))
	}
}

// A NODE THAT HOLDS NO SUCH INSTANCE SAYS THE SESSION IS NOT RUNNING; one that cannot yet
// prove its guest runs is could-not-tell, asked again.
func TestANodesCDPRefusalsAreBilletsWords(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]*api.Refusal{
		nodeplane.ErrStreamNotFound:   refuseCDPNotRunning,
		nodeplane.ErrStreamNotRunning: refuseCDPUnreached,
		errors.New("no channel"):      refuseCDPUnreached,
	} {
		e := &edgeBrowserCDP{a: newCDPLedger(), plane: &cdpStreamsFake{err: err}, base: t.Context(),
			every: time.Minute, log: slog.New(slog.DiscardHandler)}

		if _, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1"); refused != want {
			t.Errorf("a node's %v answered %v, want %v", err, refused, want)
		}
	}
}

// AN OPEN STREAM'S SESSION THAT CANNOT BE READ ENDS IT after cdpUnreadPasses reads in a
// row, and not before, whether each read fails or the ledger does not answer it; while it
// reads, the stream's use is recorded each time.
func TestACDPStreamWhoseSessionCannotBeReadEnds(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]func(*cdpLedgerFake){
		"failed":     func(l *cdpLedgerFake) { l.unread = true },
		"unanswered": func(l *cdpLedgerFake) { l.stall = true },
		"held":       func(l *cdpLedgerFake) { l.hang = make(chan struct{}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				l := newCDPLedger()
				e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
					log: slog.New(slog.DiscardHandler)}

				st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
				if refused != nil {
					t.Fatalf("OpenCDP: %v", refused)
				}
				defer st.End()

				// A HELD READ IS LET GO AS THE TEST ENDS, so the bubble's goroutines can.
				defer l.edit(func(l *cdpLedgerFake) {
					if l.hang != nil {
						close(l.hang)
						l.hang = nil
					}
				})

				time.Sleep(2*cdpRecheck + time.Second)
				synctest.Wait()

				l.edit(func(l *cdpLedgerFake) {
					if l.uses != 3 {
						t.Errorf("a stream open for two rechecks recorded %d uses, want its opening's and two", l.uses)
					}

					unread(l)
				})

				// EACH PASS COUNTS ONCE ITS READ ENDS, at most cdpLedgerWait after its tick.
				time.Sleep((cdpUnreadPasses-1)*cdpRecheck + cdpLedgerWait)
				synctest.Wait()

				if st.Life.Err() != nil {
					t.Fatalf("a stream ended after %d unread passes, before %d", cdpUnreadPasses-1, cdpUnreadPasses)
				}

				time.Sleep(cdpRecheck)
				synctest.Wait()

				if st.Life.Err() == nil {
					t.Errorf("a stream whose session went unread %d times in a row is still open", cdpUnreadPasses)
				}
			})
		})
	}
}

// A STREAM WHOSE SESSION IS NEVER READ AGAIN ENDS at its first expiry, counted from its
// opening: cdpUnreadPasses rechecks and a read's bound.
func TestACDPStreamNeverReadAgainEndsAtItsFirstExpiry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		defer close(hang)

		l.edit(func(l *cdpLedgerFake) { l.hang = hang })

		expiry := cdpUnreadPasses*cdpRecheck + cdpLedgerWait

		time.Sleep(expiry - time.Second)
		synctest.Wait()

		if st.Life.Err() != nil {
			t.Fatal("a stream ended before its first expiry")
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a stream never read again is still open past its first expiry")
		}
	})
}

// A READ THAT ANSWERS RUNNING PAST ITS BOUND RENEWS NOTHING: the session may have been
// released while it was read, so the stream still ends at its first expiry.
func TestALateRunningReadRenewsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) { l.hang, l.lateRunning = hang, true })

		// THE FIRST RECHECK'S READ IS HELD PAST ITS BOUND, then answers running.
		time.Sleep(cdpRecheck + 2*cdpLedgerWait)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) { l.hang = nil })
		close(hang)
		synctest.Wait()

		// NOT ENDED BY IT EITHER: a late running is no word at all.
		if st.Life.Err() != nil {
			t.Fatal("a read that answered running late ended a stream still running")
		}

		// EVERY LATER READ FAILS, so only that late answer could have renewed it.
		l.edit(func(l *cdpLedgerFake) { l.unread = true })

		time.Sleep(cdpUnreadPasses*cdpRecheck + cdpLedgerWait - (cdpRecheck + 2*cdpLedgerWait) + time.Second)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a read that answered running past its bound renewed the stream")
		}
	})
}

// A READ THAT ANSWERS THE SESSION RELEASED ENDS THE STREAM HOWEVER LATE IT ANSWERS.
func TestALateReleasedReadEndsTheStream(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) {
			l.hang, l.lateRunning = hang, true
			l.session.State = browser.StateReleasing
		})

		time.Sleep(cdpRecheck + 2*cdpLedgerWait)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) { l.hang = nil })
		close(hang)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a read that answered the session releasing, late, left its stream open")
		}
	})
}

// A STREAM IN USE KEEPS ITS SESSION FROM EVER BEING IDLE: its use is recorded at least
// three times within the shortest idle timeout a session may have.
func TestACDPStreamIsRecheckedWithinTheShortestIdleTimeout(t *testing.T) {
	t.Parallel()

	if 3*cdpRecheck > config.MinBrowserTimeout {
		t.Errorf("a stream's use is recorded every %s, too seldom for an idle timeout of %s", cdpRecheck,
			config.MinBrowserTimeout)
	}
}

// CDP TO A SESSION OF A CONTEXT NEEDS browser:contexts: the browser holds the context's
// sign-in, which CDP reads and writes whole. A key of the same application without it is
// refused before any stream opens, and one with it opens the stream.
func TestCDPToAContextsSessionNeedsTheContextsScope(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		l.session.ContextID = "ctx1"
		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		if _, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1"); refused != refuseCDPOfContext {
			t.Errorf("a key without browser:contexts answered %v, want refuseCDPOfContext", refused)
		}

		if len(streams.streams) != 0 {
			t.Fatalf("%d streams were opened for a key without browser:contexts", len(streams.streams))
		}

		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			ApplicationID: "app1"}, []string{webauth.ScopeBrowserSessions, webauth.ScopeBrowserContexts}, time.Time{})
		defer g.End()

		st, refused := e.OpenCDP(t.Context(), g, "s1")
		if refused != nil {
			t.Fatalf("a key with browser:contexts answered %v", refused)
		}

		st.End()
	})
}

// A MINT CARRIES ITS KEY'S browser:contexts TO THE LEDGER, which refuses a view of a
// context's session without it: the edge neither drops it nor grants it.
func TestALiveViewsMintCarriesItsKeysContextsScope(t *testing.T) {
	t.Parallel()

	for _, contexts := range []bool{false, true} {
		ledger := &viewLedgerFake{}
		e := &edgeBrowsers{views: ledger}

		if _, err := e.MintLiveView(t.Context(), api.LiveViewMint{ApplicationID: "a1", KeyID: "k1", SessionID: "s1",
			Mode: browser.ViewInput, TTL: browser.DefaultViewTTL, Contexts: contexts}); err != nil {
			t.Fatalf("MintLiveView: %v", err)
		}

		if ledger.asked.Contexts != contexts {
			t.Errorf("a mint by a key whose browser:contexts is %t asked the ledger %t", contexts, ledger.asked.Contexts)
		}
	}
}
