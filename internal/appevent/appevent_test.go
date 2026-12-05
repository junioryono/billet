package appevent

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The specification's own example (the Standard Webhooks repository's verification
// example, read 2026-12-04): what any receiver's library checks a signature against.
func TestASignatureIsTheSpecificationsOwn(t *testing.T) {
	t.Parallel()

	secret, err := ParseSecret("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatalf("parse the example's secret: %v", err)
	}

	got, err := Sign([]Secret{secret}, "msg_p5jXN8AQM9LWM0D4loKWxJek", time.Unix(1614265330, 0),
		[]byte(`{"test": 2432232314}`))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Fatalf("the signature is %q, and the specification's example is %q", got, want)
	}
}

func TestARotationSignsWithBothSecrets(t *testing.T) {
	t.Parallel()

	current, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	prior, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	at, body := time.Unix(1_700_000_000, 0), []byte(`{}`)

	both, err := Sign([]Secret{current, prior}, "id", at, body)
	if err != nil {
		t.Fatal(err)
	}

	alone := func(s Secret) string {
		one, err := Sign([]Secret{s}, "id", at, body)
		if err != nil {
			t.Fatal(err)
		}

		return one
	}

	if want := alone(current) + " " + alone(prior); both != want || alone(current) == alone(prior) {
		t.Fatalf("a rotation's header is %q, not each secret's signature in turn (%q)", both, want)
	}

	if _, err := Sign(nil, "id", at, body); !errors.Is(err, ErrBadSecret) {
		t.Fatalf("signing with no secret answered %v", err)
	}

	if _, err := Sign([]Secret{{}}, "id", at, body); !errors.Is(err, ErrBadSecret) {
		t.Fatalf("signing with an empty secret answered %v", err)
	}
}

func TestASecretIsReadBackAsItWasWritten(t *testing.T) {
	t.Parallel()

	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	again, err := ParseSecret(s.Text())
	if err != nil || again.Text() != s.Text() || !strings.HasPrefix(s.Text(), "whsec_") {
		t.Fatalf("a secret read back as %v, %v", again.Text() == s.Text(), err)
	}

	of := func(n int) string { return "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, n)) }

	for _, bad := range []string{"", "whsec_", "whsec_!!!!", "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "whsec_AAAA",
		"whsec_" + strings.Repeat("A", 100), of(23), of(65)} {
		if _, err := ParseSecret(bad); !errors.Is(err, ErrBadSecret) || strings.Contains(err.Error(), "MfKQ") {
			t.Errorf("ParseSecret(%q) answered %v", bad, err)
		}
	}

	for _, good := range []string{of(24), of(64)} {
		if _, err := ParseSecret(good); err != nil {
			t.Errorf("a secret of %d characters is refused: %v", len(good), err)
		}
	}
}

// renderings is every way a value can be written out, each named.
func renderings(t *testing.T, v any) map[string]string {
	t.Helper()

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("m", "v", v)

	var text bytes.Buffer

	slog.New(slog.NewTextHandler(&text, nil)).Info("m", "v", v)

	marshalled, err := json.Marshal(v)
	if err != nil {
		t.Errorf("marshal: %v", err)
	}

	out := map[string]string{
		"%v": fmt.Sprintf("%v", v), "%+v": fmt.Sprintf("%+v", v), "%#v": fmt.Sprintf("%#v", v),
		"%s": fmt.Sprintf("%s", v), "%q": fmt.Sprintf("%q", v), "%x": fmt.Sprintf("%x", v),
		"%d": fmt.Sprintf("%d", v), "%t": fmt.Sprintf("%t", v), "%p": fmt.Sprintf("%p", v),
		"json": string(marshalled), "slog json": logged.String(), "slog text": text.String(),
	}

	if m, ok := v.(encoding.TextMarshaler); ok {
		text, err := m.MarshalText()
		if err != nil {
			t.Errorf("MarshalText: %v", err)
		}

		out["text"] = string(text)
	}

	return out
}

func TestASecretIsNeverRendered(t *testing.T) {
	t.Parallel()

	s, err := ParseSecret("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}

	type holder struct {
		Secret  Secret
		secret  Secret
		Secrets []Secret
	}

	raw := string(s.key())

	for name, v := range map[string]any{"value": s, "pointer": &s, "struct": holder{Secret: s, secret: s,
		Secrets: []Secret{s}}, "struct pointer": &holder{Secret: s, secret: s}} {
		for how, out := range renderings(t, v) {
			if strings.Contains(out, "MfKQ9r8") || strings.Contains(out, raw) ||
				strings.Contains(out, fmt.Sprintf("%x", raw)) {
				t.Errorf("%s rendered %s showed the secret: %s", name, how, out)
			}

			// AND IT SAYS SO wherever a rendering reaches its methods: a struct printed field
			// by field, or as {}, is not a redaction. An unexported field is the residual.
			if how != "%p" && name != "struct" && name != "struct pointer" && !strings.Contains(out, redactedSecret) {
				t.Errorf("%s rendered %s without its redaction: %s", name, how, out)
			}
		}
	}
}

func event() Event {
	return Event{ID: strings.Repeat("a", 32), Seq: 7, ApplicationID: strings.Repeat("b", 32), Type: SessionEnded,
		At:   time.Date(2026, 12, 4, 10, 0, 0, 0, time.FixedZone("x", 3600)),
		Data: Data{SessionID: strings.Repeat("c", 32), State: "released", ReleaseReason: "idle_timeout"}}
}

func TestAnEventRendersAsTheContractSays(t *testing.T) {
	t.Parallel()

	e := event()

	body, err := Render(&e)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"id":"` + e.ID + `","type":"session.ended","timestamp":"2026-12-04T09:00:00Z","application_id":"` +
		e.ApplicationID + `","seq":7,"data":{"session_id":"` + e.Data.SessionID +
		`","state":"released","release_reason":"idle_timeout"}}`
	if string(body) != want {
		t.Fatalf("rendered\n%s\nwant\n%s", body, want)
	}

	e.Data = Data{ContextID: strings.Repeat("d", 32), ExternalID: "user-1", ProbedAt: time.Unix(0, 0)}
	e.Type = ContextNeedsSignIn

	body, err = Render(&e)
	if err != nil || !strings.Contains(string(body), `"probed_at":"1970-01-01T00:00:00Z"`) ||
		!strings.Contains(string(body), `"external_id":"user-1"`) {
		t.Fatalf("a sign-in's event rendered %s, %v", body, err)
	}
}

// A DATA FIELD OUTSIDE ITS SHAPE IS LEFT OUT, never refused and never sent: the event is
// told, and a sentence a node or a guest wrote that reached one of the fields does not
// reach a receiver.
func TestADataFieldOutsideItsShapeIsLeftOut(t *testing.T) {
	t.Parallel()

	sentence := "its start proved nothing started: guest said this"

	for name, edit := range map[string]func(*Data){
		"session":          func(d *Data) { d.SessionID = sentence },
		"context":          func(d *Data) { d.ContextID = strings.Repeat("A", 32) },
		"version":          func(d *Data) { d.VersionID = sentence },
		"view":             func(d *Data) { d.ViewID = sentence },
		"state":            func(d *Data) { d.State = sentence },
		"reason":           func(d *Data) { d.ReleaseReason = sentence },
		"mode":             func(d *Data) { d.Mode = "View" },
		"external, long":   func(d *Data) { d.ExternalID = strings.Repeat("guest said this ", 20) },
		"external, 257":    func(d *Data) { d.ExternalID = "guest said" + strings.Repeat("x", 247) },
		"external, ctl":    func(d *Data) { d.ExternalID = "guest said this\n" },
		"external, broken": func(d *Data) { d.ExternalID = "guest said this \xff" },
	} {
		e := event()
		edit(&e.Data)

		body, err := Render(&e)
		if err != nil || strings.Contains(string(body), "guest said") || strings.Contains(string(body), "AAAA") ||
			strings.Contains(string(body), "View") || !strings.Contains(string(body), `"type":"session.ended"`) {
			t.Errorf("%s: rendered %s, %v", name, body, err)
		}

		// ONLY THAT FIELD IS LEFT OUT: the rest of its data is told.
		if name != "session" && !strings.Contains(string(body), `"session_id":"`+strings.Repeat("c", 32)+`"`) {
			t.Errorf("%s: a field outside its shape took the rest of the data with it: %s", name, body)
		}
	}
}

// AN EXTERNAL ID AT ITS BOUND IS KEPT, a byte past it left out.
func TestAnExternalIDAtItsBoundIsKept(t *testing.T) {
	t.Parallel()

	e := event()
	e.Data.ExternalID = strings.Repeat("x", 256)

	body, err := Render(&e)
	if err != nil || !strings.Contains(string(body), `"external_id":"`+e.Data.ExternalID+`"`) {
		t.Fatalf("an external id of 256 bytes rendered %s, %v", body, err)
	}
}

// AN EVENT'S DATA HAS NO FIELD FOR WHAT A GUEST WROTE: every field is an id, a word, a
// bounded external id or a time, so adding a free-text field fails here first.
func TestAnEventsDataHoldsNothingButIdsWordsAndTimes(t *testing.T) {
	t.Parallel()

	allowed := map[string]string{
		"SessionID": "id", "ContextID": "id", "VersionID": "id", "ViewID": "id", "ExternalID": "external",
		"Mode": "word", "State": "word", "ReleaseReason": "word", "ProbedAt": "time",
	}

	typ := reflect.TypeFor[Data]()
	for i := range typ.NumField() {
		if _, ok := allowed[typ.Field(i).Name]; !ok {
			t.Errorf("Data.%s is no id, word or time; a field a guest could fill never reaches an event",
				typ.Field(i).Name)
		}
	}

	if typ.NumField() != len(allowed) {
		t.Errorf("Data has %d fields, and this test knows %d", typ.NumField(), len(allowed))
	}
}

func TestAnEventOutsideTheVocabularyIsRefused(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*Event){
		"type":        func(e *Event) { e.Type = "session.whatever" },
		"id":          func(e *Event) { e.ID = "x" },
		"application": func(e *Event) { e.ApplicationID = "" },
		"seq":         func(e *Event) { e.Seq = 0 },
		"time":        func(e *Event) { e.At = time.Time{} },
	} {
		e := event()
		edit(&e)

		if body, err := Render(&e); !errors.Is(err, ErrRefused) || body != nil {
			t.Errorf("%s: rendered %q, %v", name, body, err)
		}
	}

	for _, typ := range Types {
		e := event()
		e.Type = typ

		if _, err := Render(&e); err != nil {
			t.Errorf("%s is refused: %v", typ, err)
		}
	}
}
