package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// ONE APP, TWO REPOSITORIES OF ONE OWNER, MEASURED (#978).
//
// billet serves a further repository of an owner with the App it already holds
// there (`app:` on a targets entry), and narrows every installation token it
// mints for a repository target to that one repository. What GitHub answers to
// a narrowed token for the repository beside it, to an installation read for a
// repository the installation does not select, and to a mint naming a repository
// outside it, is GitHub's behaviour, and nothing documents the answers billet
// relies on.
//
// SO THIS RECORDS RATHER THAN ASSERTS what GitHub answers, as
// TestLiveRepositoryScope does. What it asserts is the mechanics: both targets
// are built through internal/app from one config whose second repository names
// the first's App, each verifies, each provisions its own scale set, opens and
// closes a message session and proves its repository private, and everything it
// made is deleted before it ends.
//
// It needs a real App installed on two private repositories of one owner, and is
// skipped without one; an outside repository is optional and must be one of the
// owner's that the installation does NOT select:
//
//	BILLET_LIVE_REPOSITORY=you/first \
//	BILLET_LIVE_SECOND_REPOSITORY=you/second \
//	BILLET_LIVE_OUTSIDE_REPOSITORY=you/third \
//	BILLET_LIVE_APP_ID=123456 \
//	BILLET_LIVE_INSTALLATION_ID=7891011 \
//	BILLET_LIVE_APP_KEY=/path/to/private-key.pem \
//	BILLET_LIVE_SCALE_SET=billet-shared-probe \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-shared-probe \
//	go test ./internal/integration/ -run TestLiveOneAppServesTwoRepositories -v -count=1
func TestLiveOneAppServesTwoRepositories(t *testing.T) {
	second := os.Getenv("BILLET_LIVE_SECOND_REPOSITORY")
	if second == "" {
		t.Skip("BILLET_LIVE_SECOND_REPOSITORY is unset; this test needs a real App installed on two " +
			"repositories of one owner and is opt-in")
	}

	first := liveRequired(t, "BILLET_LIVE_REPOSITORY")
	keyPath := liveRequired(t, "BILLET_LIVE_APP_KEY")
	prefix := liveRequired(t, "BILLET_LIVE_SCALE_SET")
	outside := os.Getenv("BILLET_LIVE_OUTSIDE_REPOSITORY")

	appID, err := strconv.ParseInt(liveRequired(t, "BILLET_LIVE_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(liveRequired(t, "BILLET_LIVE_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_INSTALLATION_ID: %v", err)
	}

	report := &sharedAppReport{First: first, Second: second, Outside: outside, StartedAt: time.Now().UTC()}
	t.Cleanup(func() { report.write(t) })

	cfg := &config.Config{
		Server: &config.ServerConfig{},
		GitHub: &config.GitHubConfig{
			Repository: first, AppID: appID, InstallationID: installationID, PrivateKeyPath: keyPath,
		},
		Targets: []config.GitHubConfig{{Name: "second", Repository: second, App: config.DefaultTargetName}},
	}

	targets := cfg.GitHubTargets()
	if len(targets) != 2 || targets[1].AppHolder != config.DefaultTargetName ||
		targets[1].InstallationID != installationID {
		t.Fatalf("the second repository did not resolve to the first's App: %+v", targets)
	}

	key, err := app.ResolveAppKey(t.Context(), cfg, targets[0])
	if err != nil {
		t.Fatalf("read the App key: %v", err)
	}

	// EACH REPOSITORY IS VERIFIED ON ITS OWN, as `billet check` verifies it: the App
	// is installed on it, as the one installation, with the repository set.
	for _, target := range targets {
		inst, err := github.VerifyAppAt(probeCtx(t), nil, "", target.AppID, key, app.GitHubTargetOf(target),
			target.InstallationID, app.InstallationActionsAccessOf(cfg, target.Name))
		if err != nil {
			t.Fatalf("verify the App on %s: %v", target.Repository, err)
		}

		report.Verified = append(report.Verified, fmt.Sprintf("%s: installation %d, account %s %q, "+
			"permissions %v", target.Repository, inst.ID, inst.Account.Type, inst.Account.Login, inst.Permissions))
	}

	// WHAT A TOKEN NARROWED TO THE FIRST REPOSITORY REACHES. The first read is the
	// control; the second is the measurement.
	firstTarget := app.GitHubTargetOf(targets[0])

	narrowed, err := github.NewAppKeyTokens("", appID, installationID, key,
		github.RepositoryScope(firstTarget)).InstallationToken(probeCtx(t))
	if err != nil {
		t.Fatalf("mint a token narrowed to %s: %v", first, err)
	}

	report.NarrowedPermissions = narrowed.Permissions()
	report.NarrowedReadsOwn = liveRead(t, narrowed, "/repos/"+first)
	report.NarrowedReadsOther = liveRead(t, narrowed, "/repos/"+second)

	// THE CONTROL MUST READ, or the other read's answer says nothing about the
	// narrowing.
	if !strings.HasPrefix(report.NarrowedReadsOwn, "200") {
		t.Errorf("a token narrowed to %s could not read it (%s), so the read of %s measures nothing",
			first, report.NarrowedReadsOwn, second)
	}

	// A MINT NAMING THE REPOSITORY IN ANOTHER CASE: GitHub's names compare without
	// case, and billet passes the name as the config writes it.
	upper := github.RepositoryTarget(firstTarget.Owner, strings.ToUpper(firstTarget.Repository))
	if _, err := github.NewAppKeyTokens("", appID, installationID, key,
		github.RepositoryScope(upper)).InstallationToken(probeCtx(t)); err != nil {
		report.MintOtherCase = "error: " + err.Error()
	} else {
		report.MintOtherCase = "minted"
	}

	if outside != "" {
		owner, name, ok := config.SplitRepository(outside)
		if !ok {
			t.Fatalf("BILLET_LIVE_OUTSIDE_REPOSITORY %q is not owner/name", outside)
		}

		outsideTarget := github.RepositoryTarget(owner, name)

		switch inst, err := github.GetInstallationAt(probeCtx(t), nil, "", appID, key, outsideTarget); {
		case errors.Is(err, github.ErrNotInstalled):
			report.OutsideInstallation = "ErrNotInstalled (404)"
		case err != nil:
			report.OutsideInstallation = "error: " + err.Error()
		default:
			report.OutsideInstallation = fmt.Sprintf("installation %d", inst.ID)
		}

		if _, err := github.NewAppKeyTokens("", appID, installationID, key,
			github.RepositoryScope(outsideTarget)).InstallationToken(probeCtx(t)); err != nil {
			report.MintOutside = "error: " + err.Error()
		} else {
			report.MintOutside = "minted"
		}
	}

	t.Logf("RECORDED: narrowed to %s, it read %s with %s and %s with %s; another case: %s; outside: %s, %s",
		first, first, report.NarrowedReadsOwn, second, report.NarrowedReadsOther, report.MintOtherCase,
		report.OutsideInstallation, report.MintOutside)

	// AND EACH REPOSITORY IS SERVED THROUGH ITS OWN SCALE SET, by the clients the
	// control plane builds.
	clients, err := app.NewScaleSetClients(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewScaleSetClients: %v", err)
	}

	for _, target := range clients {
		name := prefix + "-" + target.Config.Name

		set, err := target.Client.EnsureScaleSet(probeCtx(t), name, "", []string{name})
		if err != nil {
			t.Fatalf("%s: EnsureScaleSet: %v", target.Config.Repository, err)
		}

		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 60*time.Second)
			defer cancel()

			if _, err := target.Client.DeleteScaleSet(ctx, name, "", []string{name}, false); err != nil {
				t.Errorf("delete the probe scale set %d: %v (it is still on %s)", set.ID, err,
					target.Config.Repository)
			}
		})

		served := fmt.Sprintf("%s: scale set %q id %d", target.Config.Repository, name, set.ID)

		// BOTH REPOSITORIES ARE PRIVATE, or the measurement above is of something
		// else: a public repository's metadata answers any token. A repository made
		// public is refused here by name, which is that half of the issue's proof.
		if err := target.Client.ValidatePrivatePool(probeCtx(t), "", set.ID); err != nil {
			served += "; private pool REFUSED: " + err.Error()
			t.Errorf("%s was not proved private: %v", target.Config.Repository, err)
		} else {
			served += "; private pool proved"
		}

		session, err := target.Client.Session(probeCtx(t), set.ID, prefix)
		if err != nil {
			t.Fatalf("%s: open a session: %v", target.Config.Repository, err)
		}

		closeCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		err = session.Close(closeCtx)
		cancel()

		if err != nil {
			t.Errorf("%s: close the probe session: %v", target.Config.Repository, err)
		}

		report.Served = append(report.Served, served+"; session opened and closed")
	}
}

// liveRead is the status GitHub answers a token's GET of path, and the message
// of an answer that is not 200. Only the status line and GitHub's own message
// are kept; the token is never.
func liveRead(t *testing.T, token github.Token, path string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(probeCtx(t), http.MethodGet, "https://api.github.com"+path, http.NoBody)
	if err != nil {
		t.Fatalf("build %s: %v", path, err)
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token.Bearer())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return resp.Status
	}

	var answer struct {
		Message string `json:"message"`
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return resp.Status + ": the answer broke off: " + err.Error()
	}

	if err := json.Unmarshal(body, &answer); err != nil {
		return resp.Status + ": an answer that is not GitHub's error shape"
	}

	return resp.Status + ": " + answer.Message
}

// sharedAppReport is what one run measured, as a record rather than a verdict.
type sharedAppReport struct {
	First     string    `json:"first"`
	Second    string    `json:"second"`
	Outside   string    `json:"outside,omitempty"`
	StartedAt time.Time `json:"started_at"`

	Verified []string `json:"verified"`

	NarrowedPermissions map[string]string `json:"narrowed_permissions,omitempty"`
	NarrowedReadsOwn    string            `json:"narrowed_reads_own"`
	NarrowedReadsOther  string            `json:"narrowed_reads_other"`
	MintOtherCase       string            `json:"mint_other_case"`
	OutsideInstallation string            `json:"outside_installation,omitempty"`
	MintOutside         string            `json:"mint_outside,omitempty"`

	Served []string `json:"served"`
}

func (r *sharedAppReport) write(t *testing.T) {
	t.Helper()

	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Errorf("render the report: %v", err)

		return
	}

	t.Logf("REPORT:\n%s", b)

	dir := os.Getenv("BILLET_LIVE_REPORT_DIR")
	if dir == "" {
		return
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Errorf("create the report directory: %v", err)

		return
	}

	path := filepath.Join(dir, "shared-app-"+r.StartedAt.Format("20060102T150405Z")+".json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Errorf("write the report: %v", err)

		return
	}

	t.Logf("report written to %s", path)
}
