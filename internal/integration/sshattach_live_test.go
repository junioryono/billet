package integration_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/scaleset"
)

// WHAT AN SSH ATTACH READS FROM GITHUB.COM, read through billet's own client for the App,
// with the permissions billet's runner App holds (`actions: read`, `metadata: read`,
// `organization_self_hosted_runners: write`), so a read that needs more fails here (#744).
// Reads only: it creates no scale set and starts nothing.
//
// BILLET_LIVE_SSH_REPOSITORY names a repository the App is installed on,
// BILLET_LIVE_SSH_RUN a run of it whose first attempt a person triggered, and
// BILLET_LIVE_SSH_JOB one of that run's jobs. The report under BILLET_LIVE_REPORT_DIR
// records what GitHub answered.
//
//	BILLET_LIVE_ORG=org BILLET_LIVE_APP_ID=1 BILLET_LIVE_INSTALLATION_ID=2 \
//	BILLET_LIVE_APP_KEY=/path/key.pem BILLET_LIVE_SSH_REPOSITORY=org/jobs \
//	BILLET_LIVE_SSH_RUN=123 BILLET_LIVE_SSH_JOB=456 BILLET_LIVE_REPORT_DIR=/tmp/ssh \
//	go test ./internal/integration/ -run TestLiveSSHAttachReads -v -count=1
func TestLiveSSHAttachReads(t *testing.T) {
	if os.Getenv("BILLET_LIVE_SSH_RUN") == "" {
		t.Skip("BILLET_LIVE_SSH_RUN is unset; this read is opt-in")
	}

	client := liveAppClient(t)

	owner, repository, ok := config.SplitRepository(required(t, "BILLET_LIVE_SSH_REPOSITORY"))
	if !ok {
		t.Fatal("BILLET_LIVE_SSH_REPOSITORY is not owner/name")
	}

	runID, err := strconv.ParseInt(required(t, "BILLET_LIVE_SSH_RUN"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_SSH_RUN: %v", err)
	}

	jobID, err := strconv.ParseInt(required(t, "BILLET_LIVE_SSH_JOB"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_SSH_JOB: %v", err)
	}

	report := map[string]any{"measured": time.Now().UTC().Format(time.RFC3339)}

	// THE JOB'S OWN RECORD, with actions: read: its run, its attempt and its runner.
	job, err := client.WorkflowJob(probeCtx(t), owner, repository, jobID)
	if err != nil {
		t.Fatalf("the App could not read job %d: %v", jobID, err)
	}

	report["job"] = map[string]any{"run_matches": job.RunID == runID, "run_attempt": job.RunAttempt,
		"runner_named": job.RunnerName != ""}

	if job.RunID != runID || job.RunAttempt != 1 {
		t.Errorf("job %d reads as attempt %d of run %d, want attempt 1 of run %d", jobID, job.RunAttempt, job.RunID,
			runID)
	}

	attempt, err := client.RunAttempt(probeCtx(t), owner, repository, runID, 1)
	if err != nil {
		t.Fatalf("the App could not read attempt 1 of run %d: %v", runID, err)
	}

	report["attempt"] = map[string]any{"event": attempt.Event, "repository": attempt.Repository,
		"head_repository": attempt.HeadRepository, "triggering_actor_type": attempt.TriggeringActor.Type}

	if attempt.TriggeringActor.Type != "User" || attempt.TriggeringActor.ID <= 0 {
		t.Errorf("attempt 1's triggering actor is %+v, want a person with an id", attempt.TriggeringActor)
	}

	// AN ATTEMPT THAT DOES NOT EXIST IS AN ERROR, never another attempt's record.
	_, err = client.RunAttempt(probeCtx(t), owner, repository, runID, 99)
	report["absent_attempt_refused"] = err != nil

	if err == nil {
		t.Error("attempt 99 of the run was read as a record")
	}

	// THE PERMISSION READ WITH metadata: read ALONE, for the triggering user and for an
	// account with no access to the repository.
	permission, err := client.RepositoryPermission(probeCtx(t), owner, repository, attempt.TriggeringActor.Login)
	if err != nil {
		t.Fatalf("the App could not read the triggering user's permission: %v", err)
	}

	report["triggering_user_permission"] = permission

	outsider, err := client.RepositoryPermission(probeCtx(t), owner, repository, "octocat")
	report["outsider_permission"], report["outsider_error"] = outsider, errString(err)

	if err != nil || outsider != github.PermissionNone {
		t.Errorf("an account with no access read as %q, %v; want none", outsider, err)
	}

	keys, err := github.NewUserKeys("").Keys(probeCtx(t), attempt.TriggeringActor.Login)
	if err != nil {
		t.Fatalf("read the triggering user's keys: %v", err)
	}

	report["triggering_user_keys"] = len(keys)

	_, err = github.NewUserKeys("").Keys(probeCtx(t), "no-such-user-billet-probe-zz9")
	report["unknown_account_is_no_such_user"] = errors.Is(err, github.ErrNoSuchUser)

	if !errors.Is(err, github.ErrNoSuchUser) {
		t.Errorf("an unknown account's keys: %v", err)
	}

	t.Logf("%+v", report)

	if dir := os.Getenv("BILLET_LIVE_REPORT_DIR"); dir != "" {
		body, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, "ssh-attach-reads.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// liveAppClient is the App's client for the live organization, built as liveScaleSet
// builds it but creating no scale set.
func liveAppClient(t *testing.T) *scaleset.Client {
	t.Helper()

	org := os.Getenv("BILLET_LIVE_ORG")
	if org == "" {
		t.Skip("BILLET_LIVE_ORG is unset; this test needs a real GitHub organization and is opt-in")
	}

	appID, err := strconv.ParseInt(required(t, "BILLET_LIVE_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(required(t, "BILLET_LIVE_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_INSTALLATION_ID: %v", err)
	}

	key, err := os.ReadFile(required(t, "BILLET_LIVE_APP_KEY"))
	if err != nil {
		t.Fatalf("read the App private key: %v", err)
	}

	client, err := scaleset.New(scaleset.Config{
		Target: github.OrganizationTarget(org), ClientID: strconv.FormatInt(appID, 10),
		InstallationID: installationID, PrivateKey: string(key), AppID: appID,
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("build the App's client: %v", err)
	}

	return client
}
