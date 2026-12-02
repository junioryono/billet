package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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

// cdpLedgerFake is a ledger of one session, s1 of application app1 on compute c1, whose
// reads a test can turn, and which counts the uses recorded.
type cdpLedgerFake struct {
	mu      sync.Mutex
	session browser.Session
	unread  bool
	uses    int
}

func newCDPLedger() *cdpLedgerFake {
	return &cdpLedgerFake{session: browser.Session{ID: "s1", ApplicationID: "app1", ComputeID: "c1",
		State: browser.StateRunning}}
}

func (l *cdpLedgerFake) BrowserSession(_ context.Context, id string) (browser.Session, error) {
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

// A RELEASE COMMITTED WHILE A CDP STREAM OPENED ADMITS NO STREAM: the session is read
// again once it opened, and the stream is reset as lost, so nothing queued reaches the
// browser.
func TestAReleaseWhileACDPStreamOpensAdmitsNoStream(t *testing.T) {
	t.Parallel()

	l := newCDPLedger()
	streams := &cdpStreamsFake{during: func() {
		l.edit(func(l *cdpLedgerFake) { l.session.State = browser.StateReleasing })
	}}
	e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
		log: slog.New(slog.DiscardHandler)}

	st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
	if st != nil || refused != refuseCDPNotRunning {
		t.Fatalf("a stream opened across a release = %v, %v; want refused as not running", st, refused)
	}

	streams.mu.Lock()
	defer streams.mu.Unlock()

	if len(streams.streams) != 1 {
		t.Fatalf("%d streams were opened", len(streams.streams))
	}

	if got := streams.streams[0]; len(got.resets) != 1 || got.resets[0] != mux.ResetLost || got.closed {
		t.Errorf("the stream was reset %v and closed %v, want reset as lost and never closed", got.resets, got.closed)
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
// row, and not before; while it reads, the stream's use is recorded each time.
func TestACDPStreamWhoseSessionCannotBeReadEnds(t *testing.T) {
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

		time.Sleep(2*cdpRecheck + time.Second)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) {
			if l.uses != 3 {
				t.Errorf("a stream open for two rechecks recorded %d uses, want its opening's and two", l.uses)
			}

			l.unread = true
		})

		time.Sleep((cdpUnreadPasses - 1) * cdpRecheck)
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
