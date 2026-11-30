package agentguest

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	theToken  = "mmds-session-token"
	theSecret = "SECRET-DO-NOT-LEAK"
)

// mmdsV2 answers as Firecracker's V2 service does: a PUT for a token, then GETs that
// carry it; a GET without it is refused.
func mmdsV2(t *testing.T, values map[string]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var gets atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			if r.Header.Get("X-Metadata-Token-Ttl-Seconds") == "" {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			if _, err := w.Write([]byte(theToken)); err != nil {
				t.Errorf("answer a token: %v", err)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/latest/meta-data/billet/"):
			gets.Add(1)

			if r.Header.Get("X-Metadata-Token") != theToken {
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			v, ok := values[strings.TrimPrefix(r.URL.Path, "/latest/meta-data/billet/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)

				return
			}

			if _, err := w.Write([]byte(v)); err != nil {
				t.Errorf("answer a key: %v", err)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, &gets
}

func TestAKeyIsReadWithASessionToken(t *testing.T) {
	t.Parallel()

	srv, _ := mmdsV2(t, map[string]string{agentauth.MetadataModelCredential: `{"kind":"api-key"}`})

	got, err := MMDS{Base: srv.URL}.Read(t.Context(), agentauth.MetadataModelCredential)
	if err != nil || got != `{"kind":"api-key"}` {
		t.Fatalf("Read = %q, %v", got, err)
	}
}

// AN ANSWER IS FINAL: a key the service does not hold is ErrNotSent at once, and an
// answer too large is refused, neither asked again.
func TestAnAnswerIsNotAskedAgain(t *testing.T) {
	t.Parallel()

	srv, gets := mmdsV2(t, map[string]string{"big": strings.Repeat("x", maxValue+1)})
	m := MMDS{Base: srv.URL, Budget: 10 * time.Second}

	if _, err := m.Read(t.Context(), agentauth.MetadataHome); !errors.Is(err, ErrNotSent) {
		t.Errorf("an absent key = %v, want ErrNotSent", err)
	}

	if _, err := m.Read(t.Context(), "big"); err == nil {
		t.Error("an answer over the bound was accepted")
	}

	if gets.Load() != 2 {
		t.Errorf("answers were asked again: %d reads", gets.Load())
	}
}

// NO ANSWER IS ASKED AGAIN WITHIN THE BUDGET, AND THEN SAYS IT NEVER CAME: counted,
// and the whole budget waited, which holds however loaded the machine is.
func TestNoAnswerIsAskedAgainUntilTheBudgetEnds(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	unanswered := roundTrip(func(*http.Request) (*http.Response, error) {
		asked.Add(1)

		return nil, errors.New("connection refused")
	})

	budget := 1200 * time.Millisecond
	started := time.Now()

	_, err := MMDS{Base: "http://169.254.169.254", Client: &http.Client{Transport: unanswered}, Budget: budget}.
		Read(t.Context(), agentauth.MetadataHome)
	if err == nil || errors.Is(err, ErrNotSent) || !strings.Contains(err.Error(), "never answered") {
		t.Errorf("an unreachable service = %v, want could-not-ask", err)
	}

	if asked.Load() < 2 {
		t.Errorf("an unanswered read was asked %d times", asked.Load())
	}

	if took := time.Since(started); took < budget {
		t.Errorf("it gave up after %s, within its %s budget", took, budget)
	}
}

// roundTrip is a transport that answers as f does, so no address is ever dialled.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func bedrock(expires time.Time) agentauth.ModelCredential {
	return agentauth.ModelCredential{Kind: agentauth.KindBedrock, Bedrock: agentauth.BedrockCredential{
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: theSecret, SessionToken: "TOK"},
		Region:      "us-west-2",
		Expiration:  expires,
	}}
}

// EACH FORMAT IS WHAT ITS HELPER READS, AND A KIND THAT HAS NO SUCH FORM IS REFUSED.
func TestACredentialIsPrintedAsItsHelperReadsIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)

	var out bytes.Buffer
	if err := Print(&out, agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: theSecret}, FormatAPIKey, now); err != nil ||
		out.String() != theSecret+"\n" {
		t.Errorf("api-key printed %q, %v", out.String(), err)
	}

	out.Reset()

	if err := Print(&out, bedrock(expires), FormatAWSJSON, now); err != nil {
		t.Fatal(err)
	}

	// EVERY FIELD, BY THE NAMES THE AWS SDKs READ.
	want := map[string]any{"AccessKeyId": "ASIAEXAMPLEEXAMPLE12", "SecretAccessKey": theSecret, "SessionToken": "TOK",
		"Expiration": "2026-11-30T04:00:00Z"}

	var sts map[string]map[string]any
	if err := json.Unmarshal(out.Bytes(), &sts); err != nil || len(sts) != 1 || !maps.Equal(sts["Credentials"], want) {
		t.Errorf("aws-json printed %s, %v", out.String(), err)
	}

	out.Reset()

	if err := Print(&out, bedrock(expires), FormatCredentialProcess, now); err != nil {
		t.Fatal(err)
	}

	want["Version"] = float64(1)

	var proc map[string]any
	if err := json.Unmarshal(out.Bytes(), &proc); err != nil || !maps.Equal(proc, want) {
		t.Errorf("credential-process printed %s, %v", out.String(), err)
	}

	for name, tc := range map[string]struct {
		call func() error
		want string
	}{
		"an api key as aws": {func() error {
			return Print(&out, agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: theSecret}, FormatAWSJSON, now)
		}, "which is not an AWS one"},
		"bedrock as an api key": {func() error { return Print(&out, bedrock(expires), FormatAPIKey, now) }, "has no API key"},
		"an unknown format":     {func() error { return Print(&out, bedrock(expires), "yaml", now) }, "is printed as"},
		// OF THE RIGHT KIND, so only Validate refuses it.
		"an invalid credential": {func() error {
			return Print(&out, agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: "a b"}, FormatAPIKey, now)
		}, "printable ASCII"},
	} {
		out.Reset()

		err := tc.call()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to say %q (printed %q)", name, err, tc.want, out.String())
		} else if strings.Contains(err.Error(), theSecret) {
			t.Errorf("%s: the refusal quotes the secret: %v", name, err)
		}
	}
}

// AN EXPIRED CREDENTIAL IS NOT PRINTED: its agent's next call would fail with an
// error that names nothing billet did.
func TestAnExpiredCredentialIsNotPrinted(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)

	var out bytes.Buffer
	if err := Print(&out, bedrock(now), FormatAWSJSON, now); !errors.Is(err, ErrExpired) || out.Len() != 0 {
		t.Errorf("a credential expiring now printed %q, %v", out.String(), err)
	}
}
