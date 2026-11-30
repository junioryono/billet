package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// WHAT A WORKSPACE'S REPOSITORY TOKEN REACHES, AND WHO IS REFUSED ONE, MEASURED
// (#512's done-when).
//
// A token minted for one workspace must not push to any other repository, and a
// user without write access must be refused. Both are GitHub's to enforce once
// billet asks correctly, so they are proved against GitHub: a fake answers what
// billet's author expects, which is the thing being measured.
//
// It asserts the two claims, each against a positive control on the token's own
// repository, and records everything else GitHub answered in a JSON report. It
// needs a target's workspaces App (`billet github-app create --workspaces`),
// installed on two repositories of one owner, a login with write access to the
// first and one with only read access to it, and `git`:
//
//	BILLET_LIVE_WORKSPACES_APP_ID=123 \
//	BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/workspaces-app-private-key.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a \
//	BILLET_LIVE_WORKSPACES_OTHER_REPO=owner/b \
//	BILLET_LIVE_WORKSPACES_WRITER=login-with-write \
//	BILLET_LIVE_WORKSPACES_READER=login-with-read \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-workspaces-app \
//	go test ./internal/integration/ -run TestLiveWorkspacesApp -v -count=1
//
// RUN IT ON A MACHINE OF YOUR OWN: for the minutes it runs, the token is served on a
// loopback port to whoever presents the session value the helper is given. It
// pushes a branch named billet-live-<time> holding one commit to the first
// repository, and deletes it and revokes the token before it ends, on a context of
// its own, whether or not it passed.
func TestLiveWorkspacesApp(t *testing.T) {
	repo := os.Getenv("BILLET_LIVE_WORKSPACES_REPO")
	if repo == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO is unset; this test needs a real workspaces App and is opt-in")
	}

	required := func(name string) string {
		t.Helper()

		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required once BILLET_LIVE_WORKSPACES_REPO is set", name)
		}

		return v
	}

	other := required("BILLET_LIVE_WORKSPACES_OTHER_REPO")
	writer := required("BILLET_LIVE_WORKSPACES_WRITER")
	reader := required("BILLET_LIVE_WORKSPACES_READER")

	appID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	key, err := github.ReadPrivateKeyFile(required("BILLET_LIVE_WORKSPACES_KEY"))
	if err != nil {
		t.Fatalf("read the workspaces App key: %v", err)
	}

	owner, _, ok := config.SplitRepository(repo)
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	if o, _, ok := config.SplitRepository(other); !ok || !strings.EqualFold(o, owner) || strings.EqualFold(other, repo) {
		t.Fatalf("BILLET_LIVE_WORKSPACES_OTHER_REPO %q is not another repository of %s", other, owner)
	}

	report := workspacesAppReport{StartedAt: time.Now().UTC(), Repository: repo, Other: other}
	defer report.write(t)

	ctx := t.Context()
	w := github.NewWorkspaceTokensAt("", github.OrganizationTarget(owner), appID, installationID, key)

	// BOTH REPOSITORIES ARE THE INSTALLATION'S, so a refusal on the other is about
	// the token, not about an App that cannot see it.
	ownRef, err := w.ResolveRepository(ctx, repo)
	if err != nil {
		t.Fatalf("the installation does not reach %s: %v", repo, err)
	}

	otherRef, err := w.ResolveRepository(ctx, other)
	if err != nil {
		t.Fatalf("the installation does not reach %s, so a refusal there would prove nothing: %v", other, err)
	}

	report.RepositoryID, report.OtherID = ownRef.ID, otherRef.ID

	// WHO MAY WRITE: the writer is proved, and the reader and a stranger refused.
	prove := func(login string) (github.WorkspaceRequest, error) {
		req, err := w.ResolveWorkspaceRequest(ctx, repo, login)
		if err != nil {
			return github.WorkspaceRequest{}, err
		}

		_, err = w.ProveWriteAccess(ctx, req)

		return req, err
	}

	writerReq, err := prove(writer)
	report.Writer = verdict(err)

	if err != nil {
		t.Fatalf("the writer %s was not proved: %v", writer, err)
	}

	_, err = prove(reader)
	report.Reader = verdict(err)

	if !errors.Is(err, github.ErrNoWriteAccess) {
		t.Errorf("a user with read access was not refused for no write access: %v", err)
	}

	_, err = prove("octocat")
	report.Stranger = verdict(err)

	if !errors.Is(err, github.ErrNoWriteAccess) {
		t.Errorf("a user with no access was not refused for no write access: %v", err)
	}

	tok, err := w.Mint(ctx, writerReq)
	if err != nil {
		t.Fatalf("Mint for %s: %v", repo, err)
	}

	report.MintedFor, report.Expires = tok.Repository, tok.ExpiresAt().UTC()
	branch := "billet-live-" + time.Now().UTC().Format("20060102t150405")

	// ON A CONTEXT THAT OUTLIVES THE TEST'S, which is cancelled before cleanups run:
	// every branch this may have made is deleted, and the token revoked, either way.
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		for _, r := range []string{repo, other} {
			if status := apiStatus(cleanup, tok, http.MethodDelete, "/repos/"+r+"/git/refs/heads/"+branch, nil); status != 0 &&
				status != http.StatusNoContent && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
				t.Errorf("deleting %s's branch %s answered %d", r, branch, status)
			}
		}

		if err := w.Revoke(cleanup, tok); err != nil {
			t.Errorf("Revoke: %v", err)
		}
	})

	// THE TOKEN THROUGH THE GUEST'S OWN HELPER, as a workspace's git would use it.
	helper := guestHelper(t, tok)
	work := commitToPush(t)

	report.PushOwn = gitPush(t, work, helper, repo, branch)
	if report.PushOwn != "pushed" {
		t.Fatalf("the positive control failed: the token could not push to its own repository %s: %s", repo,
			report.PushOwn)
	}

	report.PushOther = gitPush(t, work, helper, other, branch)

	switch report.PushOther {
	case "pushed":
		t.Errorf("A TOKEN MINTED FOR %s PUSHED TO %s", repo, other)
	case "refused for authorization":
	default:
		t.Errorf("the push to %s failed for a reason that proves nothing: %s", other, report.PushOther)
	}

	// AND THROUGH THE API: a file written to the pushed branch of its own repository,
	// the control, and the same write to the other's default branch.
	file := func(r, onBranch string) int {
		body := map[string]any{"message": "billet live test",
			"content": base64.StdEncoding.EncodeToString([]byte("billet live test\n"))}
		if onBranch != "" {
			body["branch"] = onBranch
		}

		return apiStatus(ctx, tok, http.MethodPut, "/repos/"+r+"/contents/billet-live-"+branch+".txt", body)
	}

	report.OwnWrite = file(repo, branch)
	if report.OwnWrite != http.StatusCreated {
		t.Fatalf("the positive control failed: writing to %s's branch answered %d", repo, report.OwnWrite)
	}

	report.OtherRead = apiStatus(ctx, tok, http.MethodGet, "/repos/"+other, nil)
	report.OtherWrite = file(other, "")

	switch {
	case report.OtherWrite >= 200 && report.OtherWrite < 300:
		t.Errorf("A TOKEN MINTED FOR %s WROTE A FILE TO %s (%d)", repo, other, report.OtherWrite)
	case report.OtherWrite != http.StatusForbidden && report.OtherWrite != http.StatusNotFound:
		t.Errorf("the write to %s answered %d, which is no authorization refusal", other, report.OtherWrite)
	}

	report.DeleteBranch = apiStatus(ctx, tok, http.MethodDelete, "/repos/"+repo+"/git/refs/heads/"+branch, nil)
	if report.DeleteBranch != http.StatusNoContent {
		t.Errorf("deleting the pushed branch answered %d", report.DeleteBranch)
	}

	if err := w.Revoke(ctx, tok); err != nil {
		t.Errorf("Revoke: %v", err)
	}

	report.AfterRevoke = apiStatus(ctx, tok, http.MethodGet, "/repos/"+repo, nil)
	if report.AfterRevoke != http.StatusUnauthorized {
		t.Errorf("a revoked token answered %d, want 401", report.AfterRevoke)
	}
}

type workspacesAppReport struct {
	StartedAt    time.Time `json:"started_at"`
	Repository   string    `json:"repository"`
	RepositoryID int64     `json:"repository_id"`
	Other        string    `json:"other"`
	OtherID      int64     `json:"other_id"`
	Writer       string    `json:"writer"`
	Reader       string    `json:"reader"`
	Stranger     string    `json:"stranger"`
	MintedFor    string    `json:"minted_for"`
	Expires      time.Time `json:"expires"`
	PushOwn      string    `json:"push_own"`
	PushOther    string    `json:"push_other"`
	OwnWrite     int       `json:"own_write_status"`
	OtherRead    int       `json:"other_read_status"`
	OtherWrite   int       `json:"other_write_status"`
	DeleteBranch int       `json:"delete_branch_status"`
	AfterRevoke  int       `json:"after_revoke_status"`
}

func (r *workspacesAppReport) write(t *testing.T) {
	t.Helper()

	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Errorf("render the report: %v", err)

		return
	}

	t.Logf("REPORT:\n%s", b)

	if dir := os.Getenv("BILLET_LIVE_REPORT_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Errorf("create the report directory: %v", err)

			return
		}

		path := filepath.Join(dir, "workspaces-app-"+r.StartedAt.Format("20060102T150405Z")+".json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Errorf("write the report: %v", err)
		}
	}
}

// verdict names an outcome by its class: billet's own error text, which quotes no
// token, for a refusal.
func verdict(err error) string {
	switch {
	case err == nil:
		return "proved"
	case errors.Is(err, github.ErrNoWriteAccess):
		return "refused: " + err.Error()
	case github.Undecided(err):
		return "could not tell: " + err.Error()
	default:
		return "error: " + err.Error()
	}
}

// guestHelper builds billet and serves the token as the guest's metadata does, to a
// caller presenting a session value only the helper is told, and answers the
// credential helper git is to be configured with.
func guestHelper(t *testing.T, tok github.RepositoryToken) string {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "billet")

	build := exec.Command("go", "build", "-o", bin, "github.com/junioryono/billet/cmd/billet")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build billet: %v\n%s", err, out)
	}

	doc, err := app.GuestRepositoryToken(tok).Document()
	if err != nil {
		t.Fatalf("the token's document: %v", err)
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}

	session := hex.EncodeToString(raw[:])

	mmds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" &&
			r.Header.Get("X-Metadata-Token-Ttl-Seconds") != "":
			_, _ = io.WriteString(w, session)
		case r.URL.Path == "/latest/meta-data/billet/repository-token" && r.Header.Get("X-Metadata-Token") == session:
			_, _ = io.WriteString(w, doc)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mmds.Close)

	return "!" + bin + " guest repository-token --metadata-url " + mmds.URL
}

// commitToPush is a repository holding one commit.
func commitToPush(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=billet live test", "-c", "user.email=billet@invalid", "commit", "-q", "--allow-empty",
			"-m", "billet live test"},
	} {
		if out, err := gitIn(dir, "", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	return dir
}

// gitPush pushes the commit to repository's branch through helper alone, and
// answers "pushed", "refused for authorization" when GitHub refused the
// credential, or "inconclusive" with the exit status for anything else. git's own
// text is not kept: it is not this test's to put in a report.
func gitPush(t *testing.T, dir, helper, repository, branch string) string {
	t.Helper()

	cmd := gitIn(dir, helper, "push", "https://github.com/"+repository+".git", "HEAD:refs/heads/"+branch)

	out, err := cmd.CombinedOutput()
	if err == nil {
		return "pushed"
	}

	text := strings.ToLower(string(out))

	for _, refusal := range []string{"403", "permission to", "denied to", "repository not found", "write access to repository not granted"} {
		if strings.Contains(text, refusal) {
			return "refused for authorization"
		}
	}

	return "inconclusive (" + err.Error() + ")"
}

// gitIn runs git in dir with no configuration but its own and an environment of
// its own: no system or global helper (a keychain) can answer in the token's place,
// and no trace setting of the caller's reaches it. The path is git's to ask by.
func gitIn(dir, helper string, args ...string) *exec.Cmd {
	full := []string{"-c", "credential.helper=", "-c", "credential.https://github.com.useHttpPath=true"}
	if helper != "" {
		full = append(full, "-c", "credential.helper="+helper)
	}

	cmd := exec.Command("git", append(full, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}

	return cmd
}

// apiStatus answers the status of one REST request with the token, or 0 when no
// answer came.
func apiStatus(ctx context.Context, tok github.RepositoryToken, method, path string, body any) int {
	var content io.Reader = http.NoBody

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0
		}

		content = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, content)
	if err != nil {
		return 0
	}

	req.Header.Set("Authorization", "Bearer "+tok.Bearer())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}
