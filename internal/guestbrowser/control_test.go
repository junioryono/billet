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
	"testing"
)

// fakeBrowsers is the engine as a control test drives it.
type fakeBrowsers struct {
	mu       sync.Mutex
	started  []Identity
	pack     []byte
	readPack bool
	startErr error
	stopErr  error
	saved    []byte
	state    State
	saves    []bool
}

func (f *fakeBrowsers) Start(_ context.Context, id Identity, pack io.Reader) (Started, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.startErr != nil {
		return Started{}, f.startErr
	}

	if pack != nil && f.readPack {
		b, err := io.ReadAll(pack)
		if err != nil {
			return Started{}, err
		}

		f.pack = b
	}

	f.started = append(f.started, id)

	return Started{Product: id.product()}, nil
}

func (f *fakeBrowsers) Stop(_ context.Context, save bool) (*Saved, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.saves = append(f.saves, save)

	if f.stopErr != nil {
		return nil, f.stopErr
	}

	if !save {
		return nil, nil
	}

	return &Saved{Size: int64(len(f.saved)), Body: io.NopCloser(bytes.NewReader(f.saved))}, nil
}

func (f *fakeBrowsers) Status() State {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.state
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

// THE TWO HALVES SPEAK ONE PROTOCOL: a start carries its identity and its pack, a stop
// with a save brings the pack back, and a status is the engine's.
func TestTheNodesHalfDrivesTheGuestsHalf(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{readPack: true, saved: []byte("a saved pack"), state: StateRunning}
	pack := []byte("a pack to restore")

	started, err := Start(t.Context(), answering(t, f), validIdentity(), bytes.NewReader(pack), int64(len(pack)))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if started.Product != "Chrome/158.0.8127.88" || len(f.started) != 1 || f.started[0].Locale != "de-DE" ||
		!bytes.Equal(f.pack, pack) {
		t.Errorf("started %+v; the engine had %+v and the pack %q", started, f.started, f.pack)
	}

	var out bytes.Buffer

	n, err := Stop(t.Context(), answering(t, f), true, &out)
	if err != nil || n != int64(len("a saved pack")) || out.String() != "a saved pack" {
		t.Errorf("Stop = %d, %v, the pack %q", n, err, out.String())
	}

	if n, err := Stop(t.Context(), answering(t, f), false, &out); err != nil || n != 0 {
		t.Errorf("a stop without a save = %d, %v", n, err)
	}

	if state, err := Status(t.Context(), answering(t, f)); err != nil || state != StateRunning {
		t.Errorf("Status = %q, %v", state, err)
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
	if _, err := Stop(t.Context(), answering(t, f), true, io.Discard); !errors.Is(err, ErrUncleanExit) {
		t.Errorf("Stop = %v, want ErrUncleanExit", err)
	}

	// AN ERROR OF THE ENGINE'S OWN leaves the guest as internal, saying nothing more.
	f = &fakeBrowsers{startErr: errors.New("open /run/billet/browser/launch-1/profile: no space")}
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

// scripted answers one request with reply, as a guest that says what it likes.
func scripted(t *testing.T, reply string) net.Conn {
	t.Helper()

	node, guest := net.Pipe()

	go func() {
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

	t.Cleanup(func() { _ = node.Close() })

	return node
}

// WHAT A GUEST SAYS OUTSIDE THE VOCABULARY IS ErrUnknown, and nothing of it is quoted.
func TestTheNodeNeverBelievesOrQuotesTheGuest(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"a code it does not know":    `{"ok":false,"error":"rm -rf /"}` + "\n",
		"an unknown field":           `{"ok":true,"state":"running","product":"Chrome/1.2.3.4","secret":"x"}` + "\n",
		"a product of another shape": `{"ok":true,"state":"running","product":"<script>evil</script>"}` + "\n",
		"a state there is not":       `{"ok":true,"state":"pwned","product":"Chrome/1.2.3.4"}` + "\n",
		"a line past the bound":      `{"ok":false,"error":"` + strings.Repeat("evil", maxReplyLine) + `"}` + "\n",
		"no line at all":             "evil",
		"not JSON":                   "evil\n",
		"a start that did not run":   `{"ok":true,"state":"idle","product":"Chrome/1.2.3.4"}` + "\n",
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

	// A FIELD THAT IS NOT AN IDENTITY'S IS DROPPED, the code kept.
	_, err := Start(t.Context(), scripted(t, `{"ok":false,"error":"identity_mismatch","field":"evil"}`+"\n"),
		validIdentity(), nil, 0)
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityMismatch || e.Field != "" {
		t.Errorf("Start = %v, want identity_mismatch with no field", err)
	}

	// A SAVE THE GUEST CUTS SHORT IS NOT A PACK.
	var out bytes.Buffer
	if _, err := Stop(t.Context(), scripted(t, `{"ok":true,"state":"idle","profile":100}`+"\nshort"), true, &out); !errors.Is(err, ErrUnknown) {
		t.Errorf("a short pack: %v, want ErrUnknown", err)
	}

	if _, err := Stop(t.Context(), scripted(t, `{"ok":true,"state":"idle","profile":`+
		"999999999999"+`}`+"\n"), true, &out); !errors.Is(err, ErrUnknown) {
		t.Errorf("a pack past the bound: %v, want ErrUnknown", err)
	}
}

func TestTheGuestRefusesARequestItDoesNotKnow(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]string{
		"an operation there is not": `{"op":"exec"}`,
		"an unknown field":          `{"op":"status","shell":"sh"}`,
		"a start with a save":       `{"op":"start","save":true}`,
		"a stop with an identity":   `{"op":"stop","identity":{}}`,
		"a negative pack":           `{"op":"start","identity":` + string(mustMarshal(t, validIdentity())) + `,"profile":-1}`,
		"a pack past the bound": `{"op":"start","identity":` + string(mustMarshal(t, validIdentity())) +
			`,"profile":` + "999999999999" + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeBrowsers{}
			conn := answering(t, f)

			if _, err := io.WriteString(conn, req+"\n"); err != nil {
				t.Fatal(err)
			}

			r, err := readReply(bufio.NewReader(conn))
			if err == nil || r.OK {
				t.Fatalf("the guest accepted %s", req)
			}

			if len(f.started) != 0 || len(f.saves) != 0 {
				t.Error("the engine acted on it")
			}
		})
	}
}

// SERVED, THE CONTROL PORT TAKES A FEW CONNECTIONS AT A TIME AND ENDS WITH ITS CONTEXT.
func TestServeControlAnswersUntilItsContextEnds(t *testing.T) {
	t.Parallel()

	l := listen(t)

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- ServeControl(ctx, l, &fakeBrowsers{state: StateIdle}, slog.New(slog.DiscardHandler)) }()

	conn := dial(t, l.Addr().String())

	if state, err := Status(t.Context(), conn); err != nil || state != StateIdle {
		t.Errorf("Status = %q, %v", state, err)
	}

	cancel()

	if err := <-served; err != nil {
		t.Errorf("ServeControl = %v after its context ended", err)
	}
}

// FuzzReadReply holds the node's reading of a guest's reply to its property: whatever a
// guest writes, the answer is a refusal in the vocabulary, ErrUnknown, or a reply whose
// every field is one the node accepts.
func FuzzReadReply(f *testing.F) {
	for _, seed := range []string{
		`{"ok":true,"state":"running","product":"Chrome/158.0.8127.88"}` + "\n",
		`{"ok":true,"state":"idle","profile":30067}` + "\n",
		`{"ok":false,"error":"identity_mismatch","field":"timezone"}` + "\n",
		`{"ok":false,"error":"rm -rf /"}` + "\n",
		"evil",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := readReply(bufio.NewReader(bytes.NewReader(data)))
		if err != nil {
			e, ok := errors.AsType[*Error](err)
			if !ok || (e.Code != CodeUnknown && !known(e.Code)) {
				t.Fatalf("a refusal outside the vocabulary: %v", err)
			}

			if e.Field != "" && !slices.Contains(Fields, e.Field) {
				t.Fatalf("a field outside the identity's: %q", e.Field)
			}

			return
		}

		if !r.OK || r.Error != "" || r.Profile < 0 || r.Profile > MaxPack ||
			(r.Product != "" && !productShape.MatchString(r.Product)) {
			t.Fatalf("a reply the node should not have accepted: %+v", r)
		}
	})
}
