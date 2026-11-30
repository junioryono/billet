package integration_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
// It asserts the two claims and records everything else GitHub answered in a JSON
// report. It needs a target's workspaces App (`billet github-app create
// --workspaces`), installed on two repositories of one owner, a login with write
// access to the first and one with only read access to it, and `git`:
//
//	BILLET_LIVE_WORKSPACES_APP_ID=123 \
//	BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/app-private-key-workspaces.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a \
//	BILLET_LIVE_WORKSPACES_OTHER_REPO=owner/b \
//	BILLET_LIVE_WORKSPACES_WRITER=login-with-write \
//	BILLET_LIVE_WORKSPACES_READER=login-with-read \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-workspaces-app \
//	go test ./internal/integration/ -run TestLiveWorkspacesApp -v -count=1
//
// What it pushes is a branch named billet-live-<time> holding one commit, deleted
// with the token before the token is revoked.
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

	if o, _, ok := config.SplitRepository(other); !ok || !strings.EqualFold(o, owner) {
		t.Fatalf("BILLET_LIVE_WORKSPACES_OTHER_REPO %q is not another repository of %s", other, owner)
	}

	report := workspacesAppReport{StartedAt: time.Now().UTC(), Repository: repo, Other: other}
	defer report.write(t)

	ctx := t.Context()
	w := github.NewWorkspaceTokensAt("", github.OrganizationTarget(owner), appID, installationID, key)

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

	revoked := false

	t.Cleanup(func() {
		if !revoked {
			_ = w.Revoke(ctx, tok)
		}
	})

	// THE TOKEN THROUGH THE GUEST'S OWN HELPER, as a workspace's git would use it.
	helper := guestHelper(t, tok)
	work := commitToPush(t)
	branch := "billet-live-" + time.Now().UTC().Format("20060102t150405")

	report.PushOwn = gitPush(t, work, helper, repo, branch)
	if report.PushOwn != "pushed" {
		t.Errorf("the token could not push to its own repository %s: %s", repo, report.PushOwn)
	}

	report.PushOther = gitPush(t, work, helper, other, branch)
	if report.PushOther == "pushed" {
		t.Errorf("A TOKEN MINTED FOR %s PUSHED TO %s", repo, other)
	}

	// AND THROUGH THE API, a write and a read of the other repository.
	report.OtherRead = apiStatus(t, tok, http.MethodGet, "/repos/"+other, nil)
	report.OtherWrite = apiStatus(t, tok, http.MethodPut, "/repos/"+other+"/contents/billet-live-"+branch+".txt",
		map[string]any{"message": "billet live test", "branch": branch,
			"content": base64.StdEncoding.EncodeToString([]byte("must not land\n"))})

	if report.OtherWrite >= 200 && report.OtherWrite < 300 {
		t.Errorf("A TOKEN MINTED FOR %s WROTE A FILE TO %s (%d)", repo, other, report.OtherWrite)
	}

	if report.PushOwn == "pushed" {
		report.DeleteBranch = apiStatus(t, tok, http.MethodDelete, "/repos/"+repo+"/git/refs/heads/"+branch, nil)
	}

	if err := w.Revoke(ctx, tok); err != nil {
		t.Errorf("Revoke: %v", err)
	}

	revoked = true
	report.AfterRevoke = apiStatus(t, tok, http.MethodGet, "/repos/"+repo, nil)

	if report.AfterRevoke != http.StatusUnauthorized {
		t.Errorf("a revoked token answered %d, want 401", report.AfterRevoke)
	}
}

type workspacesAppReport struct {
	StartedAt    time.Time `json:"started_at"`
	Repository   string    `json:"repository"`
	Other        string    `json:"other"`
	Writer       string    `json:"writer"`
	Reader       string    `json:"reader"`
	Stranger     string    `json:"stranger"`
	MintedFor    string    `json:"minted_for"`
	Expires      time.Time `json:"expires"`
	PushOwn      string    `json:"push_own"`
	PushOther    string    `json:"push_other"`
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
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Errorf("create the report directory: %v", err)

			return
		}

		path := filepath.Join(dir, "workspaces-app-"+r.StartedAt.Format("20060102T150405Z")+".json")
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Errorf("write the report: %v", err)
		}
	}
}

// verdict names an outcome without quoting anything a token could be in.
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

// guestHelper builds billet and serves the token as the guest's metadata does, and
// answers the credential helper git is to be configured with.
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

	mmds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			_, _ = io.WriteString(w, "session")
		case r.URL.Path == "/latest/meta-data/billet/repository-token" && r.Header.Get("X-Metadata-Token") == "session":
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
// answers "pushed" or what git said, which carries no token: git never prints a
// password, and the helper prints nothing to stderr.
func gitPush(t *testing.T, dir, helper, repository, branch string) string {
	t.Helper()

	cmd := gitIn(dir, helper, "push", "https://github.com/"+repository+".git", "HEAD:refs/heads/"+branch)

	out, err := cmd.CombinedOutput()
	if err == nil {
		return "pushed"
	}

	return fmt.Sprintf("refused (%v): %s", err, strings.TrimSpace(string(bytes.ToValidUTF8(out, nil))))
}

// gitIn runs git in dir with no configuration but its own: no system or global
// helper (a keychain) can answer in the token's place.
func gitIn(dir, helper string, args ...string) *exec.Cmd {
	full := []string{"-c", "credential.helper="}
	if helper != "" {
		full = append(full, "-c", "credential.helper="+helper)
	}

	cmd := exec.Command("git", append(full, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"HOME="+dir)

	return cmd
}

// apiStatus answers the status of one REST request with the token.
func apiStatus(t *testing.T, tok github.RepositoryToken, method, path string, body any) int {
	t.Helper()

	var content io.Reader = http.NoBody

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}

		content = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(t.Context(), method, "https://api.github.com"+path, content)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+tok.Bearer())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("%s %s: the request failed: %v", method, path, err)

		return 0
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}
