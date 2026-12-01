package awsjson

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	theSecret = "wJalrXUtnFEMI-SECRET-DO-NOT-LEAK"
	theToken  = "SESSION-TOKEN-DO-NOT-LEAK"
)

// storedCreds is a source that keeps its credential in FIELDS and redacts
// nothing, as anything implemented outside billet would.
//
// IT EXISTS SO THE CLIENT'S OWN RENDERING IS WHAT IS UNDER TEST. A source that
// redacts itself, or one that holds nothing, both make every container rendering
// clean for a reason that is not the container's doing — which is the "the member
// must be able to leak" rule that cost three review findings to learn.
type storedCreds struct {
	secret string
	token  string
}

func (c storedCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{
		AccessKeyID:     "AKIDEXAMPLE",
		SecretAccessKey: c.secret,
		SessionToken:    c.token,
	}, nil
}

// EVERY RENDERING OF THE SHARED CLIENT HIDES ITS CREDENTIALS.
//
// THE CLIENT IS NOW THE TYPE THAT HOLDS THE SOURCE, so it is the type this rule
// attaches to. Every verb is exercised because each ignores the others: slog's
// JSON handler never consults fmt, `%#v` never consults String, and implementing
// Format means fmt never consults String or GoString at all — which is why String
// and GoString are also called DIRECTLY.
func TestEveryRenderingOfTheSharedClientHidesItsCredentials(t *testing.T) {
	c := New("codebuild", "us-west-2", storedCreds{secret: theSecret, token: theToken})

	render := func(format string, v any) string { return fmt.Sprintf(format, v) }

	renderings := map[string]string{
		"%v value":            render("%v", *c),
		"%v pointer":          render("%v", c),
		"%+v value":           render("%+v", *c),
		"%+v pointer":         render("%+v", c),
		"%#v value":           render("%#v", *c),
		"%#v pointer":         render("%#v", c),
		"%s value":            render("%s", *c),
		"%d value":            render("%d", *c),
		"%q value":            render("%q", *c),
		"String() direct":     c.String(),
		"GoString() direct":   c.GoString(),
		"LogValue() direct":   c.LogValue().String(),
		"slog attr":           renderSlog(t, *c),
		"slog attr pointer":   renderSlog(t, c),
		"json.Marshal":        marshal(t, *c),
		"json.Marshal ptr":    marshal(t, c),
		"inside a struct":     fmt.Sprintf("%+v", struct{ C Client }{C: *c}),
		"inside a struct ptr": fmt.Sprintf("%+v", struct{ C *Client }{C: c}),
		"inside a slice":      fmt.Sprintf("%+v", []Client{*c}),
		"inside a map":        fmt.Sprintf("%+v", map[string]Client{"c": *c}),
	}

	for name, got := range renderings {
		for _, secret := range []string{theSecret, theToken} {
			if strings.Contains(got, secret) {
				t.Errorf("%s leaked a credential: %s", name, got)
			}
		}

		// AND IT STILL SAYS SOMETHING USEFUL. A redaction that renders nothing
		// turns every diagnostic about this client into a blank, so the name it was
		// built with — an identifier rather than a secret — has to survive.
		if !strings.Contains(got, "codebuild") {
			t.Errorf("%s renders nothing identifying (%q), so a diagnostic about this "+
				"client would say nothing", name, got)
		}
	}
}

// AND THE ASSERTION HAS TO BE ABLE TO FAIL.
//
// A redaction test whose subject never held a secret is the vacuous case: it
// passes against a type with no methods at all.
func TestTheSharedClientRedactionAssertionWouldCatchALeak(t *testing.T) {
	type leaky struct {
		Name   string
		Secret string
	}

	got := fmt.Sprintf("%+v", leaky{Name: "codebuild", Secret: theSecret})
	if !strings.Contains(got, theSecret) {
		t.Fatal("the control case did not leak, so the assertions above prove nothing")
	}
}

func renderSlog(t *testing.T, v any) string {
	t.Helper()

	var b strings.Builder

	slog.New(slog.NewJSONHandler(&b, nil)).Info("rendering", "client", v)

	return b.String()
}

func marshal(t *testing.T, v any) string {
	t.Helper()

	body, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	return string(body)
}

// A VERB THAT DOES NOT FIT turns every method off, and fmt's refusal prints the value it
// refused following one pointer to a struct: a client held in an unexported field, or
// by pointer there, shows no credential, because the source is two pointers deep.
func TestARefusedVerbShowsNoCredential(t *testing.T) {
	c := New("codebuild", "us-west-2", storedCreds{secret: theSecret, token: theToken})

	hidden := struct {
		v Client
		p *Client
	}{*c, c}

	for _, bad := range []string{"%t", "%p", "%w", "%z"} {
		for name, got := range map[string]string{
			"value": fmt.Sprintf(bad, *c), "pointer": fmt.Sprintf(bad, c), "unexported fields": fmt.Sprintf(bad, hidden),
			"error": fmt.Errorf(bad, hidden).Error(),
		} {
			for _, secret := range []string{theSecret, theToken} {
				if strings.Contains(got, secret) {
					t.Errorf("%s of the %s leaked a credential: %s", bad, name, got)
				}
			}
		}
	}

	if src, ok := c.CredentialSource().(storedCreds); !ok || src.secret != theSecret {
		t.Errorf("the client no longer holds its source: %#v", c.CredentialSource())
	}
}

// AN ANSWER THAT DOES NOT DECODE CHANGES NOTHING: a field set before a later one fails
// is never left behind for a retry's answer to complete.
func TestAnAnswerThatDoesNotDecodeChangesNothing(t *testing.T) {
	var out struct {
		KeyID     string `json:"KeyId"`
		Plaintext []byte `json:"Plaintext"`
	}

	if err := decodeFresh([]byte(`{"KeyId":"from-a-broken-answer","Plaintext":42}`), &out); err == nil {
		t.Fatal("an answer with a field of the wrong type decoded")
	}

	if out.KeyID != "" {
		t.Errorf("a broken answer left KeyId %q behind", out.KeyID)
	}

	if err := decodeFresh([]byte(`{"Plaintext":"YQ=="}`), &out); err != nil || out.KeyID != "" ||
		string(out.Plaintext) != "a" {
		t.Errorf("the next answer: %+v, %v; want only its own fields", out, err)
	}
}

// A RETRY'S ANSWER IS ITS OWN: an attempt whose answer did not decode leaves nothing
// behind for the next attempt's answer to be combined with.
func TestARetrysAnswerIsItsOwn(t *testing.T) {
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			if _, err := w.Write([]byte(`{"KeyId":"from-a-broken-answer","Plaintext":42}`)); err != nil {
				t.Errorf("answer: %v", err)
			}

			return
		}

		if _, err := w.Write([]byte(`{"Plaintext":"YQ=="}`)); err != nil {
			t.Errorf("answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c := New("test", "us-west-2", awscreds.Static{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "s"})
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	var out struct {
		KeyID     string `json:"KeyId"`
		Plaintext []byte `json:"Plaintext"`
	}

	if err := c.Invoke(t.Context(), srv.URL+"/", "kms", "TrentService.Decrypt", "Decrypt", map[string]string{},
		&out, func(error) bool { return true }); err != nil {
		t.Fatalf("Invoke: %v", err)
	}

	if n := calls.Load(); n != 2 {
		t.Fatalf("Invoke asked %d times, want twice: the test proves nothing", n)
	}

	if out.KeyID != "" || string(out.Plaintext) != "a" {
		t.Errorf("the retried answer: %+v; want only its own fields", out)
	}
}
