package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

const testLaunch = "0123456789abcdef0123456789abcdef"

// fakeBrowsers is the engine as a control test drives it.
type fakeBrowsers struct {
	mu       sync.Mutex
	started  []Identity
	pack     []byte
	packErr  error
	readPack bool
	startErr error
	product  string
	stopErr  error
	saved    []byte
	report   Report
	stops    []string
	// learns are the starts that asked to learn, and guest the identity whose guest fields a
	// learning start is answered with (validIdentity when zero).
	learns []bool
	guest  Identity
	// answer, when set, is the identity a learning start answers whatever it was asked.
	answer *Identity
	// probes are the probes asked, with their launches; probed is what a probe answers, and
	// probeErr its refusal.
	probes   []Probe
	probedOf []string
	probed   ProbeAnswer
	probeErr error
}

func (f *fakeBrowsers) Probe(_ context.Context, launch string, p Probe) (ProbeAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.probes = append(f.probes, p)
	f.probedOf = append(f.probedOf, launch)

	if f.probeErr != nil {
		return ProbeAnswer{}, f.probeErr
	}

	return f.probed, nil
}

func (f *fakeBrowsers) Start(_ context.Context, id Identity, learn bool, pack io.Reader) (Started, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.startErr != nil {
		return Started{}, f.startErr
	}

	if pack != nil && f.readPack {
		b, err := io.ReadAll(pack)
		if err != nil {
			f.packErr = err

			return Started{}, ErrPackInvalid
		}

		f.pack = b
	}

	f.started = append(f.started, id)
	f.learns = append(f.learns, learn)

	if learn {
		guest := f.guest
		if guest.Chrome == "" {
			guest = validIdentity()
		}

		id = id.learned(version{Product: guest.product(), UserAgent: guest.UserAgent},
			observed{CPUs: guest.CPUs, DeviceMemory: guest.DeviceMemory, WebGLRenderer: guest.WebGLRenderer},
			guest.Fonts)
	}

	if f.answer != nil {
		id = *f.answer
	}

	product := id.product()
	if f.product != "" {
		product = f.product
	}

	return Started{Product: product, Launch: testLaunch, Identity: id}, nil
}

func (f *fakeBrowsers) Stop(_ context.Context, launch string, save bool) (*Saved, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stops = append(f.stops, launch)

	if f.stopErr != nil {
		return nil, f.stopErr
	}

	if !save {
		return nil, nil
	}

	return &Saved{Size: int64(len(f.saved)), Body: io.NopCloser(bytes.NewReader(f.saved))}, nil
}

func (f *fakeBrowsers) Status() Report {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.report
}

// answering runs the guest's half on one end of a pipe and answers the other.
func answering(t *testing.T, b Browsers) net.Conn {
	t.Helper()

	node, guest := net.Pipe()

	done := make(chan struct{})

	go func() {
		defer close(done)
		defer guest.Close()

		answerControl(t.Context(), guest, b, slog.New(slog.DiscardHandler))
	}()

	t.Cleanup(func() {
		_ = node.Close()
		<-done
	})

	return node
}

// THE TWO HALVES SPEAK ONE PROTOCOL: a start carries its identity and its pack and
// answers its launch, a stop names the launch and with a save brings the pack back, and
// a status is the engine's.
func TestTheNodesHalfDrivesTheGuestsHalf(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{readPack: true, saved: []byte("a saved pack"),
		report: Report{State: StateRunning, Launch: testLaunch}}
	pack := []byte("a pack to restore")

	started, err := Start(t.Context(), answering(t, f), validIdentity(), bytes.NewReader(pack), int64(len(pack)))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if started.Product != "Chrome/158.0.8127.88" || started.Launch != testLaunch || len(f.started) != 1 ||
		f.started[0].Locale != "de-DE" || !bytes.Equal(f.pack, pack) {
		t.Errorf("started %+v; the engine had %+v and the pack %q", started, f.started, f.pack)
	}

	var out bytes.Buffer

	n, err := Stop(t.Context(), answering(t, f), testLaunch, true, &out)
	if err != nil || n != int64(len("a saved pack")) || out.String() != "a saved pack" {
		t.Errorf("Stop = %d, %v, the pack %q", n, err, out.String())
	}

	if n, err := Stop(t.Context(), answering(t, f), testLaunch, false, &out); err != nil || n != 0 {
		t.Errorf("a stop without a save = %d, %v", n, err)
	}

	if !slices.Equal(f.stops, []string{testLaunch, testLaunch}) {
		t.Errorf("the engine was asked to stop %q", f.stops)
	}

	if report, err := Status(t.Context(), answering(t, f)); err != nil || report != (Report{State: StateRunning, Launch: testLaunch}) {
		t.Errorf("Status = %+v, %v", report, err)
	}
}

// A REFUSAL ARRIVES AS ITS CODE, with an identity's field, and errors.Is matches it.
func TestARefusalArrivesAsItsCodeAndField(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{startErr: &Error{Code: CodeIdentityMismatch, Field: "timezone"}}

	_, err := Start(t.Context(), answering(t, f), validIdentity(), nil, 0)
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityMismatch || e.Field != "timezone" {
		t.Errorf("Start = %v, want identity_mismatch on timezone", err)
	}

	if !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("errors.Is(%v, ErrIdentityMismatch) is false", err)
	}

	f = &fakeBrowsers{stopErr: ErrUncleanExit}
	if _, err := Stop(t.Context(), answering(t, f), testLaunch, true, io.Discard); !errors.Is(err, ErrUncleanExit) {
		t.Errorf("Stop = %v, want ErrUncleanExit", err)
	}

	// AN ERROR OF THE ENGINE'S OWN leaves the guest as internal, saying nothing more.
	f = &fakeBrowsers{startErr: errors.New("open /var/lib/billet/browser/launch-1/profile: no space")}
	if _, err := Start(t.Context(), answering(t, f), validIdentity(), nil, 0); !errors.Is(err, ErrInternal) ||
		strings.Contains(err.Error(), "no space") {
		t.Errorf("Start = %v, want ErrInternal and nothing of the engine's error", err)
	}
}

// AN IDENTITY THE GUEST REFUSES IS REFUSED BEFORE THE ENGINE SEES IT, by field.
func TestTheGuestRefusesAnInvalidIdentityBeforeStarting(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{}
	id := validIdentity()
	id.Timezone = "Mars/Olympus"

	_, err := Start(t.Context(), answering(t, f), id, nil, 0)
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityInvalid || e.Field != "timezone" {
		t.Errorf("Start = %v, want identity_invalid on timezone", err)
	}

	if len(f.started) != 0 {
		t.Error("the engine was asked to start an identity the guest refuses")
	}
}

// A GUEST THAT REFUSES BEFORE READING THE PACK IS HEARD, not the write it cut short.
func TestARefusalBeforeThePackIsHeardOverTheUnreadPack(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{startErr: ErrBusy}
	pack := bytes.Repeat([]byte("p"), 1<<20)

	if _, err := Start(t.Context(), answering(t, f), validIdentity(), bytes.NewReader(pack), int64(len(pack))); !errors.Is(err, ErrBusy) {
		t.Errorf("Start = %v, want ErrBusy", err)
	}
}

// A PACK THAT ENDS BEFORE IT SAID IS NEITHER A DEADLOCK NOR A SHORTER PACK: the node
// closes the connection and says so, and the guest's reader calls it cut short.
func TestAPackThatEndsEarlyIsNoPack(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{readPack: true}

	done := make(chan error, 1)

	go func() {
		_, err := Start(t.Context(), answering(t, f), validIdentity(), strings.NewReader("short"), 1000)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a pack that ended early started a browser")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a pack that ended early held both halves")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.started) != 0 {
		t.Error("the engine started from a pack cut short")
	}

	r := &exactReader{r: strings.NewReader("short"), n: 1000}
	if _, err := io.ReadAll(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("an exact read of a short stream: %v, want io.ErrUnexpectedEOF", err)
	}

	r = &exactReader{r: strings.NewReader("exactly"), n: 7}
	if b, err := io.ReadAll(r); err != nil || string(b) != "exactly" {
		t.Errorf("an exact read of the whole stream: %q, %v", b, err)
	}
}

// scripted answers one request with reply, as a guest that says what it likes.
func scripted(t *testing.T, reply string) net.Conn {
	t.Helper()

	node, guest := net.Pipe()
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer guest.Close()

		br := bufio.NewReader(guest)
		if _, err := readLine(br, maxRequestLine); err != nil {
			return
		}

		// WHAT FOLLOWS THE REQUEST IS READ AND DROPPED, so the node's writes finish.
		go func() {
			_, _ = io.Copy(io.Discard, br) //nolint:errcheck // a pipe the test closes
		}()

		_, _ = io.WriteString(guest, reply) //nolint:errcheck // a node that hung up has its answer
	}()

	t.Cleanup(func() {
		_ = node.Close()
		<-done
	})

	return node
}

const okStart = `{"ok":true,"state":"running","product":"Chrome/158.0.8127.88","launch":"` + testLaunch + `"}`

// WHAT A GUEST SAYS OUTSIDE THE VOCABULARY OR ITS SHAPE IS ErrUnknown, and nothing of it
// is quoted.
func TestTheNodeNeverBelievesOrQuotesTheGuest(t *testing.T) {
	t.Parallel()

	if _, err := Start(t.Context(), scripted(t, okStart+"\n"), validIdentity(), nil, 0); err != nil {
		t.Fatalf("a start's answer was refused: %v", err)
	}

	cases := map[string]string{
		"a code it does not know":            `{"ok":false,"error":"rm -rf /evil"}` + "\n",
		"an unknown field":                   strings.TrimSuffix(okStart, "}") + `,"secret":"evil"}` + "\n",
		"a product of another shape":         strings.Replace(okStart, "Chrome/158.0.8127.88", "<script>evil</script>", 1) + "\n",
		"another build than asked":           strings.Replace(okStart, "158.0.8127.88", "158.0.8127.89", 1) + "\n",
		"no launch":                          strings.Replace(okStart, `,"launch":"`+testLaunch+`"`, "", 1) + "\n",
		"a launch of another shape":          strings.Replace(okStart, testLaunch, "evil", 1) + "\n",
		"a state there is not":               strings.Replace(okStart, `"running"`, `"evil"`, 1) + "\n",
		"a line past the bound":              okStart + strings.Repeat(" ", maxReplyLine) + "\n",
		"no line at all":                     "evil",
		"not JSON":                           "evil\n",
		"a start that did not run":           strings.Replace(okStart, `"running"`, `"idle"`, 1) + "\n",
		"a refusal with a success's state":   `{"ok":false,"error":"busy","state":"running"}` + "\n",
		"a field on a refusal that has none": `{"ok":false,"error":"busy","field":"timezone"}` + "\n",
		"a field that is not an identity's":  `{"ok":false,"error":"identity_mismatch","field":"evil"}` + "\n",
	}

	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Start(t.Context(), scripted(t, reply), validIdentity(), nil, 0)
			if !errors.Is(err, ErrUnknown) {
				t.Errorf("Start = %v, want ErrUnknown", err)
			}

			if err != nil && strings.Contains(err.Error(), "evil") {
				t.Errorf("the error quotes the guest: %v", err)
			}
		})
	}

	if _, err := Status(t.Context(), scripted(t, `{"ok":true,"state":"evil"}`+"\n")); !errors.Is(err, ErrUnknown) {
		t.Errorf("a status of a state there is not: %v, want ErrUnknown", err)
	}
}

// A SAVED PACK IS ONE THAT ARRIVED WHOLE AND ENDED WHERE IT SAID.
func TestASavedPackIsHeldToItsLength(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	n, err := Stop(t.Context(), scripted(t, `{"ok":true,"state":"idle","profile":4}`+"\npack"), testLaunch, true, &out)
	if err != nil || n != 4 || out.String() != "pack" {
		t.Fatalf("a whole pack: %d, %v, %q", n, err, out.String())
	}

	for name, reply := range map[string]string{
		"cut short":           `{"ok":true,"state":"idle","profile":100}` + "\nshort",
		"with bytes after it": `{"ok":true,"state":"idle","profile":4}` + "\npackmore",
		"past the bound":      `{"ok":true,"state":"idle","profile":999999999999}` + "\npack",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := Stop(t.Context(), scripted(t, reply), testLaunch, true, io.Discard); !errors.Is(err, ErrUnknown) {
				t.Errorf("Stop = %v, want ErrUnknown", err)
			}
		})
	}

	if _, err := Stop(t.Context(), scripted(t, `{"ok":true,"state":"idle"}`+"\n"), "evil", true, io.Discard); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a stop of a launch of another shape: %v, want ErrRequestInvalid", err)
	}
}

// A NODE THAT ASKED NOTHING OF ITS OWN DEADLINE STILL HAS ONE.
func TestTheNodesHalfHasADeadlineOfItsOwn(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	t.Cleanup(func() {
		_ = node.Close()
		_ = guest.Close()
	})

	go func() { _, _ = io.Copy(io.Discard, guest) }() //nolint:errcheck // a guest that never answers

	unbind, err := bound(context.Background(), node, 50*time.Millisecond) //nolint:usetesting // a context with no deadline is the case
	if err != nil {
		t.Fatal(err)
	}
	defer unbind()

	if _, err := node.Read(make([]byte, 1)); err == nil || !errors.Is(err, context.DeadlineExceeded) && !isTimeout(err) {
		t.Errorf("a read of a silent guest: %v, want its deadline", err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error

	return errors.As(err, &ne) && ne.Timeout()
}

// THE GUEST REFUSES WHAT A REQUEST MAY NOT CARRY, WITH THE REFUSAL IT IS, AND ACTS ON
// NONE OF IT.
func TestTheGuestRefusesARequestItDoesNotKnow(t *testing.T) {
	t.Parallel()

	ident := string(mustMarshal(t, validIdentity()))

	for name, c := range map[string]struct {
		req  string
		want error
	}{
		"an operation there is not": {`{"op":"exec"}`, ErrRequestInvalid},
		"an unknown field":          {`{"op":"status","shell":"sh"}`, ErrRequestInvalid},
		"a start with a save":       {`{"op":"start","identity":` + ident + `,"save":true}`, ErrRequestInvalid},
		"a start naming a launch":   {`{"op":"start","identity":` + ident + `,"launch":"` + testLaunch + `"}`, ErrRequestInvalid},
		"a stop with an identity":   {`{"op":"stop","launch":"` + testLaunch + `","identity":{}}`, ErrRequestInvalid},
		"a stop naming no launch":   {`{"op":"stop","save":true}`, ErrRequestInvalid},
		"a status naming a launch":  {`{"op":"status","launch":"` + testLaunch + `"}`, ErrRequestInvalid},
		"a negative pack":           {`{"op":"start","identity":` + ident + `,"profile":-1}`, ErrRequestInvalid},
		"a pack past the bound":     {`{"op":"start","identity":` + ident + `,"profile":999999999999}`, ErrPackTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeBrowsers{}
			conn := answering(t, f)

			if _, err := io.WriteString(conn, c.req+"\n"); err != nil {
				t.Fatal(err)
			}

			if _, err := readReply(bufio.NewReader(conn), expect{refusals: startRefusals}); !errors.Is(err, c.want) {
				t.Errorf("the guest answered %v, want %v", err, c.want)
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			if len(f.started) != 0 || len(f.stops) != 0 {
				t.Error("the engine acted on it")
			}
		})
	}
}

// SERVED, THE CONTROL PORT TAKES A FEW CONNECTIONS AT A TIME, AND WHEN ITS CONTEXT ENDS
// IT ENDS, its connections with it, a start whose pack never comes among them.
func TestServeControlAnswersUntilItsContextEnds(t *testing.T) {
	t.Parallel()

	l := listen(t)

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	f := &fakeBrowsers{readPack: true, report: Report{State: StateIdle}}

	go func() { served <- ServeControl(ctx, l, f, slog.New(slog.DiscardHandler)) }()

	// A FEW AT A TIME: connections that hold their slots, and one past them turned away.
	var held []net.Conn

	for range maxControlConns {
		c := dial(t, l.Addr().String())
		held = append(held, c)

		if _, err := io.WriteString(c, `{"op":"start","identity":`+string(mustMarshal(t, validIdentity()))+
			`,"profile":1000}`+"\n"); err != nil {
			t.Fatal(err)
		}
	}

	extra := dial(t, l.Addr().String())
	if err := extra.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := extra.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a connection past the slots: %v, want it closed", err)
	}

	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("ServeControl = %v after its context ended", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ServeControl waited on connections whose packs never came")
	}

	for _, c := range held {
		if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}

		// ENDED, BY A CLOSE OR, WITH WHAT IT SENT STILL UNREAD, A RESET; only a deadline is
		// a connection left open.
		if _, err := io.ReadAll(c); err != nil && !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("a held connection did not end: %v", err)
		}
	}
}

// FuzzReadReply holds the node's reading of a guest's reply to its property: whatever a
// guest writes, the answer is a refusal in the vocabulary with a field only where one
// belongs, ErrUnknown, or a reply whose every field is one the node accepts.
func FuzzReadReply(f *testing.F) {
	for _, seed := range []string{
		okStart + "\n",
		`{"ok":true,"state":"idle","profile":30067}` + "\n",
		`{"ok":false,"error":"identity_mismatch","field":"timezone"}` + "\n",
		`{"ok":false,"error":"busy"}` + "\n",
		`{"ok":false,"error":"rm -rf /"}` + "\n",
		"evil",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		// A START'S EXPECTATION, as Start reads its reply, so a good seed is a success.
		r, err := readReply(bufio.NewReader(bytes.NewReader(data)), expect{refusals: startRefusals,
			members: []string{"ok", "state", "product", "launch"}})
		if err != nil {
			e, ok := errors.AsType[*Error](err)
			if !ok || (e.Code != CodeUnknown && !known(e.Code)) {
				t.Fatalf("a refusal outside the vocabulary: %v", err)
			}

			if e.Field != "" && (!slices.Contains(Fields, e.Field) || !slices.Contains(identityFields, e.Code)) {
				t.Fatalf("a field where none belongs: %v", err)
			}

			return
		}

		if !r.OK || r.Error != "" || r.Field != "" || !slices.Contains(states, r.State) || r.Profile < 0 ||
			r.Profile > MaxPack || (r.Product != "" && !productShape.MatchString(r.Product)) ||
			(r.Launch != "" && !launchShape.MatchString(r.Launch)) {
			t.Fatalf("a reply the node should not have accepted: %+v", r)
		}
	})
}

// A LAUNCH ID IS FRESH EACH TIME, AND OF THE SHAPE BOTH HALVES HOLD IT TO.
func TestALaunchIDIsFreshAndOfItsShape(t *testing.T) {
	t.Parallel()

	a, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	b, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	if a == b || !launchShape.MatchString(a) || !launchShape.MatchString(b) {
		t.Errorf("launch ids %q and %q", a, b)
	}
}

// THE FUZZ PROPERTY CAN FAIL: a reader that refused everything would satisfy its refusal
// half, so its seeds of a good answer are read as answers.
func TestReadReplyAcceptsWhatAGuestShouldSay(t *testing.T) {
	t.Parallel()

	for good, want := range map[string]expect{
		okStart: {refusals: startRefusals, members: []string{"ok", "state", "product", "launch"}},
		`{"ok":true,"state":"idle","profile":30067}`: {refusals: saveRefusals, members: []string{"ok", "state", "profile"}},
		`{"ok":true,"state":"running","launch":"` + testLaunch + `"}`: {refusals: statusRefusals,
			members: []string{"ok", "state"}, optional: []string{"launch"}},
	} {
		if _, err := readReply(bufio.NewReader(strings.NewReader(good+"\n")), want); err != nil {
			t.Errorf("%s was refused: %v", good, err)
		}
	}

	// A SUCCESS CARRYING MORE THAN ITS REQUEST'S, even of zero values, is not one.
	for bad, want := range map[string]expect{
		`{"ok":true,"state":"idle","product":"","launch":"","profile":0}`: {refusals: statusRefusals,
			members: []string{"ok", "state"}, optional: []string{"launch"}},
		`{"ok":true,"state":"idle"}`:                         {refusals: saveRefusals, members: []string{"ok", "state", "profile"}},
		`{"ok":false,"error":"identity_invalid","field":""}`: {refusals: startRefusals},
		`{"ok":true,"state":"idle","launch":""}`: {refusals: statusRefusals, members: []string{"ok", "state"},
			optional: []string{"launch"}},
	} {
		if _, err := readReply(bufio.NewReader(strings.NewReader(bad+"\n")), want); !errors.Is(err, ErrUnknown) {
			t.Errorf("%s: %v, want ErrUnknown", bad, err)
		}
	}

	_, err := readReply(bufio.NewReader(strings.NewReader(`{"ok":false,"error":"identity_mismatch","field":"timezone"}`+"\n")),
		expect{refusals: startRefusals})
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityMismatch || e.Field != "timezone" {
		t.Errorf("a refusal on a field: %v", err)
	}
}

// A REPLY NAMES EACH MEMBER ONCE, ok AMONG THEM, AND A REFUSAL IS ONE ITS REQUEST CAN
// MEET: anything else is a guest that does not follow the protocol.
func TestAReplyIsHeldToItsMembersAndItsRequest(t *testing.T) {
	t.Parallel()

	// EACH REQUEST'S OWN EXPECTATION, as Start, Status and Stop read their replies, each
	// taking its own success: a case below is refused for what it breaks.
	startExpect := expect{refusals: startRefusals, members: []string{"ok", "state", "product", "launch"}}
	statusExpect := expect{refusals: statusRefusals, members: []string{"ok", "state"}, optional: []string{"launch"}}
	stopExpect := expect{refusals: stopRefusals, members: []string{"ok", "state"}}

	for _, c := range []struct {
		good string
		want expect
	}{
		{okStart, startExpect},
		{`{"ok":true,"state":"idle"}`, statusExpect},
		{`{"ok":true,"state":"idle"}`, stopExpect},
	} {
		if _, err := readReply(bufio.NewReader(strings.NewReader(c.good+"\n")), c.want); err != nil {
			t.Fatalf("%s, a good reply, was refused: %v", c.good, err)
		}
	}

	for name, c := range map[string]struct {
		line string
		want expect
	}{
		"a refusal without ok":         {`{"error":"busy"}`, startExpect},
		"ok twice":                     {`{"ok":false,"ok":true,"state":"running","launch":"` + testLaunch + `"}`, startExpect},
		"a state twice":                {`{"ok":true,"state":"running","state":"idle"}`, statusExpect},
		"an unclean exit to a status":  {`{"ok":false,"error":"unclean_exit"}`, statusExpect},
		"not unique to a stop":         {`{"ok":false,"error":"not_unique"}`, stopExpect},
		"not an object":                {`["ok"]`, startExpect},
		"an identity mismatch to stop": {`{"ok":false,"error":"identity_mismatch","field":"cpus"}`, stopExpect},
		"ok in another case":           {`{"ok":false,"OK":true,"state":"running","launch":"` + testLaunch + `"}`, startExpect},
		"a member of no reply":         {`{"ok":true,"state":"idle","extra":1}`, statusExpect},
		"ok null":                      {`{"ok":null,"error":"busy"}`, startExpect},
		"ok a string":                  {`{"ok":"false","error":"busy"}`, startExpect},
		"an unclean exit to a stop that saves nothing": {`{"ok":false,"error":"unclean_exit"}`, stopExpect},
		"a pack refused to a stop that saves nothing":  {`{"ok":false,"error":"pack_invalid"}`, stopExpect},
		"a refusal with bytes after it":                {`{"ok":false,"error":"busy"}` + "\nmore", startExpect},
		"a refusal carrying a state":                   {`{"ok":false,"error":"busy","state":"running"}`, startExpect},
		"a refusal carrying a null state":              {`{"ok":false,"error":"busy","state":null}`, startExpect},
		"a refusal carrying a profile of none":         {`{"ok":false,"error":"busy","profile":0}`, startExpect},
		"a mismatch naming no field":                   {`{"ok":false,"error":"identity_mismatch"}`, startExpect},
		"a success carrying a field":                   {`{"ok":true,"state":"idle","field":"cpus"}`, statusExpect},
		"a success with a null state":                  {`{"ok":true,"state":null}`, statusExpect},
		"a profile that is a string":                   {`{"ok":true,"state":"idle","profile":"1"}`, statusExpect},
		"a refusal with a null field":                  {`{"ok":false,"error":"busy","field":null}`, startExpect},
		"a refusal with an empty field it cannot name": {`{"ok":false,"error":"busy","field":""}`, startExpect},
		"a status with a null launch":                  {`{"ok":true,"state":"idle","launch":null}`, statusExpect},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := readReply(bufio.NewReader(strings.NewReader(c.line+"\n")), c.want)
			if !errors.Is(err, ErrUnknown) {
				t.Errorf("readReply = %v, want ErrUnknown", err)
			}
		})
	}

	if _, err := readReply(bufio.NewReader(strings.NewReader(`{"ok":false,"error":"busy"}`+"\n")), stopExpect); !errors.Is(err, ErrBusy) {
		t.Errorf("a refusal its request can meet: %v, want ErrBusy", err)
	}
}

// replyFrom is a guest that answers one request with reply and closes.
func replyFrom(t *testing.T, reply string) net.Conn {
	t.Helper()

	node, guest := net.Pipe()
	t.Cleanup(func() {
		_ = node.Close()
		_ = guest.Close()
	})

	go func() {
		defer guest.Close()

		if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
			return
		}

		_, _ = io.WriteString(guest, reply) //nolint:errcheck // a node that hung up
	}()

	return node
}

// EVERY STATE THE ENGINE SAYS REACHES THE NODE: idle and starting with no launch, and
// every other with one; never the other way round.
func TestStatusCarriesEveryStateTheEngineSays(t *testing.T) {
	t.Parallel()

	for _, state := range states {
		for _, launch := range []string{"", testLaunch} {
			t.Run(string(state)+"/"+map[bool]string{true: "with", false: "without"}[launch != ""], func(t *testing.T) {
				t.Parallel()

				f := &fakeBrowsers{report: Report{State: state, Launch: launch}}

				report, err := Status(t.Context(), answering(t, f))

				// WRITTEN OUT, not asked of the code under test: idle and starting name no
				// launch, and every other state names one.
				ok := (state == StateIdle || state == StateStarting) == (launch == "")

				switch {
				case ok && (err != nil || report != f.report):
					t.Errorf("Status = %+v, %v; want %+v", report, err, f.report)
				case !ok && !errors.Is(err, ErrUnknown):
					t.Errorf("Status = %+v, %v; want ErrUnknown", report, err)
				}
			})
		}
	}
}

// A REPLY WITH ANYTHING AFTER IT IS NOT A REPLY, with a body or without.
func TestAReplyWithBytesAfterItIsRefused(t *testing.T) {
	t.Parallel()

	if _, err := Status(t.Context(), replyFrom(t, `{"ok":true,"state":"idle"}`+"\nmore")); !errors.Is(err, ErrUnknown) {
		t.Errorf("a status with bytes after it: %v, want ErrUnknown", err)
	}

	if _, err := Stop(t.Context(), replyFrom(t, `{"ok":true,"state":"idle"}`+"\nmore"), testLaunch, false,
		io.Discard); !errors.Is(err, ErrUnknown) {
		t.Errorf("a stop with bytes after it: %v, want ErrUnknown", err)
	}

	if report, err := Status(t.Context(), replyFrom(t, `{"ok":true,"state":"idle"}`+"\n")); err != nil ||
		report.State != StateIdle {
		t.Errorf("a status that ends where it should: %+v, %v", report, err)
	}
}

// failingWriter is a destination that cannot be written.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

// THE NODE'S OWN FAILURE IS SAID AS ITS OWN: a full disk is not a guest that sent too
// little.
func TestAStopSaysItsOwnWriteFailed(t *testing.T) {
	t.Parallel()

	_, err := Stop(t.Context(), replyFrom(t, `{"ok":true,"state":"idle","profile":4}`+"\nPACK"), testLaunch, true,
		failingWriter{})
	if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrUnknown) {
		t.Errorf("Stop = %v, want the destination's own failure", err)
	}

	if _, err := Stop(t.Context(), replyFrom(t, ""), testLaunch, true, nil); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a save with nowhere to write it: %v, want ErrRequestInvalid", err)
	}
}

// noDeadline is a connection that takes no deadline.
type noDeadline struct{ net.Conn }

func (noDeadline) SetDeadline(time.Time) error { return errors.New("no deadline here") }

// A CONNECTION THAT TAKES NO DEADLINE IS REFUSED BEFORE ANYTHING IS SENT ON IT.
func TestAConnectionWithoutADeadlineIsRefused(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	t.Cleanup(func() {
		_ = node.Close()
		_ = guest.Close()
	})

	type read struct {
		n   int
		err error
	}

	sent := make(chan read, 1)

	go func() {
		n, err := guest.Read(make([]byte, 1))
		sent <- read{n, err}
	}()

	if _, err := Status(t.Context(), noDeadline{node}); err == nil {
		t.Fatal("a status on a connection without a deadline was asked")
	}

	_ = node.Close()

	if got := <-sent; got.n != 0 || !errors.Is(got.err, io.EOF) {
		t.Errorf("the guest read %d bytes, %v; want nothing sent before the connection closed", got.n, got.err)
	}
}

// A GUEST THAT REFUSES A START BEFORE READING ITS PACK IS HEARD, on a transport that
// buffers and resets as TCP does, while the node is still writing a pack larger than
// any buffer between them.
func TestAnEarlyRefusalIsHeardOverAPackStillBeingWritten(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = ServeControl(t.Context(), l, &fakeBrowsers{startErr: ErrBusy}, quiet()) }() //nolint:errcheck // ends with the test

	pack := bytes.Repeat([]byte{'x'}, 16<<20)

	for range 5 {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		_, err = Start(t.Context(), conn, validIdentity(), bytes.NewReader(pack), int64(len(pack)))
		_ = conn.Close()

		if !errors.Is(err, ErrBusy) {
			t.Fatalf("Start = %v, want the guest's refusal", err)
		}
	}
}

// A GUEST THAT REFUSED A START BEFORE READING ITS PACK READS PAST THE REST OF IT before
// it hangs up, so the node's writing ends in the guest's end and never in a reset that
// could take the refusal with it.
func TestAGuestThatRefusedReadsPastTheRestOfThePack(t *testing.T) {
	t.Parallel()

	conn := answering(t, &fakeBrowsers{startErr: ErrBusy})

	const size = 1 << 20

	req := mustMarshal(t, controlRequest{Op: opStart, Identity: mustMarshal(t, validIdentity()), Profile: size})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}

	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// THE PACK IS WRITTEN WHILE THE REPLY IS READ, as Start writes it.
	type write struct {
		n   int
		err error
	}

	written := make(chan write, 1)

	go func() {
		n, err := conn.Write(make([]byte, size))
		written <- write{n, err}
	}()

	if _, err := readReply(bufio.NewReader(conn), expect{refusals: startRefusals}); !errors.Is(err, ErrBusy) {
		t.Fatalf("the guest answered %v, want ErrBusy", err)
	}

	if w := <-written; w.err != nil || w.n != size {
		t.Errorf("the rest of the pack: %d of %d bytes written, %v; want the guest to read past it", w.n, size, w.err)
	}
}

// A REPLY WHOSE GUEST SAYS NOTHING MORE AND STAYS IS NOT A REPLY THAT ENDED: the node
// cannot tell what would have followed, and refuses it.
func TestAReplyCutOffByItsDeadlineIsRefused(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	t.Cleanup(func() {
		_ = node.Close()
		_ = guest.Close()
	})

	go func() {
		if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
			return
		}

		_, _ = io.WriteString(guest, `{"ok":true,"state":"idle"}`+"\n") //nolint:errcheck // a node that hung up
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	if _, err := Status(ctx, node); !errors.Is(err, ErrUnknown) {
		t.Errorf("a reply whose guest stayed silent past the deadline: %v, want ErrUnknown", err)
	}
}

// failingSource hands back its last bytes with an error, as a reader may.
type failingSource struct{ sent bool }

func (f *failingSource) Read(p []byte) (int, error) {
	if f.sent {
		return 0, io.EOF
	}

	f.sent = true

	return copy(p, "pack"), errors.New("the disk under the pack failed")
}

// THE NODE'S OWN PACK FAILING IS SAID AS ITS OWN, and the guest is never given what it
// read as a whole pack: the bytes the failing read handed back are withheld.
func TestAPackWhoseSourceFailedIsNeverSentWhole(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{readPack: true}

	_, err := Start(t.Context(), answering(t, f), validIdentity(), &failingSource{}, 4)
	if err == nil || !strings.Contains(err.Error(), "read the pack to send") {
		t.Errorf("Start = %v, want the pack's own failure", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.started) != 0 || f.pack != nil {
		t.Errorf("the guest started with %q from a pack whose source failed", f.pack)
	}
}

// A START WITHOUT A PACK REFUSED FOR ONE IS A GUEST THAT DOES NOT FOLLOW THE PROTOCOL.
func TestAStartWithoutAPackIsNotRefusedForOne(t *testing.T) {
	t.Parallel()

	_, err := Start(t.Context(), replyFrom(t, `{"ok":false,"error":"pack_invalid"}`+"\n"), validIdentity(), nil, 0)
	if !errors.Is(err, ErrUnknown) {
		t.Errorf("Start = %v, want ErrUnknown", err)
	}
}

// resetConn is a guest that reads one request and answers it with reply, whole, and
// then a reset: the order the reset's meaning is asked in, never left to timing.
type resetConn struct {
	net.Conn
	reply []byte
}

func (c *resetConn) Read(p []byte) (int, error) {
	if len(c.reply) == 0 {
		return 0, syscall.ECONNRESET
	}

	n := copy(p, c.reply)
	c.reply = c.reply[n:]

	return n, nil
}

func (c *resetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *resetConn) SetDeadline(time.Time) error      { return nil }
func (c *resetConn) SetReadDeadline(time.Time) error  { return nil }
func (c *resetConn) SetWriteDeadline(time.Time) error { return nil }
func (c *resetConn) Close() error                     { return nil }

// resetGuest is a resetConn answering reply.
func resetGuest(_ *testing.T, reply string) net.Conn { return &resetConn{reply: []byte(reply)} }

// A RESET ENDS ONLY A START'S REFUSAL: a guest hangs up on a pack it did not read, and
// on nothing else, so after any other reply a reset is no end the node can trust.
func TestOnlyAStartsRefusalMayEndInAReset(t *testing.T) {
	t.Parallel()

	if _, err := Stop(t.Context(), resetGuest(t, `{"ok":false,"error":"busy"}`+"\n"), testLaunch, false,
		io.Discard); !errors.Is(err, ErrUnknown) {
		t.Errorf("a stop's refusal ended by a reset: %v, want ErrUnknown", err)
	}

	if _, err := Status(t.Context(), resetGuest(t, `{"ok":true,"state":"idle"}`+"\n")); !errors.Is(err, ErrUnknown) {
		t.Errorf("a status ended by a reset: %v, want ErrUnknown", err)
	}

	if _, err := Start(t.Context(), resetGuest(t, `{"ok":false,"error":"busy"}`+"\n"), validIdentity(), nil,
		0); !errors.Is(err, ErrBusy) {
		t.Errorf("a start's refusal ended by a reset: %v, want ErrBusy", err)
	}
}

// A PACK SHORTER THAN THE SIZE IT WAS GIVEN AS IS THE NODE'S OWN FAILURE; one whose last
// bytes come with its end is whole.
func TestAShortPackIsTheNodesOwn(t *testing.T) {
	t.Parallel()

	_, err := Start(t.Context(), answering(t, &fakeBrowsers{readPack: true}), validIdentity(),
		strings.NewReader("four"), 10)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "read the pack to send") {
		t.Errorf("Start with a short pack = %v, want the node's own unexpected end", err)
	}

	f := &fakeBrowsers{readPack: true}

	if _, err := Start(t.Context(), answering(t, f), validIdentity(), iotest.DataErrReader(strings.NewReader("four")),
		4); err != nil {
		t.Errorf("Start with a pack whose last bytes came with its end = %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if string(f.pack) != "four" {
		t.Errorf("the guest was given %q, want the whole pack", f.pack)
	}
}

// A PACK OF NO BYTES IS REFUSED BY THE NODE ITSELF: the guest would take it for none and
// answer a fresh profile as the saved one. Nothing is sent.
func TestAPackOfNoBytesIsNeverSentAsARestore(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	defer node.Close()
	defer guest.Close()

	sent := make(chan int, 1)

	go func() {
		if err := guest.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			sent <- -1

			return
		}

		n, err := guest.Read(make([]byte, 1))
		if err != nil && !isTimeout(err) {
			n = -1
		}

		sent <- n
	}()

	if _, err := Start(t.Context(), node, validIdentity(), strings.NewReader(""), 0); !errors.Is(err, ErrPackInvalid) {
		t.Errorf("a restore of no bytes: %v, want ErrPackInvalid", err)
	}

	if n := <-sent; n != 0 {
		t.Error("a restore of no bytes was sent to the guest")
	}
}
