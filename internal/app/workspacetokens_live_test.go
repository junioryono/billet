package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// TestLiveWorkspaceTokenRenewal measures #1001's done-when against a real workspaces App:
// the controller, assembled with the real app.WorkspaceAccess, gives a workspace its
// first repository token with its launch, and its renewal loop delivers the next one
// before the first expires, which is measured past that expiry: the first token is
// refused once its hour is over, and the renewed one still writes. The node is the
// scripted wire, which records what each command carried; no VM runs.
//
// It runs for about 65 minutes of real time, so it is opt-in twice: the workspaces App's
// environment (TestLiveWorkspacesApp's, in internal/integration) and
// BILLET_LIVE_WORKSPACES_RENEWAL=1. Run it by name with a timeout past that:
//
//	BILLET_LIVE_WORKSPACES_RENEWAL=1 \
//	BILLET_LIVE_WORKSPACES_APP_ID=123 BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/workspaces-app-private-key.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a BILLET_LIVE_WORKSPACES_WRITER=login-with-write \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-workspace-renewal \
//	caffeinate -i go test -count=1 -timeout 90m -run '^TestLiveWorkspaceTokenRenewal$' ./internal/app
//
// It creates two branches on the repository, billet-renewal-<n>-first and -renewed,
// deletes both, and revokes every token it was given; the report records each step.
func TestLiveWorkspaceTokenRenewal(t *testing.T) {
	if os.Getenv("BILLET_LIVE_WORKSPACES_RENEWAL") != "1" {
		t.Skip("BILLET_LIVE_WORKSPACES_RENEWAL is not 1; this test runs for an hour against a real workspaces App " +
			"and is opt-in")
	}

	required := func(name string) string {
		t.Helper()

		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required for the live renewal", name)
		}

		return v
	}

	repo := required("BILLET_LIVE_WORKSPACES_REPO")
	writer := required("BILLET_LIVE_WORKSPACES_WRITER")
	keyPath := required("BILLET_LIVE_WORKSPACES_KEY")

	appID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	owner, _, ok := config.SplitRepository(repo)
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	// THE REPORT IS WRITTEN LAST, after the cleanup below has run and said what it did:
	// cleanups run in the reverse of the order they are registered.
	report := renewalReport{StartedAt: time.Now().UTC(), Repository: repo}
	t.Cleanup(func() { report.write(t) })

	cfg := &config.Config{
		Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
			Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		}},
		GitHub: &config.GitHubConfig{Org: owner, AppID: 1, InstallationID: 2, PrivateKeyPath: "/nonexistent",
			WorkspacesApp: &config.WorkspacesAppConfig{AppID: appID, InstallationID: installationID,
				PrivateKeyPath: keyPath}},
	}

	access := NewWorkspaceAccess(cfg)
	ctx := t.Context()

	repositoryID, err := access.ResolveRepository(ctx, repo)
	if err != nil {
		t.Fatalf("the workspaces App does not name %s: %v", repo, err)
	}

	// THE PRODUCTION PASS, every five seconds, where the harness passes hourly.
	ctl, a, wire := controllerOver(t, workspacectl.WithWriteAccess(access),
		workspacectl.WithInterval(5*time.Second, time.Hour))

	// EVERY TOKEN THE TEST IS GIVEN IS REVOKED, whatever happens, and every branch it
	// made goes: registered before anything is minted, and each outcome checked.
	var branches []string

	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		tokens := slices.Concat(wire.tokensSent(nodeapi.CommandWorkspaceLaunch),
			wire.tokensSent(nodeapi.CommandWorkspaceDeliver))

		for _, branch := range branches {
			deleted := false

			for _, tok := range slices.Backward(tokens) {
				status := githubCall(cleanup, tok, http.MethodDelete, "/repos/"+repo+"/git/refs/heads/"+branch, nil)

				// 204 deleted it. 422 is a ref the DELETE did not find, counted gone only once a
				// read of it answers 404: a create whose answer was lost before it made one.
				gone := status == http.StatusUnprocessableEntity &&
					githubCall(cleanup, tok, http.MethodGet, "/repos/"+repo+"/git/ref/heads/"+branch, nil) ==
						http.StatusNotFound

				if status == http.StatusNoContent || gone {
					report.Deleted = append(report.Deleted, branch)
					deleted = true

					break
				}
			}

			if !deleted {
				t.Errorf("branch %s of %s was left behind: no token could delete it", branch, repo)
			}
		}

		for _, tok := range tokens {
			status := githubCall(cleanup, tok, http.MethodDelete, "/installation/token", nil)
			report.Revocations = append(report.Revocations, status)

			// 204 revoked it, and 401 is a token GitHub no longer accepts (measured 2026-11-30).
			if status != http.StatusNoContent && status != http.StatusUnauthorized {
				t.Errorf("a token the test was given was not confirmed revoked: HTTP %d", status)
			}
		}
	})

	golden := publishedGoldenOf(t, ctl, a, repo, repositoryID)

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: writer, Organisation: owner, Repository: repo,
		Name: "renewal", GoldenID: golden.ID, By: "live"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s (%v), want running", got.State, err)
	}

	launched := wire.tokensSent(nodeapi.CommandWorkspaceLaunch)
	if len(launched) != 1 || launched[0] == "" {
		t.Fatalf("the launch carried %d tokens, want one", len(launched))
	}

	first := launched[0]
	report.FirstDeliveredAt = time.Now().UTC()

	// WHEN GITHUB STOPS ACCEPTING IT, as the delivery carried it from GitHub's answer:
	// the fact the measurement is about, never a guess from the clock.
	delivered := wire.deliveriesSent(nodeapi.CommandWorkspaceLaunch)
	if len(delivered) != 1 || delivered[0].ExpiresAt.IsZero() {
		t.Fatalf("the launch carried %d deliveries, want one with its expiry", len(delivered))
	}

	firstExpires := delivered[0].ExpiresAt
	report.FirstExpiresAt = firstExpires

	var head struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}

	if status := githubCallInto(ctx, first, http.MethodGet, "/repos/"+repo+"/git/ref/heads/main", nil,
		&head); status != http.StatusOK || head.Object.SHA == "" {
		t.Fatalf("the first token read main: HTTP %d", status)
	}

	main := head.Object.SHA
	// A NAMESPACE OF ITS OWN, so a run's cleanup can only ever delete a branch it named.
	stamp := strconv.FormatInt(time.Now().Unix(), 10) + "-" + rand.Text()[:8]

	// A BRANCH IS RESERVED FOR CLEANUP BEFORE IT IS ASKED FOR, so a create whose answer
	// was lost, and that made the ref, is still deleted.
	branch := func(tok, suffix string) int {
		name := "billet-renewal-" + stamp + "-" + suffix
		branches = append(branches, name)

		return githubCall(ctx, tok, http.MethodPost, "/repos/"+repo+"/git/refs",
			map[string]string{"ref": "refs/heads/" + name, "sha": main})
	}

	report.FirstWrite = branch(first, "first")
	if report.FirstWrite != http.StatusCreated {
		t.Fatalf("the first token could not write: HTTP %d", report.FirstWrite)
	}

	// THE LOOP RUNS ON THE REAL CLOCK, as a deployment's does.
	loop, stop := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		ctl.Run(loop)
	}()

	defer func() {
		stop()
		<-done
	}()

	var renewed string

	for deadline := time.Now().Add(50 * time.Minute); renewed == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no renewal was delivered within 50 minutes of the first token")
		}

		if delivered := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); len(delivered) > 0 {
			renewed = delivered[0]
			report.RenewedAt = time.Now().UTC()
		}

		time.Sleep(15 * time.Second)
	}

	if renewed == first {
		t.Fatal("the renewal delivered the token it was to replace")
	}

	report.RenewedBeforeExpiry = report.RenewedAt.Before(firstExpires)

	// THE FIRST TOKEN STILL WORKS ONCE ITS RENEWAL IS IN THE GUEST, and before its hour is
	// out: a renewal revokes nothing, so the 401 measured below is its expiry's.
	report.FirstAfterRenewal = githubCall(ctx, first, http.MethodGet, "/repos/"+repo, nil)
	if report.FirstAfterRenewal != http.StatusOK {
		t.Errorf("the first token, renewed and not yet expired, answered HTTP %d, want 200", report.FirstAfterRenewal)
	}

	// PAST THE FIRST TOKEN'S HOUR: it is refused, and the renewed one still writes.
	time.Sleep(time.Until(firstExpires.Add(2 * time.Minute)))

	report.FirstAfterExpiry = githubCall(ctx, first, http.MethodGet, "/repos/"+repo, nil)
	report.RenewedWrite = branch(renewed, "renewed")
	report.MeasuredAt = time.Now().UTC()

	if report.FirstAfterExpiry != http.StatusUnauthorized {
		t.Errorf("the first token, past its hour, answered HTTP %d, want 401", report.FirstAfterExpiry)
	}

	if report.RenewedWrite != http.StatusCreated {
		t.Errorf("the renewed token, past the first's hour, could not write: HTTP %d", report.RenewedWrite)
	}

	if !report.RenewedBeforeExpiry {
		t.Errorf("the renewal came at %s, after the first token expired at %s", report.RenewedAt, firstExpires)
	}
}

// renewalReport is what the live renewal measured, written to BILLET_LIVE_REPORT_DIR.
type renewalReport struct {
	StartedAt           time.Time `json:"started_at"`
	Repository          string    `json:"repository"`
	FirstDeliveredAt    time.Time `json:"first_delivered_at"`
	FirstExpiresAt      time.Time `json:"first_expires_at"`
	FirstWrite          int       `json:"first_write"`
	RenewedAt           time.Time `json:"renewed_at"`
	RenewedBeforeExpiry bool      `json:"renewed_before_expiry"`
	FirstAfterRenewal   int       `json:"first_after_renewal"`
	FirstAfterExpiry    int       `json:"first_after_expiry"`
	RenewedWrite        int       `json:"renewed_write"`
	MeasuredAt          time.Time `json:"measured_at"`
	Deleted             []string  `json:"deleted"`
	Revocations         []int     `json:"revocations"`
}

func (r *renewalReport) write(t *testing.T) {
	t.Helper()

	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Errorf("encode the report: %v", err)

		return
	}

	t.Logf("live renewal report:\n%s", out)

	if dir := os.Getenv("BILLET_LIVE_REPORT_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Errorf("make the report directory: %v", err)

			return
		}

		if err := os.WriteFile(filepath.Join(dir, "workspace-token-renewal.json"), out, 0o644); err != nil {
			t.Errorf("write the report: %v", err)
		}
	}
}

// githubCall makes one REST call authenticated by tok and answers its status, 0 for no
// answer. Nothing it sends or reads is logged.
func githubCall(ctx context.Context, tok, method, path string, body any) int {
	return githubCallInto(ctx, tok, method, path, body, nil)
}

func githubCallInto(ctx context.Context, tok, method, path string, body, into any) int {
	var reader *bytes.Reader

	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0
		}

		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, "https://api.github.com"+path, reader)
	if err != nil {
		return 0
	}

	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", "2022-11-28")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()

	if into != nil {
		if err := json.NewDecoder(res.Body).Decode(into); err != nil {
			return 0
		}
	}

	return res.StatusCode
}
