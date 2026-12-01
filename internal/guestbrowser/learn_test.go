package guestbrowser

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A START THAT LEARNS SENDS ONLY WHAT ITS CALLER CHOSE, SAYS IT LEARNS, AND ANSWERS THE
// GUEST'S FIELDS: the engine is handed no guest field, whatever the caller held, and the
// identity answered is the one asked for with the guest's six read from the guest (#1022).
func TestALearningStartSendsOnlyTheChoicesAndAnswersTheGuestsFields(t *testing.T) {
	t.Parallel()

	guest := validIdentity()
	guest.CPUs, guest.DeviceMemory, guest.Chrome = 2, 4, "159.0.1.2"
	f := &fakeBrowsers{guest: guest}

	asked := validIdentity()
	asked.Timezone = "Asia/Tokyo"

	started, err := StartLearning(t.Context(), answering(t, f), asked, nil, 0)
	if err != nil {
		t.Fatalf("StartLearning: %v", err)
	}

	if !slices.Equal(f.learns, []bool{true}) {
		t.Fatalf("the engine was asked to learn %v, want once and true", f.learns)
	}

	sent := f.started[0]
	if sent.Chrome != "" || sent.UserAgent != "" || sent.CPUs != 0 || sent.DeviceMemory != 0 ||
		sent.WebGLRenderer != "" || sent.Fonts != "" {
		t.Errorf("the engine was sent a guest field: %+v", sent)
	}

	if sent.Timezone != "Asia/Tokyo" || sent.Locale != asked.Locale {
		t.Errorf("the engine was not sent the caller's choices: %+v", sent)
	}

	want := asked
	want.Chrome, want.CPUs, want.DeviceMemory = guest.Chrome, guest.CPUs, guest.DeviceMemory

	if !reflect.DeepEqual(started.Identity, want) || started.Product != "Chrome/159.0.1.2" || started.Launch != testLaunch {
		t.Errorf("StartLearning answered %+v, want the identity %+v", started, want)
	}
}

// A START THAT PINS NEVER LEARNS, whatever its identity: it is sent whole, says it does not
// learn, and is answered its own identity.
func TestAPinnedStartNeverLearns(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{}

	started, err := Start(t.Context(), answering(t, f), validIdentity(), nil, 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if !slices.Equal(f.learns, []bool{false}) || !reflect.DeepEqual(f.started[0], validIdentity()) {
		t.Errorf("a pinned start reached the engine as learn=%v with %+v", f.learns, f.started)
	}

	if !reflect.DeepEqual(started.Identity, validIdentity()) {
		t.Errorf("a pinned start answered %+v", started.Identity)
	}
}

// AN IDENTITY OF CHOICES ALONE IS NOT A START THAT LEARNS: sent without learning, it is
// refused as invalid on its first guest field, never read as a learn.
func TestEmptyGuestFieldsNeverMeanLearn(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{}

	_, err := Start(t.Context(), answering(t, f), validIdentity().Chosen(), nil, 0)
	if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityInvalid || e.Field != "chrome" {
		t.Errorf("Start of an identity naming no guest field = %v, want identity_invalid on chrome", err)
	}

	if len(f.started) != 0 {
		t.Errorf("the engine was asked to start %+v", f.started)
	}
}

// THE GUEST REFUSES A START THAT LEARNS AND NAMES A GUEST FIELD, by that field: a learn
// never takes a value the caller offered as the guest's.
func TestTheGuestRefusesALearnNamingAGuestField(t *testing.T) {
	t.Parallel()

	for _, field := range GuestFields {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			id := validIdentity().Chosen()

			switch field {
			case "chrome":
				id.Chrome = "158.0.8127.88"
			case "user_agent":
				id.UserAgent = "Mozilla/5.0"
			case "cpus":
				id.CPUs = 4
			case "device_memory":
				id.DeviceMemory = 8
			case "webgl_renderer":
				id.WebGLRenderer = "ANGLE"
			case "fonts":
				id.Fonts = validIdentity().Fonts
			}

			body, err := json.Marshal(id)
			if err != nil {
				t.Fatal(err)
			}

			f := &fakeBrowsers{}
			conn := answering(t, f)

			if err := sendRequest(conn, controlRequest{Op: opStart, Identity: body, Learn: true}); err != nil {
				t.Fatal(err)
			}

			_, err = readReply(bufio.NewReader(conn), expect{refusals: startRefusals, resetEnds: true})
			if e, ok := errors.AsType[*Error](err); !ok || e.Code != CodeIdentityInvalid || e.Field != field {
				t.Errorf("a learn naming %s = %v, want identity_invalid on it", field, err)
			}

			if len(f.started) != 0 {
				t.Errorf("the engine was asked to start %+v", f.started)
			}
		})
	}
}

// AN ENGINE OLDER THAN LEARNING refuses the request it cannot read, and the node says
// the image predates browser sessions rather than that its own request was wrong.
func TestAnEngineThatCannotLearnIsSaidToPredateSessions(t *testing.T) {
	t.Parallel()

	_, err := StartLearning(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"),
		validIdentity(), nil, 0)
	if !errors.Is(err, ErrEngineTooOld) || !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("StartLearning against an engine that cannot learn = %v, want ErrEngineTooOld", err)
	}

	// A PINNED START REFUSED THE SAME IS NOT SAID TO BE AN OLD ENGINE: its request is one
	// every engine reads.
	if _, err := Start(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"),
		validIdentity(), nil, 0); errors.Is(err, ErrEngineTooOld) || !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("Start refused as a request it cannot read = %v, want ErrRequestInvalid alone", err)
	}
}

// WHAT A GUEST LEARNED IS HELD TO WHAT WAS ASKED: an identity that changed a chosen field,
// one that is not whole, or a product that is not its build, is the guest not following
// the protocol, and nothing it said is quoted.
func TestALearnedIdentityIsHeldToTheChoicesAskedFor(t *testing.T) {
	t.Parallel()

	moved := validIdentity()
	moved.Timezone = "Asia/Tokyo"

	unpinnable := validIdentity()
	unpinnable.WebGLRenderer = ""

	for name, answer := range map[string]Identity{"a chosen field moved": moved, "a guest field missing": unpinnable} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeBrowsers{answer: &answer}

			_, err := StartLearning(t.Context(), answering(t, f), validIdentity(), nil, 0)
			if !errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "Tokyo") {
				t.Errorf("StartLearning answered %+v = %v, want ErrUnknown quoting nothing", answer, err)
			}
		})
	}

	f := &fakeBrowsers{product: "Chrome/1.2.3.4"}
	if _, err := StartLearning(t.Context(), answering(t, f), validIdentity(), nil, 0); !errors.Is(err, ErrUnknown) {
		t.Errorf("a learned identity whose product is another build = %v, want ErrUnknown", err)
	}
}

// AN IDENTITY ONLY WHERE IT WAS ASKED FOR: a pinned start's reply, a stop's and a status's
// that carry one are the guest not following the protocol, and a learning start's that
// carries none is too.
func TestAnIdentityIsAnsweredOnlyToAStartThatLearns(t *testing.T) {
	t.Parallel()

	body, err := json.Marshal(validIdentity())
	if err != nil {
		t.Fatal(err)
	}

	identity := `,"identity":` + string(body)
	running := `{"ok":true,"state":"running","product":"Chrome/158.0.8127.88","launch":"` + testLaunch + `"`

	cases := map[string]func(net.Conn) error{
		"a pinned start": func(c net.Conn) error {
			_, err := Start(t.Context(), c, validIdentity(), nil, 0)

			return err
		},
		"a stop": func(c net.Conn) error {
			_, err := Stop(t.Context(), c, testLaunch, false, io.Discard)

			return err
		},
		"a status": func(c net.Conn) error {
			_, err := Status(t.Context(), c)

			return err
		},
	}

	replies := map[string]string{
		"a pinned start": running + identity + "}\n",
		"a stop":         `{"ok":true,"state":"idle"` + identity + "}\n",
		"a status":       `{"ok":true,"state":"idle"` + identity + "}\n",
	}

	for name, call := range cases {
		if err := call(replyFrom(t, replies[name])); !errors.Is(err, ErrUnknown) {
			t.Errorf("%s answered with an identity = %v, want ErrUnknown", name, err)
		}
	}

	if _, err := StartLearning(t.Context(), replyFrom(t, running+"}\n"), validIdentity(), nil, 0); !errors.Is(err,
		ErrUnknown) {
		t.Errorf("a learning start answered no identity = %v, want ErrUnknown", err)
	}

	if _, err := StartLearning(t.Context(), replyFrom(t, running+`,"identity":"x"}`+"\n"), validIdentity(), nil,
		0); !errors.Is(err, ErrUnknown) {
		t.Errorf("a learning start answered an identity that is a string = %v, want ErrUnknown", err)
	}
}

// LEARNED FROM ONE READING: the guest fields are what Chrome and the page reported and the
// fonts the engine read, and every chosen field is left as it was.
func TestLearnedTakesTheGuestFieldsFromOneReading(t *testing.T) {
	t.Parallel()

	chosen := compactIdentity().Chosen()
	o := observed{CPUs: 3, DeviceMemory: 2, WebGLRenderer: "R", Scale: 9, Timezone: "UTC"}

	got := chosen.learned(version{Product: "Chrome/158.0.8127.88", UserAgent: "UA"}, o, "sha256:fonts")

	want := chosen
	want.Chrome, want.UserAgent, want.CPUs, want.DeviceMemory, want.WebGLRenderer, want.Fonts =
		"158.0.8127.88", "UA", 3, 2, "R", "sha256:fonts"

	if !reflect.DeepEqual(got, want) {
		t.Errorf("learned = %+v, want %+v", got, want)
	}

	if !SameChoices(got, chosen) || SameChoices(got, validIdentity()) {
		t.Error("SameChoices does not hold a learned identity to the choices it was learned from")
	}

	// A COPY: the viewport the learned identity carries is its own.
	got.Viewport.Width++
	if chosen.Viewport.Width == got.Viewport.Width {
		t.Error("learned shares its viewport with the identity it was learned from")
	}
}

// A STOP THAT SAYS LEARN IS NOT A STOP the engine reads: refused before anything is ended.
func TestAStopThatSaysLearnIsRefused(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{}
	conn := answering(t, f)

	if err := sendRequest(conn, controlRequest{Op: opStop, Launch: testLaunch, Learn: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := readReply(bufio.NewReader(conn), expect{refusals: stopRefusals}); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a stop saying learn = %v, want request_invalid", err)
	}

	if len(f.stops) != 0 {
		t.Errorf("the engine was asked to stop %v", f.stops)
	}
}
