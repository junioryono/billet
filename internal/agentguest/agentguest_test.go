package agentguest

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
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

	started := time.Now()

	if _, err := m.Read(t.Context(), agentauth.MetadataHome); !errors.Is(err, ErrNotSent) {
		t.Errorf("an absent key = %v, want ErrNotSent", err)
	}

	if _, err := m.Read(t.Context(), "big"); err == nil {
		t.Error("an answer over the bound was accepted")
	}

	if gets.Load() != 2 || time.Since(started) > 5*time.Second {
		t.Errorf("answers were asked again: %d reads in %s", gets.Load(), time.Since(started))
	}
}

// NO ANSWER IS ASKED AGAIN WITHIN THE BUDGET, AND THEN SAYS IT NEVER CAME.
func TestNoAnswerIsAskedAgainUntilTheBudgetEnds(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	_, err = MMDS{Base: "http://" + addr, Budget: 1200 * time.Millisecond}.Read(t.Context(), agentauth.MetadataHome)
	if err == nil || errors.Is(err, ErrNotSent) || !strings.Contains(err.Error(), "never answered") {
		t.Errorf("an unreachable service = %v, want could-not-ask", err)
	}
}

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

	var sts struct {
		Credentials struct{ AccessKeyId, SecretAccessKey, SessionToken, Expiration string }
	}
	if err := json.Unmarshal(out.Bytes(), &sts); err != nil || sts.Credentials.SecretAccessKey != theSecret ||
		sts.Credentials.SessionToken != "TOK" || sts.Credentials.Expiration != "2026-11-30T04:00:00Z" {
		t.Errorf("aws-json printed %s, %v", out.String(), err)
	}

	out.Reset()

	if err := Print(&out, bedrock(expires), FormatCredentialProcess, now); err != nil {
		t.Fatal(err)
	}

	var proc map[string]any
	if err := json.Unmarshal(out.Bytes(), &proc); err != nil || proc["Version"] != float64(1) || proc["SecretAccessKey"] != theSecret {
		t.Errorf("credential-process printed %s, %v", out.String(), err)
	}

	for name, call := range map[string]func() error{
		"an api key as aws": func() error {
			return Print(&out, agentauth.ModelCredential{Kind: agentauth.KindAPIKey, APIKey: theSecret}, FormatAWSJSON, now)
		},
		"bedrock as an api key": func() error { return Print(&out, bedrock(expires), FormatAPIKey, now) },
		"an unknown format":     func() error { return Print(&out, bedrock(expires), "yaml", now) },
		"an invalid credential": func() error { return Print(&out, agentauth.ModelCredential{}, FormatAPIKey, now) },
	} {
		out.Reset()

		if err := call(); err == nil {
			t.Errorf("%s: printed %q", name, out.String())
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
