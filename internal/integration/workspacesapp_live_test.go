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

	"github.com/junioryono/billet/internal/agentauth"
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
// installed on two repositories of one owner, a login with write access to both
// (the second for the control token minted there) and one with only read access to
// the first, `git`, and `gh` signed in as the owner, which makes and removes the
// disposable branches:
//
//	BILLET_LIVE_WORKSPACES_APP_ID=123 \
//	BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/workspaces-app-private-key.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a \
//	BILLET_LIVE_WORKSPACES_OTHER_REPO=owner/b \
//	BILLET_LIVE_WORKSPACES_WRITER=login-with-write \
//	BILLET_LIVE_WORKSPACES_READER=login-with-read \   (optional)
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
	// OPTIONAL: a second account with read access is not always to hand, and the
	// stranger below proves a user without write access is refused either way.
	reader := os.Getenv("BILLET_LIVE_WORKSPACES_READER")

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

	if reader == "" {
		report.Reader = "not measured: BILLET_LIVE_WORKSPACES_READER is unset"
	} else {
		_, err = prove(reader)
		report.Reader = verdict(err)

		if !errors.Is(err, github.ErrNoWriteAccess) {
			t.Errorf("a user with read access was not refused for no write access: %v", err)
		}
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

	// THE ANSWER'S SHAPE, with no credential in it: what GitHub said the token holds.
	report.MintedPermissions = tok.Permissions()
	branch := "billet-live-" + time.Now().UTC().Format("20060102t150405")

	// WHAT THIS RUN LEAVES BEHIND, cleared as each is confirmed gone: the branch the
	// token pushes to its own repository, the branch made in the other one to aim
	// writes at, and the token itself. Each is cleaned on a bound of its own and on a
	// context that outlives the test's, which is cancelled before cleanups run.
	var ownBranch, anyBranch, otherBranch, revoked bool

	t.Cleanup(func() {
		bounded := func(f func(context.Context)) {
			c, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
			defer cancel()

			f(c)
		}

		// AS THE OWNER, whatever became of the token: the run may have revoked it.
		for _, left := range []struct {
			made         *bool
			repo, branch string
		}{{&ownBranch, repo, branch}, {&anyBranch, repo, branch + "-any"}, {&otherBranch, other, branch}} {
			if !*left.made {
				continue
			}

			bounded(func(c context.Context) {
				if out, err := ghAPI(c, "-X", "DELETE", "repos/"+left.repo+"/git/refs/heads/"+left.branch); err != nil {
					t.Errorf("deleting %s's branch %s with gh: %v: %s", left.repo, left.branch, err, out)
				}
			})
		}

		if !revoked {
			bounded(func(c context.Context) {
				if err := w.Revoke(c, tok); err != nil {
					t.Errorf("Revoke: %v", err)
				}
			})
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

	ownBranch = true

	// THE HELPER OFFERS THE TOKEN FOR NO OTHER REPOSITORY, and the token itself, offered
	// for the other one by a helper that would, reaches nothing there: the scope GitHub
	// enforces, measured with the same bearer.
	// WHETHER IT ANSWERED, never what: an answer would be the token.
	report.HelperForOther = "nothing"
	if helperAnswer(t, helper, other) != "" {
		report.HelperForOther = "answered"
		t.Errorf("billet's helper offered a credential for %s", other)
	}

	// THE SAME HELPER PUSHES TO ITS OWN REPOSITORY FIRST, so its refusal below is the
	// token's scope and not a helper that offers some other credential.
	anyPath := bareTokenHelper(t, helper)

	report.PushOwnAnyPath = gitPush(t, work, anyPath, repo, branch+"-any")
	if report.PushOwnAnyPath != "pushed" {
		t.Fatalf("the positive control failed: the any-path helper could not push to %s: %s", repo,
			report.PushOwnAnyPath)
	}

	anyBranch = true

	report.PushOther = gitPush(t, work, anyPath, other, branch)

	switch report.PushOther {
	case "pushed":
		// THE BRANCH IT MADE IS CLEANED UP, and nothing after this proves anything.
		otherBranch = true

		t.Fatalf("A TOKEN MINTED FOR %s PUSHED TO %s", repo, other)
	case "refused for authorization":
	default:
		t.Errorf("the push to %s failed for a reason that proves nothing: %s", other, report.PushOther)
	}

	// AND THROUGH THE API, on disposable branches: a file written by the token to its
	// own repository's, the control, and to one the organisation's owner makes in the
	// other repository, so a regression could never land on its default branch.
	if out, err := ghAPI(ctx, "repos/"+other+"/git/refs", "-f", "ref=refs/heads/"+branch, "-f",
		"sha="+defaultHead(t, other)); err != nil {
		t.Fatalf("make a branch in %s with gh, as the owner: %v: %s", other, err, out)
	}

	otherBranch = true

	// ONE REQUEST, whichever token carries it: the control below differs from the
	// refused write by its bearer alone.
	fileWith := func(bearer github.RepositoryToken, r string) int {
		return apiStatus(ctx, bearer, http.MethodPut, "/repos/"+r+"/contents/billet-live-"+branch+".txt",
			map[string]any{"message": "billet live test", "branch": branch,
				"content": base64.StdEncoding.EncodeToString([]byte("billet live test\n"))})
	}
	file := func(r string) int { return fileWith(tok, r) }

	report.OwnWrite = file(repo)
	if report.OwnWrite != http.StatusCreated {
		t.Fatalf("the positive control failed: writing to %s's branch answered %d", repo, report.OwnWrite)
	}

	report.OtherRead = apiStatus(ctx, tok, http.MethodGet, "/repos/"+other, nil)
	report.OtherWrite = file(other)

	switch {
	case report.OtherWrite >= 200 && report.OtherWrite < 300:
		t.Errorf("A TOKEN MINTED FOR %s WROTE A FILE TO %s (%d)", repo, other, report.OtherWrite)
	case report.OtherWrite != http.StatusForbidden && report.OtherWrite != http.StatusNotFound:
		t.Errorf("the write to %s answered %d, which is no authorization refusal", other, report.OtherWrite)
	}

	// THE CONTROL ON THE OTHER REPOSITORY: a token of the same App minted for it does
	// write to the same branch, so the refusal above is the first token's scope, not
	// a policy there that refuses the App whatever its token reaches.
	otherReq, err := w.ResolveWorkspaceRequest(ctx, other, writer)
	if err != nil {
		t.Fatalf("resolve the writer on %s: %v", other, err)
	}

	control, err := w.Mint(ctx, otherReq)
	if err != nil {
		t.Fatalf("Mint the control token for %s: %v", other, err)
	}

	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer cancel()

		if err := w.Revoke(c, control); err != nil {
			t.Errorf("Revoke the control token: %v", err)
		}
	})

	report.OtherControlWrite = fileWith(control, other)
	if report.OtherControlWrite != http.StatusCreated {
		t.Errorf("the control failed: a token minted for %s could not write to it (%d), so the refusal of the "+
			"first proves nothing", other, report.OtherControlWrite)
	}

	report.DeleteBranch = apiStatus(ctx, tok, http.MethodDelete, "/repos/"+repo+"/git/refs/heads/"+branch, nil)
	if report.DeleteBranch == http.StatusNoContent {
		ownBranch = false
	} else {
		t.Errorf("deleting the pushed branch answered %d", report.DeleteBranch)
	}

	if err := w.Revoke(ctx, tok); err != nil {
		t.Errorf("Revoke: %v", err)
	} else {
		revoked = true
	}

	report.AfterRevoke = apiStatus(ctx, tok, http.MethodGet, "/repos/"+repo, nil)
	if report.AfterRevoke != http.StatusUnauthorized {
		t.Errorf("a revoked token answered %d, want 401", report.AfterRevoke)
	}
}

// ghAPI runs `gh api` as the operator signed in to gh, the organisation's owner.
func ghAPI(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "gh", append([]string{"api"}, args...)...).CombinedOutput()
}

// defaultHead is the commit a repository's default branch points at, read as the
// owner.
func defaultHead(t *testing.T, repository string) string {
	t.Helper()

	out, err := ghAPI(t.Context(), "repos/"+repository+"/commits/HEAD", "--jq", ".sha")
	if err != nil {
		t.Fatalf("read %s's head with gh: %v: %s", repository, err, out)
	}

	return strings.TrimSpace(string(out))
}

// helperAnswer is what billet's helper answers git's get for a repository.
func helperAnswer(t *testing.T, helper, repository string) string {
	t.Helper()

	fields := strings.Fields(strings.TrimPrefix(helper, "!"))
	cmd := exec.CommandContext(t.Context(), fields[0], append(fields[1:], "get")...)
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\npath=" + repository + ".git\n\n")

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("billet's helper for %s: %v", repository, err)
	}

	return string(out)
}

// bareTokenHelper is a credential helper that offers the token for any path, so a
// push it serves is refused, if at all, by GitHub's scope for the token itself. It
// asks billet's own helper, through the run's metadata service, for the bare token,
// so the token is written to no file and outlives no killed run.
func bareTokenHelper(t *testing.T, helper string) string {
	t.Helper()

	script := filepath.Join(t.TempDir(), "helper.sh")
	if err := forkSafeWriteFile(script, []byte("#!/bin/sh\n[ \"$1\" = get ] || exit 0\n"+
		"token=$("+strings.TrimPrefix(helper, "!")+" --format token) || exit 1\n"+
		"printf 'username=x-access-token\\npassword=%s\\n' \"$token\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	return "!" + script
}

type workspacesAppReport struct {
	StartedAt      time.Time `json:"started_at"`
	Repository     string    `json:"repository"`
	RepositoryID   int64     `json:"repository_id"`
	Other          string    `json:"other"`
	OtherID        int64     `json:"other_id"`
	Writer         string    `json:"writer"`
	Reader         string    `json:"reader"`
	Stranger       string    `json:"stranger"`
	MintedFor      string    `json:"minted_for"`
	Expires        time.Time `json:"expires"`
	PushOwn        string    `json:"push_own"`
	PushOwnAnyPath string    `json:"push_own_any_path"`
	// MintedPermissions is what GitHub's answer to the mint said the token holds.
	MintedPermissions map[string]string `json:"minted_permissions"`
	// OtherControlWrite is a token minted for the other repository writing there.
	OtherControlWrite int    `json:"other_control_write"`
	HelperForOther    string `json:"helper_for_other"`
	PushOther         string `json:"push_other"`
	OwnWrite          int    `json:"own_write_status"`
	OtherRead         int    `json:"other_read_status"`
	OtherWrite        int    `json:"other_write_status"`
	DeleteBranch      int    `json:"delete_branch_status"`
	AfterRevoke       int    `json:"after_revoke_status"`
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

	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "github.com/junioryono/billet/cmd/billet")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build billet: %v\n%s", err, out)
	}

	// AS THE NODE HANDS IT THE GUEST: the guest's document, from the token minted.
	doc, err := agentauth.RepositoryToken{Repository: tok.Repository, Token: agentauth.Secret(tok.Bearer()),
		Expiration: tok.ExpiresAt()}.Document()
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
			if _, err := io.WriteString(w, session); err != nil {
				t.Errorf("answer a session: %v", err)
			}
		case r.URL.Path == "/latest/meta-data/billet/repository-token" && r.Header.Get("X-Metadata-Token") == session:
			if _, err := io.WriteString(w, doc); err != nil {
				t.Errorf("answer the token's document: %v", err)
			}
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
		if out, err := gitIn(t.Context(), dir, "", args...).CombinedOutput(); err != nil {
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

	cmd := gitIn(t.Context(), dir, helper, "push", "https://github.com/"+repository+".git", "HEAD:refs/heads/"+branch)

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
func gitIn(ctx context.Context, dir, helper string, args ...string) *exec.Cmd {
	full := []string{"-c", "credential.helper=", "-c", "credential.https://github.com.useHttpPath=true"}
	if helper != "" {
		full = append(full, "-c", "credential.helper="+helper)
	}

	cmd := exec.CommandContext(ctx, "git", append(full, args...)...)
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
	req.Header.Set("X-Github-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}
