package egress

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// probeServer is an HTTPS probe that answers what answer says, counting what it was asked.
type probeServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	asked int
	reply func(w http.ResponseWriter, r *http.Request)
}

func newProbeServer(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) *probeServer {
	t.Helper()

	p := &probeServer{reply: reply}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asked++
		reply := p.reply
		p.mu.Unlock()

		reply(w, r)
	}))
	t.Cleanup(p.srv.Close)

	return p
}

func (p *probeServer) answer(reply func(w http.ResponseWriter, r *http.Request)) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.reply = reply
}

func (p *probeServer) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.asked
}

// says is a probe answering body.
func says(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, body); err != nil {
			panic(err)
		}
	}
}

// ownAt is the node's own addresses kept at path, asked of p through billet's own client
// trusting p's certificate alone, with the documentation networks taken as public so a test
// answers 203.0.113.7.
func ownAt(t *testing.T, path string, p *probeServer, log *slog.Logger) *OwnAddresses {
	t.Helper()

	o := NewOwnAddresses(path, p.srv.URL+"/ip?token=SECRETVALUE", log)

	roots := x509.NewCertPool()
	roots.AddCert(p.srv.Certificate())
	tr, ok := o.client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("the probe's client has no transport of its own")
	}

	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	o.public = func(a netip.Addr) bool {
		return a.Is4() && (netip.MustParsePrefix("203.0.113.0/24").Contains(a) ||
			netip.MustParsePrefix("198.51.100.0/24").Contains(a))
	}
	o.timeout = 2 * time.Second

	// A CLOCK THAT MOVES A MINUTE AT EACH READING, from noon on 2026-12-04, so each probe's
	// answer is newer than the last.
	var ticks atomic.Int64

	o.now = func() time.Time {
		return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).Add(time.Duration(ticks.Add(1)) * time.Minute)
	}

	return o
}

// logBuffer is a logger whose every line, debug's too, a test reads back.
func logBuffer() (*slog.Logger, *bytes.Buffer, *sync.Mutex) {
	var (
		buf bytes.Buffer
		mu  sync.Mutex
	)

	return slog.New(slog.NewTextHandler(lockedWriter{&buf, &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf, &mu
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(b)
}

// aboveDebug is what log lines above debug said.
func aboveDebug(buf *bytes.Buffer, mu *sync.Mutex) string {
	mu.Lock()
	defer mu.Unlock()

	var out []string

	for line := range strings.SplitSeq(buf.String(), "\n") {
		if !strings.Contains(line, "level=DEBUG") {
			out = append(out, line)
		}
	}

	return strings.Join(out, "\n")
}

// A PROBE IS ANSWERED ONLY BY ONE PUBLIC IPv4 ADDRESS (#1437): a redirect, a status that is not
// 200, an answer over its bound, a private, special or IPv6 address, more than one, or a probe
// that does not answer in time is could-not-tell, and none of what it said, nor its URL, is
// quoted.
func TestAProbeIsAnsweredOnlyByOnePublicAddress(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter, r *http.Request)
		want  string
	}{
		{"an address", says("203.0.113.7\n"), ""},
		{"an address with spaces", says("  203.0.113.7 \r\n"), ""},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/198.51.100.9", http.StatusFound)
		}, "answered HTTP 302"},
		{"a failure", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			if _, err := io.WriteString(w, "203.0.113.7"); err != nil {
				panic(err)
			}
		}, "answered HTTP 503"},
		{"an answer over its bound", says("203.0.113.7" + strings.Repeat(" ", maxOwnAddressBody)), "over 256 bytes"},
		{"a private address", says("10.1.2.3"), "is not one"},
		{"a documentation address the production check refuses", says("192.0.2.1"), "is not one"},
		{"an IPv6 address", says("2001:db8::1"), "is not one"},
		{"an IPv4-mapped address", says("::ffff:203.0.113.7"), "is not one"},
		{"two addresses", says("203.0.113.7\n203.0.113.8"), "is not one"},
		{"a zone", says("203.0.113.7%eth0"), "is not one"},
		{"a page", says("<html>203.0.113.7</html>"), "is not one"},
		{"nothing", says(""), "is not one"},
		{"no answer in time", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}, "did not answer within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			o := ownAt(t, filepath.Join(t.TempDir(), "own.json"), newProbeServer(t, tc.reply), slog.New(slog.DiscardHandler))
			if tc.name == "no answer in time" {
				o.timeout = 300 * time.Millisecond
			}

			addr, err := o.ask(t.Context())

			switch {
			case tc.want == "" && (err != nil || addr != netip.MustParseAddr("203.0.113.7")):
				t.Fatalf("answered %v, %v; want 203.0.113.7", addr, err)
			case tc.want != "" && (!errors.Is(err, ErrOwnAddressUnknown) || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("answered %v, %v; want ErrOwnAddressUnknown saying %q", addr, err, tc.want)
			case tc.want != "" && (strings.Contains(err.Error(), "203.0.113") || strings.Contains(err.Error(), "198.51.100") ||
				strings.Contains(err.Error(), "SECRETVALUE") || strings.Contains(err.Error(), "127.0.0.1")):
				t.Fatalf("the refusal quotes the probe: %v", err)
			}
		})
	}
}

// A PROBE GOES TO ITS OWN URL, never through a proxy the environment names, and never over plain
// HTTP.
func TestAProbeTakesNoProxyAndNoPlainHTTP(t *testing.T) {
	// NOT PARALLEL: it names a proxy in the environment, which every request would read.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, filepath.Join(t.TempDir(), "own.json"), p, slog.New(slog.DiscardHandler))

	if addr, err := o.ask(t.Context()); err != nil || addr != netip.MustParseAddr("203.0.113.7") {
		t.Fatalf("with a proxy in the environment the probe answered %v, %v", addr, err)
	}

	// A LOOPBACK PROBE IS NEVER PROXIED WHATEVER THE TRANSPORT SAYS, so the client billet builds is
	// held to naming no proxy and following no redirect.
	if tr, ok := ownAddressClient().Transport.(*http.Transport); !ok || tr.Proxy != nil || !tr.DisableKeepAlives {
		t.Fatal("the probe's client takes a proxy or keeps its connection")
	}

	if err := ownAddressClient().CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("the probe's client follows a redirect: %v", err)
	}

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, "203.0.113.7"); err != nil {
			panic(err)
		}
	}))
	t.Cleanup(plain.Close)

	o.probe = plain.URL

	if _, err := o.ask(t.Context()); !errors.Is(err, ErrOwnAddressUnknown) || !strings.Contains(err.Error(), "not one billet asks") {
		t.Fatalf("a plain HTTP probe answered %v, want refused before it is asked", err)
	}
}

// WHAT IS LEARNED IS KEPT (#1437): a changed address is added, the old one held beside it; a
// probe that answers nothing changes nothing; a new process reads what the last one learned
// before it asks; and nothing it learned is logged above debug.
func TestAnOwnAddressLearnedIsKeptAcrossAFailedProbeAndARestart(t *testing.T) {
	t.Parallel()

	log, buf, mu := logBuffer()
	path := filepath.Join(t.TempDir(), "state", "own-addresses.json")
	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, path, p, log)

	if learns, held := o.Configured(), o.Held(); !learns || len(held) != 0 {
		t.Fatalf("before any probe: configured %v, held %v", learns, held)
	}

	o.Learn(t.Context())

	if held := o.Held(); !slices.Equal(held, []netip.Addr{netip.MustParseAddr("203.0.113.7")}) {
		t.Fatalf("after one probe it holds %v", held)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the record is %v, %v; want it written 0600", info, err)
	}

	// A PROBE THAT ANSWERS NOTHING CERTAIN CHANGES NOTHING.
	p.answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	o.Learn(t.Context())

	if held := o.Held(); !slices.Equal(held, []netip.Addr{netip.MustParseAddr("203.0.113.7")}) {
		t.Fatalf("after a failed probe it holds %v", held)
	}

	// A CHANGED ADDRESS IS ADDED, the newest first, the old one kept.
	p.answer(says("198.51.100.20"))
	o.Learn(t.Context())

	want := []netip.Addr{netip.MustParseAddr("198.51.100.20"), netip.MustParseAddr("203.0.113.7")}
	if held := o.Held(); !slices.Equal(held, want) {
		t.Fatalf("after the address changed it holds %v, want %v", held, want)
	}

	// THE NEXT PROCESS HOLDS THEM BEFORE IT ASKS, and a probe that fails keeps them.
	p.answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })

	next := ownAt(t, path, p, log)
	if held := next.Held(); !slices.Equal(held, want) {
		t.Fatalf("the next process holds %v before it asks, want %v", held, want)
	}

	next.Learn(t.Context())

	if held := next.Held(); !slices.Equal(held, want) {
		t.Fatalf("the next process holds %v after a failed probe, want %v", held, want)
	}

	if said := aboveDebug(buf, mu); strings.Contains(said, "203.0.113") || strings.Contains(said, "198.51.100") ||
		strings.Contains(said, "SECRETVALUE") {
		t.Fatalf("an address or the probe's URL was logged above debug:\n%s", said)
	}

	if p.count() != 4 {
		t.Errorf("the probe was asked %d times, want 4", p.count())
	}
}

// EACH ADDRESS SEEN WITHIN A WEEK OF THE NEWEST IS KEPT, AT MOST EIGHT (#1437): one seen longer
// before goes, the newest eight stay, and a probe that has failed for longer than a week keeps
// every one, since what is kept is judged by the newest, never by the clock.
func TestOwnAddressesAreKeptByTheNewest(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(raw string, ago time.Duration) seenAddress {
		return seenAddress{addr: netip.MustParseAddr(raw), last: base.Add(-ago)}
	}

	got := mergeSeen([]seenAddress{at("203.0.113.1", 8*24*time.Hour), at("203.0.113.2", 6*24*time.Hour)},
		[]seenAddress{at("203.0.113.3", 0)})
	if want := []netip.Addr{netip.MustParseAddr("203.0.113.3"), netip.MustParseAddr("203.0.113.2")}; !slices.Equal(addrsOf(got), want) {
		t.Errorf("kept %v, want %v", addrsOf(got), want)
	}

	// SEEN AGAIN IS SEEN LATER, once.
	got = mergeSeen([]seenAddress{at("203.0.113.1", 6*24*time.Hour), at("203.0.113.2", time.Hour)},
		[]seenAddress{at("203.0.113.1", 0)})
	if want := []netip.Addr{netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("203.0.113.2")}; !slices.Equal(addrsOf(got), want) {
		t.Errorf("an address seen again: kept %v, want %v", addrsOf(got), want)
	}

	var many []seenAddress
	for i := range 12 {
		many = append(many, at(netip.AddrFrom4([4]byte{203, 0, 113, byte(10 + i)}).String(), time.Duration(i)*time.Hour))
	}

	got = mergeSeen(nil, many)
	if len(got) != MaxOwnAddresses || got[0].addr != netip.MustParseAddr("203.0.113.10") ||
		got[MaxOwnAddresses-1].addr != netip.MustParseAddr("203.0.113.17") {
		t.Errorf("twelve seen: kept %v, want the newest %d", addrsOf(got), MaxOwnAddresses)
	}

	// A RECORD A MONTH OLD, its probe failing since, is kept whole.
	old := []seenAddress{at("203.0.113.1", 30*24*time.Hour), at("203.0.113.2", 31*24*time.Hour)}
	if got := mergeSeen(old, nil); len(got) != 2 {
		t.Errorf("a month-old record kept %v, want both", addrsOf(got))
	}
}

func addrsOf(seen []seenAddress) []netip.Addr {
	out := make([]netip.Addr, 0, len(seen))
	for _, s := range seen {
		out = append(out, s.addr)
	}

	return out
}

// A RECORD THAT CANNOT BE READ IS NEVER WRITTEN OVER (#1437): what it held is not known, so the
// node refuses what it learns now and leaves the record for an operator; one that can be read
// again later is merged with what was learned meanwhile.
func TestAnUnreadableOwnAddressRecordIsNotWrittenOver(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "own-addresses.json")
	if err := os.WriteFile(path, []byte(`{"schema":1,"addresses":[{"address":"203.0.113.9","last_seen":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, path, p, slog.New(slog.DiscardHandler))
	o.Learn(t.Context())

	if held := o.Held(); !slices.Equal(held, []netip.Addr{netip.MustParseAddr("203.0.113.7")}) {
		t.Fatalf("with an unreadable record it holds %v, want what it learned", held)
	}

	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "203.0.113.9") || strings.Contains(string(raw), "203.0.113.7") {
		t.Fatalf("the unreadable record was written over: %s, %v", raw, err)
	}

	// PUT RIGHT, it is read and merged at the next look.
	good := `{"schema":1,"addresses":[{"address":"203.0.113.9","last_seen":"2026-12-04T11:30:00Z"}]}`
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}

	if held := o.Held(); !slices.Contains(held, netip.MustParseAddr("203.0.113.9")) ||
		!slices.Contains(held, netip.MustParseAddr("203.0.113.7")) {
		t.Fatalf("after the record was put right it holds %v", held)
	}

	for name, body := range map[string]string{
		"another schema":          `{"schema":2,"addresses":[]}`,
		"an unknown key":          `{"schema":1,"addresses":[],"extra":1}`,
		"IPv6":                    `{"schema":1,"addresses":[{"address":"2001:db8::1","last_seen":"2026-12-04T00:00:00Z"}]}`,
		"no time":                 `{"schema":1,"addresses":[{"address":"203.0.113.9"}]}`,
		"two documents":           `{"schema":1,"addresses":[]}{}`,
		"no addresses":            `{"schema":1}`,
		"null addresses":          `{"schema":1,"addresses":null}`,
		"a stray close":           `{"schema":1,"addresses":[]}]`,
		"a private address":       `{"schema":1,"addresses":[{"address":"10.1.2.3","last_seen":"2026-12-04T00:00:00Z"}]}`,
		"the unspecified address": `{"schema":1,"addresses":[{"address":"0.0.0.0","last_seen":"2026-12-04T00:00:00Z"}]}`,
		"too many": `{"schema":1,"addresses":[` + strings.TrimSuffix(strings.Repeat(
			`{"address":"203.0.113.9","last_seen":"2026-12-04T00:00:00Z"},`, MaxOwnAddresses+1), ",") + `]}`,
	} {
		bad := ownAt(t, filepath.Join(t.TempDir(), "own.json"), p, slog.New(slog.DiscardHandler))
		if err := os.WriteFile(bad.path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := bad.read(); err == nil {
			t.Errorf("%s: the record was read", name)
		}

		// AND THE NODE DOES NOT SAY IT REFUSES ITS OWN ADDRESS FROM IT.
		if held := bad.Held(); len(held) != 0 {
			t.Errorf("%s: the node holds %v from it", name, held)
		}
	}

	if seen, err := ownAt(t, filepath.Join(t.TempDir(), "absent.json"), p, slog.New(slog.DiscardHandler)).read(); err != nil ||
		seen != nil {
		t.Errorf("an absent record read as %v, %v; want none", seen, err)
	}
}

// A NODE THAT LEARNS NO ADDRESS ASKS NOTHING AND HOLDS NOTHING, and so does a nil one.
func TestANodeThatLearnsNoAddressAsksNothing(t *testing.T) {
	t.Parallel()

	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, filepath.Join(t.TempDir(), "own.json"), p, slog.New(slog.DiscardHandler))
	o.probe = ""

	o.Learn(t.Context())

	if o.Configured() || len(o.Held()) != 0 || p.count() != 0 {
		t.Fatalf("a node with no probe: configured %v, held %v, asked %d", o.Configured(), o.Held(), p.count())
	}

	var none *OwnAddresses

	none.Learn(t.Context())

	if none.Configured() || none.Held() != nil || len(none.prefixes()) != 0 || none.Refuses() {
		t.Fatal("a nil node's own addresses are not none")
	}
}

// A CLOCK THAT STEPPED BACK NEVER DROPS THE ADDRESS JUST ANSWERED, NOR ONE IT RECORDED (#1437):
// a record written while the clock ran a month ahead is kept, the answer is seen no older than it,
// and when the clock returns and the same answer comes again, nothing ages out early.
func TestAClockThatSteppedBackKeepsWhatItLearned(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "own-addresses.json")
	ahead := `{"schema":1,"addresses":[{"address":"203.0.113.9","last_seen":"2027-01-04T12:00:00Z"}]}`

	if err := os.WriteFile(path, []byte(ahead), 0o600); err != nil {
		t.Fatal(err)
	}

	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, path, p, slog.New(slog.DiscardHandler))
	o.Learn(t.Context())

	both := func(when string) {
		t.Helper()

		if held := o.Held(); !slices.Contains(held, netip.MustParseAddr("203.0.113.7")) ||
			!slices.Contains(held, netip.MustParseAddr("203.0.113.9")) {
			t.Fatalf("%s it holds %v, want the answer and what was recorded", when, held)
		}
	}

	both("after the clock stepped back a month")

	// THE CLOCK RETURNS to the month the record was written in, and the same answer comes again.
	o.now = func() time.Time { return time.Date(2027, 1, 4, 12, 5, 0, 0, time.UTC) }
	o.Learn(t.Context())
	both("after the clock returned")

	next := ownAt(t, path, p, slog.New(slog.DiscardHandler))
	if held := next.Held(); len(held) != 2 {
		t.Fatalf("the next process holds %v, want both", held)
	}
}

// WHILE THE CLOCK IS BEHIND, EACH ANSWER IS THE NEWEST (#1437): nine answers, every one dated
// before a record written a month ahead, keep the newest eight in the order they were answered,
// the last among them whatever its bytes, through a restart.
func TestAnswersWhileTheClockIsBehindKeepTheirOrder(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "own-addresses.json")
	ahead := `{"schema":1,"addresses":[{"address":"203.0.113.1","last_seen":"2027-01-04T12:00:00Z"}]}`

	if err := os.WriteFile(path, []byte(ahead), 0o600); err != nil {
		t.Fatal(err)
	}

	p := newProbeServer(t, says("203.0.113.1"))
	o := ownAt(t, path, p, slog.New(slog.DiscardHandler))

	// DESCENDING BYTES, so an order by bytes would keep the first eight and drop the last.
	for i := range MaxOwnAddresses + 1 {
		p.answer(says(netip.AddrFrom4([4]byte{203, 0, 113, byte(250 - i)}).String()))
		o.Learn(t.Context())
	}

	// THE LAST EIGHT ANSWERED, newest first.
	var want []netip.Addr
	for i := MaxOwnAddresses; i >= 1; i-- {
		want = append(want, netip.AddrFrom4([4]byte{203, 0, 113, byte(250 - i)}))
	}

	for name, holder := range map[string]*OwnAddresses{"this process": o,
		"the next": ownAt(t, path, p, slog.New(slog.DiscardHandler))} {
		if held := holder.Held(); !slices.Equal(held, want) {
			t.Fatalf("%s holds %v, want %v", name, held, want)
		}
	}
}

// WHAT WAS LEARNED WHILE THE RECORD COULD NOT BE READ IS NEWER THAN THE RECORD (#1437): read
// only once it can be, a record written while the clock ran a month ahead ages out nothing this
// process was answered meanwhile, and one whose time falls among those answers leaves them in the
// order they were answered (at F-1s, F and F+1ns, F the record's time: lifting each by its place
// alone would put the second after the third).
func TestARecordReadLateAgesOutNothingLearnedMeanwhile(t *testing.T) {
	t.Parallel()

	f := time.Date(2026, 12, 4, 12, 2, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		recorded string
		at       []time.Time
	}{
		{"a record a month ahead", "2027-01-04T12:00:00Z", []time.Time{f, f.Add(time.Minute), f.Add(2 * time.Minute)}},
		{"a record among the answers", "2026-12-04T12:02:00Z",
			[]time.Time{f.Add(-time.Second), f, f.Add(time.Nanosecond)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "own-addresses.json")

			// UNREADABLE FIRST: a directory where the record goes.
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}

			p := newProbeServer(t, says("203.0.113.21"))
			o := ownAt(t, path, p, slog.New(slog.DiscardHandler))

			for i, answer := range []string{"203.0.113.21", "203.0.113.22", "203.0.113.23"} {
				at := tc.at[i]
				o.now = func() time.Time { return at }

				p.answer(says(answer))
				o.Learn(t.Context())
			}

			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			record := `{"schema":1,"addresses":[{"address":"203.0.113.1","last_seen":"` + tc.recorded + `"}]}`
			if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}

			want := []netip.Addr{netip.MustParseAddr("203.0.113.23"), netip.MustParseAddr("203.0.113.22"),
				netip.MustParseAddr("203.0.113.21"), netip.MustParseAddr("203.0.113.1")}
			if held := o.Held(); !slices.Equal(held, want) {
				t.Fatalf("once the record read it holds %v, want what was answered meanwhile first, in its order, "+
					"and what it recorded: %v", held, want)
			}
		})
	}
}

// WHAT COULD NOT BE WRITTEN IS WRITTEN AT THE NEXT LEARN, whatever the probe answers then (#1437):
// a node whose disk refused the write once, and whose probe has failed since, keeps what it
// learned for its next process.
func TestAnOwnAddressThatCouldNotBeKeptIsKeptOnceItCanBe(t *testing.T) {
	t.Parallel()

	p := newProbeServer(t, says("203.0.113.7"))
	o := ownAt(t, filepath.Join(t.TempDir(), "own-addresses.json"), p, slog.New(slog.DiscardHandler))

	refused := true
	o.files.Rename = func(from, to string) error {
		if refused {
			return errors.New("the disk refused the rename")
		}

		return os.Rename(from, to)
	}

	o.Learn(t.Context())

	if _, err := os.Stat(o.path); err == nil {
		t.Fatal("the record was written though its rename was refused")
	}

	refused = false

	p.answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	o.Learn(t.Context())

	next := ownAt(t, o.path, p, slog.New(slog.DiscardHandler))
	if held := next.Held(); !slices.Equal(held, []netip.Addr{netip.MustParseAddr("203.0.113.7")}) {
		t.Fatalf("the next process holds %v, want what was learned before the disk could keep it", held)
	}
}
