package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const exactWorkspacesInstallation = `{"id": 42, "permissions": {"metadata": "read", "contents": "write",
	"pull_requests": "write"}, "account": {"login": "acme", "type": "Organization"}}`

func TestVerifyWorkspacesAppAcceptsAnExactInstallation(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusOK, exactWorkspacesInstallation)

	inst, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), OrganizationTarget("acme"), 42)
	if err != nil {
		t.Fatalf("an exact workspaces installation was refused: %v", err)
	}

	if inst.ID != 42 {
		t.Errorf("installation id = %d, want 42", inst.ID)
	}
}

// THE RUNNER SET IS NOT THE WORKSPACES SET, in either direction: an App created for
// runners and named as a workspaces App is refused, and so is one holding more.
func TestVerifyWorkspacesAppRefusesAnotherSet(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"the runner set": `{"id": 42, "permissions": {"metadata": "read", "organization_self_hosted_runners": "write"}}`,
		"more than a workspace needs": `{"id": 42, "permissions": {"metadata": "read", "contents": "write",
			"pull_requests": "write", "administration": "write"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv, _ := verifyFake(t, http.StatusOK, body)

			_, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
				OrganizationTarget("acme"), 42)
			if err == nil || errors.Is(err, ErrAppUnverifiable) ||
				!strings.Contains(err.Error(), "holds other permissions than a workspace needs") {
				t.Fatalf("a workspaces App with another set was not refused as a verdict: %v", err)
			}
		})
	}
}

// THE SAME CLASSIFICATION AS THE RUNNER APP'S: GitHub down is could-not-tell, and a
// wrong installation id or a suspension is a verdict.
func TestVerifyWorkspacesAppClassifiesAsTheRunnerAppDoes(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusBadGateway, `{"message": "upstream error"}`)
	if _, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); !errors.Is(err, ErrAppUnverifiable) {
		t.Errorf("a 502 was not could-not-tell: %v", err)
	}

	srv, _ = verifyFake(t, http.StatusOK, exactWorkspacesInstallation)
	if _, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 43); err == nil || errors.Is(err, ErrAppUnverifiable) ||
		!strings.Contains(err.Error(), "installation_id 43") {
		t.Errorf("another installation was not refused as a verdict: %v", err)
	}

	srv, _ = verifyFake(t, http.StatusOK, strings.Replace(exactWorkspacesInstallation, `"id": 42,`,
		`"id": 42, "suspended_at": "2026-11-30T00:00:00Z",`, 1))
	if _, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); err == nil || !strings.Contains(err.Error(), "SUSPENDED") {
		t.Errorf("a suspended installation was not refused: %v", err)
	}

	srv, _ = verifyFake(t, http.StatusNotFound, `{"message": "Not Found"}`)
	if _, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("an uninstalled App was not ErrNotInstalled: %v", err)
	}
}

// AN INSTALLATION ANSWER THAT ECHOES THE APP'S JWT IS NOT READ, so no field of it
// reaches the error or a diagnostic.
func TestAnInstallationAnswerEchoingTheJWTIsNotRead(t *testing.T) {
	t.Parallel()

	var sent string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		_, _ = fmt.Fprintf(w, `{"id": 42, "suspended_at": %q, "permissions": {"metadata": %q}}`, sent, sent)
	}))
	t.Cleanup(srv.Close)

	_, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), OrganizationTarget("acme"), 42)
	if err == nil || sent == "" || strings.Contains(err.Error(), sent) {
		t.Fatalf("an answer echoing the JWT: %v", err)
	}

	if !errors.Is(err, ErrAppUnverifiable) {
		t.Errorf("an answer that is not GitHub's was not could-not-tell: %v", err)
	}
}
