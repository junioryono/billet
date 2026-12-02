package awssts

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	assumedSecret = "ASSUMED-SECRET-DO-NOT-LEAK"
	assumedToken  = "ASSUMED-TOKEN-DO-NOT-LEAK"
)

// stsServer answers AssumeRole with status and body, recording the form it was sent.
func stsServer(t *testing.T, status int, body string) (*httptest.Server, *url.Values) {
	t.Helper()

	var got url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the request: %v", err)
		}

		got, err = url.ParseQuery(string(raw))
		if err != nil {
			t.Errorf("the request is not a form: %v", err)
		}

		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			t.Errorf("the request is not signed: %q", r.Header.Get("Authorization"))
		}

		w.WriteHeader(status)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, &got
}

func client(srv *httptest.Server) *Client {
	return New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: "caller-secret"}), srv.Client())
}

const assumeOK = `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAEXAMPLEEXAMPLE12</AccessKeyId>
      <SecretAccessKey>` + assumedSecret + `</SecretAccessKey>
      <SessionToken>` + assumedToken + `</SessionToken>
      <Expiration>2026-11-30T04:00:00Z</Expiration>
    </Credentials>
    <AssumedRoleUser><Arn>arn:aws:sts::123456789012:assumed-role/r/billet-42-7</Arn></AssumedRoleUser>
  </AssumeRoleResult>
</AssumeRoleResponse>`

// ASSUMEROLE SENDS WHAT IT WAS GIVEN AND RETURNS WHAT STS GAVE.
func TestAssumeRoleSendsTheExternalIDAndReturnsTheCredential(t *testing.T) {
	t.Parallel()

	srv, form := stsServer(t, http.StatusOK, assumeOK)

	creds, expires, err := client(srv).AssumeRole(t.Context(), "arn:aws:iam::123456789012:role/r", "billet-42-7",
		"billet-x-42-7", time.Hour)
	if err != nil {
		t.Fatalf("AssumeRole: %v", err)
	}

	for key, want := range map[string]string{
		"Action": "AssumeRole", "RoleArn": "arn:aws:iam::123456789012:role/r", "RoleSessionName": "billet-42-7",
		"ExternalId": "billet-x-42-7", "DurationSeconds": "3600", "Version": version,
	} {
		if got := form.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	if creds.SecretAccessKey != assumedSecret || creds.SessionToken != assumedToken ||
		creds.AccessKeyID != "ASIAEXAMPLEEXAMPLE12" {
		t.Errorf("the credential is not STS's: %s", creds)
	}

	if !expires.Equal(time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)) {
		t.Errorf("expires %s", expires)
	}
}

// A REFUSAL QUOTES STS; A 200 THAT CANNOT BE READ QUOTES NOTHING, because its body
// may carry the secret.
func TestAssumeRoleNeverQuotesASuccessfulBody(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"not xml":      "Secret " + assumedSecret,
		"no expiry":    strings.Replace(assumeOK, "<Expiration>2026-11-30T04:00:00Z</Expiration>", "", 1),
		"no token":     strings.Replace(assumeOK, "<SessionToken>"+assumedToken+"</SessionToken>", "", 1),
		"no key id":    strings.Replace(assumeOK, "<AccessKeyId>ASIAEXAMPLEEXAMPLE12</AccessKeyId>", "", 1),
		"no secret":    strings.Replace(assumeOK, "<SecretAccessKey>"+assumedSecret+"</SecretAccessKey>", "", 1),
		"a bad expiry": strings.Replace(assumeOK, "2026-11-30T04:00:00Z", "tomorrow", 1),
	} {
		srv, _ := stsServer(t, http.StatusOK, body)

		_, _, err := client(srv).AssumeRole(t.Context(), "arn:aws:iam::123456789012:role/r", "s", "e", time.Hour)
		if err == nil {
			t.Errorf("%s: accepted", name)

			continue
		}

		if strings.Contains(err.Error(), assumedSecret) || strings.Contains(err.Error(), assumedToken) {
			t.Errorf("%s: the error quotes the body: %v", name, err)
		}
	}

	denied := `<ErrorResponse><Error><Code>AccessDenied</Code><Message>not authorized to perform sts:AssumeRole</Message></Error></ErrorResponse>`
	srv, _ := stsServer(t, http.StatusForbidden, denied)

	_, _, err := client(srv).AssumeRole(t.Context(), "arn:aws:iam::123456789012:role/r", "s", "e", time.Hour)
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("a refusal did not say why: %v", err)
	}
}

// THE CLIENT IS WHAT agentauth MINTS THROUGH, so its method set is checked where
// both are in view.
var _ agentauth.Assumer = (*Client)(nil)

// A CALLER WITH NO CREDENTIAL IS REFUSED BEFORE ANYTHING IS SENT.
func TestAssumeRoleWithoutACredentialSendsNothing(t *testing.T) {
	t.Parallel()

	sent := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent = true }))
	t.Cleanup(srv.Close)

	none := awscreds.SourceFunc(func(context.Context) (awssig.Credentials, error) {
		return awssig.Credentials{}, io.ErrUnexpectedEOF
	})

	if _, _, err := New("us-west-2", srv.URL, none, srv.Client()).AssumeRole(t.Context(), "r", "s", "e", time.Hour); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("AssumeRole with no credential = %v, want the source's own failure", err)
	}

	if sent {
		t.Error("a request was sent with no credential to sign it")
	}
}

// A SESSION POLICY IS SENT AS IT WAS GIVEN, with no external id; and AssumeRole sends
// none, so a Bedrock mint is never narrowed by a policy it was not given.
func TestAssumeRoleWithPolicySendsThePolicyAndNoExternalID(t *testing.T) {
	t.Parallel()

	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"elasticfilesystem:ClientMount","Resource":"*"}]}`

	srv, form := stsServer(t, http.StatusOK, assumeOK)

	if _, _, err := client(srv).AssumeRoleWithPolicy(t.Context(), "arn:aws:iam::123456789012:role/r",
		"billet-1-2-abc", policy, time.Hour); err != nil {
		t.Fatalf("AssumeRoleWithPolicy: %v", err)
	}

	if got := form.Get("Policy"); got != policy {
		t.Errorf("Policy = %q, want %q", got, policy)
	}

	if form.Has("ExternalId") {
		t.Errorf("an ExternalId was sent with a session policy: %q", form.Get("ExternalId"))
	}

	srv, form = stsServer(t, http.StatusOK, assumeOK)

	if _, _, err := client(srv).AssumeRole(t.Context(), "arn:aws:iam::123456789012:role/r", "s", "e",
		time.Hour); err != nil {
		t.Fatalf("AssumeRole: %v", err)
	}

	if form.Has("Policy") {
		t.Errorf("AssumeRole sent a Policy: %q", form.Get("Policy"))
	}
}

// AN EMPTY POLICY IS REFUSED BEFORE ANYTHING IS SENT: it would return the role's whole
// grant.
func TestAssumeRoleWithPolicyRefusesNoPolicy(t *testing.T) {
	t.Parallel()

	var asked atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Store(true)
		_, _ = io.WriteString(w, assumeOK) //nolint:errcheck // the client's answer is the assertion
	}))
	t.Cleanup(srv.Close)

	for _, policy := range []string{"", "  \n"} {
		if _, _, err := client(srv).AssumeRoleWithPolicy(t.Context(), "arn:aws:iam::123456789012:role/r", "s",
			policy, time.Hour); err == nil || !strings.Contains(err.Error(), "session policy is required") {
			t.Errorf("policy %q: %v", policy, err)
		}
	}

	if asked.Load() {
		t.Error("STS was asked for a credential with no session policy")
	}
}

// A REFUSAL QUOTES STS, rid of the caller's own credential an endpoint echoed.
func TestARefusalQuotesNoneOfTheCallersCredential(t *testing.T) {
	t.Parallel()

	const (
		secret = "caller-secret-DO-NOT-LEAK"
		token  = "caller-session-token-DO-NOT-LEAK"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>AccessDenied</Code><Message>"+ //nolint:errcheck // the client's answer is the assertion
			r.Header.Get("X-Amz-Security-Token")+" "+secret+"</Message></Error></ErrorResponse>")
	}))
	t.Cleanup(srv.Close)

	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: secret, SessionToken: token}), srv.Client())

	for name, call := range map[string]func() error{
		"AssumeRole": func() error {
			_, _, err := c.AssumeRoleWithPolicy(t.Context(), "arn:aws:iam::123456789012:role/r", "s", "{}", time.Hour)

			return err
		},
		"Whoami": func() error { _, err := c.Whoami(t.Context()); return err },
	} {
		err := call()
		if err == nil || !strings.Contains(err.Error(), "AccessDenied") || !strings.Contains(err.Error(), "[redacted]") {
			t.Errorf("%s = %v, want the refusal with the echo redacted", name, err)

			continue
		}

		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), token) {
			t.Errorf("%s quoted the caller's credential: %v", name, err)
		}
	}
}

// A REDIRECT IS NEVER FOLLOWED: it would replay the signed request to wherever it pointed.
func TestAnSTSRedirectIsNeverFollowed(t *testing.T) {
	t.Parallel()

	var followed atomic.Bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	t.Cleanup(elsewhere.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	if _, _, err := client(srv).AssumeRoleWithPolicy(t.Context(), "arn:aws:iam::123456789012:role/r", "s", "{}",
		time.Hour); err == nil {
		t.Fatal("a redirect was answered as a credential")
	}

	if followed.Load() {
		t.Error("the redirect was followed, replaying the signed request")
	}
}
