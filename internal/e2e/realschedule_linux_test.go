//go:build linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// mintedTokens is what the shared host minted for one real run (#1321): an installation token
// of the test organisation's workspaces App, scoped to one repository and three permissions,
// and the GitHub ids of its writer, its organisation and the repository, read from a root-only
// 0600 file BILLET_TEST_SCHEDULE_TOKENS names. The App's key never reaches this host.
type mintedTokens struct {
	Token          string    `json:"token"`
	ExpiresAt      time.Time `json:"expires_at"`
	Repository     string    `json:"repository"`
	RepositoryID   int64     `json:"repository_id"`
	Writer         string    `json:"writer"`
	WriterID       int64     `json:"writer_id"`
	Organisation   string    `json:"organisation"`
	OrganisationID int64     `json:"organisation_id"`
}

// mintedTokensFloor is how long the token must still live when the run starts, longer than the
// run's own bound.
const mintedTokensFloor = 50 * time.Minute

// requireMintedTokens skips without the minted file and refuses one that is not root's alone,
// incomplete, or expires within mintedTokensFloor. Its token is never printed.
func requireMintedTokens(t *testing.T) mintedTokens {
	t.Helper()

	path := os.Getenv("BILLET_TEST_SCHEDULE_TOKENS")
	if path == "" {
		t.Skip("set BILLET_TEST_SCHEDULE_TOKENS: a scheduled run opens a pull request on a real repository")
	}

	st, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("the minted tokens: %v", err)
	}

	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || !ok || sys.Uid != 0 {
		t.Fatalf("the minted tokens at %s are not a regular file of root's alone, mode 0600", path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the minted tokens: %v", err)
	}

	var m mintedTokens
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("the minted tokens are not one JSON object")
	}

	org, _, _ := strings.Cut(m.Repository, "/")

	switch {
	case m.Token == "" || m.RepositoryID == 0 || m.WriterID == 0 || m.OrganisationID == 0 || m.Writer == "" ||
		org == "" || org != m.Organisation:
		t.Fatalf("the minted tokens name no token, repository, writer or organisation, by name and id")
	case time.Until(m.ExpiresAt) < mintedTokensFloor:
		t.Fatalf("the minted token expires at %s, within %s: mint it again", m.ExpiresAt.UTC().Format(time.RFC3339),
			mintedTokensFloor)
	}

	return m
}

// proved is the writer as GitHub's ids name them.
func (m mintedTokens) proved() alloc.ProvedOwner {
	return alloc.ProvedOwner{User: m.WriterID, Organisation: m.OrganisationID, Repository: m.RepositoryID}
}

// githubHTTP is the test's own client of GitHub: it resolves through a public resolver over the
// sandbox's uplink, since the sandbox's own resolver is the node's guests' once the node runs,
// answering each guest's allowlist and nothing for the test's process.
var githubHTTP = &http.Client{Transport: &http.Transport{
	DialContext: (&net.Dialer{Timeout: 10 * time.Second, Resolver: &net.Resolver{PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer

			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		}}}).DialContext,
	TLSHandshakeTimeout: 10 * time.Second,
}}

// api asks GitHub's REST API with the minted token, bounded, answering the status and body.
func (m mintedTokens) api(ctx context.Context, method, path string, body any, accept string) (int, []byte, error) {
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			return 0, nil, err
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, &payload)
	if err != nil {
		return 0, nil, err
	}

	req.Header.Set("Authorization", "Bearer "+m.Token)
	req.Header.Set("Accept", accept)

	resp, err := githubHTTP.Do(req)
	if err != nil {
		// A URL ERROR NAMES THE URL AND THE CAUSE, never a header: the token is in none.
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	read, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	return resp.StatusCode, read, err
}

// mintedAccess is the stack's write access over the minted token: it proves the writer by the
// ids the shared host resolved with the App (GitHub's word, read there), mints by handing each
// workspace that token, and reads the repository's declaration as absent at its head commit.
type mintedAccess struct{ m mintedTokens }

func (a mintedAccess) ResolveRepository(_ context.Context, repository string) (int64, error) {
	if !strings.EqualFold(repository, a.m.Repository) {
		return 0, github.ErrNotCovered
	}

	return a.m.RepositoryID, nil
}

func (a mintedAccess) ProveNewOwner(_ context.Context, owner, organisation, repository string) (alloc.ProvedOwner,
	error,
) {
	if !strings.EqualFold(owner, a.m.Writer) || !strings.EqualFold(organisation, a.m.Organisation) ||
		!strings.EqualFold(repository, a.m.Repository) {
		return alloc.ProvedOwner{}, github.ErrNoWriteAccess
	}

	return a.m.proved(), nil
}

func (a mintedAccess) ProveOwner(_ context.Context, repository string, owner alloc.ProvedOwner) error {
	if !strings.EqualFold(repository, a.m.Repository) || owner != a.m.proved() {
		return github.ErrNoWriteAccess
	}

	return nil
}

func (a mintedAccess) token() github.RepositoryToken {
	return github.NewRepositoryToken(a.m.Token, a.m.ExpiresAt, a.m.RepositoryID, a.m.Repository)
}

func (a mintedAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	if ws.RepositoryID != a.m.RepositoryID {
		return github.RepositoryToken{}, github.ErrNotCovered
	}

	return a.token(), nil
}

// Revoke leaves the one token to the run's own cleanup, which revokes it once.
func (a mintedAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (a mintedAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	if !strings.EqualFold(repository, a.m.Repository) {
		return github.RepositoryToken{}, github.ErrNotCovered
	}

	return a.token(), nil
}

func (a mintedAccess) ReadGoldenFile(ctx context.Context, repository, ref string) (github.GoldenFile, error) {
	if !strings.EqualFold(repository, a.m.Repository) || ref != "" {
		return github.GoldenFile{}, github.ErrNotCovered
	}

	status, sha, err := a.m.api(ctx, http.MethodGet, "/repos/"+a.m.Repository+"/commits/HEAD", nil,
		"application/vnd.github.sha")
	if err != nil || status != http.StatusOK || len(bytes.TrimSpace(sha)) != 40 {
		if err == nil {
			err = fmt.Errorf("status %d, %d bytes", status, len(sha))
		}

		return github.GoldenFile{}, fmt.Errorf("read %s's head commit: %w", repository, err)
	}

	return github.GoldenFile{RepositoryID: a.m.RepositoryID, Repository: a.m.Repository,
		Commit: string(bytes.TrimSpace(sha))}, nil
}

func (a mintedAccess) ResolveGrantee(context.Context, string, string) (int64, error) {
	return 0, github.ErrNotCovered
}

func (a mintedAccess) ProveReader(context.Context, string, alloc.ProvedOwner) error {
	return github.ErrNoWriteAccess
}

func (a mintedAccess) ProveGranteeWriter(context.Context, string, alloc.ProvedOwner) error {
	return github.ErrNoWriteAccess
}

// mintedPulls is the schedule controller's read of a run's branch over the minted token:
// whether the repository holds it, and the newest pull request whose head it is in that very
// repository by id.
type mintedPulls struct{ m mintedTokens }

func (p mintedPulls) Find(ctx context.Context, repository string, repositoryID int64, branch string,
) schedulectl.PullRequest {
	unknown := schedulectl.PullRequest{Pushed: schedule.Unknown}

	if !strings.EqualFold(repository, p.m.Repository) || repositoryID != p.m.RepositoryID {
		return unknown
	}

	status, _, err := p.m.api(ctx, http.MethodGet, "/repos/"+repository+"/branches/"+url.PathEscape(branch), nil,
		"application/vnd.github+json")

	switch {
	case err != nil:
		return unknown
	case status == http.StatusNotFound:
		return schedulectl.PullRequest{Pushed: schedule.NotPushed}
	case status != http.StatusOK:
		return unknown
	}

	status, body, err := p.m.api(ctx, http.MethodGet, "/repos/"+repository+"/pulls?state=all&head="+
		url.QueryEscape(p.m.Organisation+":"+branch), nil, "application/vnd.github+json")
	if err != nil || status != http.StatusOK {
		return schedulectl.PullRequest{Pushed: schedule.Pushed}
	}

	var pulls []struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
	}

	if err := json.Unmarshal(body, &pulls); err != nil {
		return schedulectl.PullRequest{Pushed: schedule.Pushed}
	}

	for _, pr := range pulls {
		if pr.Number > 0 && pr.Head.Ref == branch && pr.Head.Repo != nil && pr.Head.Repo.ID == repositoryID {
			return schedulectl.PullRequest{Pushed: schedule.Pushed, Number: pr.Number, URL: pr.HTMLURL}
		}
	}

	return schedulectl.PullRequest{Pushed: schedule.Pushed}
}

// endMinted closes the run's pull request when it opened one, deletes its branch, and revokes
// the minted token, never printing it.
func endMinted(t *testing.T, ctx context.Context, m mintedTokens, number int, branch string) {
	t.Helper()

	ask := func(method, path string, body any) {
		status, _, err := m.api(ctx, method, path, body, "application/vnd.github+json")
		if err != nil || (status >= 300 && status != http.StatusNotFound && status != http.StatusUnprocessableEntity) {
			t.Errorf("cleanup: %s %s answered %d, %v", method, path, status, err)
		}
	}

	if number > 0 {
		ask(http.MethodPatch, "/repos/"+m.Repository+"/pulls/"+strconv.Itoa(number), map[string]string{"state": "closed"})
	}

	if branch != "" {
		ask(http.MethodDelete, "/repos/"+m.Repository+"/git/refs/heads/"+url.PathEscape(branch), nil)
	}

	ask(http.MethodDelete, "/installation/token", nil)
}

// paneKinds are what an agent's pane may show, in Claude Code 2.1.331's own words (measured
// 2026-12-05 on the shared host with a dummy key): each is logged as a count of lines, never
// as text, since a pane may show a sign-in's account or a session's link.
var paneKinds = []struct {
	name string
	re   *regexp.Regexp
}{
	{"bypass-dialog", regexp.MustCompile(`(?i)running in bypass permissions mode|yes, i accept`)},
	{"trust-dialog", regexp.MustCompile(`(?i)trust this folder|do you trust`)},
	{"api-key-dialog", regexp.MustCompile(`(?i)use this api key`)},
	{"sign-in", regexp.MustCompile(`(?i)select login method|not logged in|run /login`)},
	{"auto-mode-on", regexp.MustCompile(`(?i)auto mode on`)},
	{"manual-mode-on", regexp.MustCompile(`(?i)manual mode on`)},
	{"bypass-mode-on", regexp.MustCompile(`(?i)bypass permissions on`)},
	{"switched-to-manual", regexp.MustCompile(`(?i)switched to manual`)},
	{"blocked-or-denied", regexp.MustCompile(`(?i)\bblocked\b|\bdenied\b`)},
	{"error", regexp.MustCompile(`(?i)\berror\b|failed`)},
}

// capturePane keeps the agent's pane whole in a file of its own under BILLET_TEST_PANE_DIR,
// 0600 on the host and never in the log, and logs which paneKinds it shows and whether it shows
// the run's nonce. It answers whether it shows bypassPermissions' dialog.
func capturePane(t *testing.T, sh *homeShell, label, nonce string) bool {
	t.Helper()

	out, status, err := sh.runErr(agentTmux + "capture-pane -p -t " + agentPane + " -S -300")
	if err != nil {
		t.Logf("MEASURED: the agent's pane (%s) was not captured", label)

		return false
	}

	if dir := os.Getenv("BILLET_TEST_PANE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "pane-"+label+".txt"), []byte(out), 0o600); err != nil {
			t.Logf("the agent's pane (%s) was not kept: %v", label, err)
		}
	}

	var kinds []string

	bypass := false

	for _, k := range paneKinds {
		n := 0

		for line := range strings.SplitSeq(out, "\n") {
			if k.re.MatchString(line) {
				n++
			}
		}

		if n > 0 {
			kinds = append(kinds, k.name+"="+strconv.Itoa(n))
			bypass = bypass || k.name == "bypass-dialog"
		}
	}

	t.Logf("MEASURED: the agent's pane (%s, status %s): %s; the run's nonce shown: %t", label, status,
		strings.Join(kinds, " "), strings.Contains(out, nonce))

	return bypass
}

// transcriptSummary is run as root in a guest: for each of the agent's newest conversations in
// the home, every tool call (its name and its command or path, cut short) and every tool
// result that is an error or says it was denied or blocked (cut short), anything shaped like a
// GitHub token replaced; then one line counting them.
const transcriptSummary = `import glob, json, os, re
red = re.compile(r"(gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|x-access-token:[^@\s]+|sk-ant-[A-Za-z0-9_-]{10,})")
paths = sorted(glob.glob("/var/lib/billet/home/claude/projects/*/*.jsonl"), key=os.path.getmtime)[-3:]
calls = errors = denied = 0
for p in paths:
    print("== conversation", os.path.basename(p))
    for line in open(p, errors="replace"):
        try:
            o = json.loads(line)
        except ValueError:
            continue
        content = (o.get("message") or {}).get("content")
        if not isinstance(content, list):
            continue
        for c in content:
            if not isinstance(c, dict):
                continue
            if c.get("type") == "tool_use":
                calls += 1
                i = c.get("input") or {}
                what = i.get("command") or i.get("file_path") or i.get("url") or ""
                print("CALL", c.get("name"), red.sub("[token]", str(what))[:400].replace("\n", " "))
            elif c.get("type") == "tool_result":
                text = c.get("content")
                if isinstance(text, list):
                    text = " ".join(x.get("text", "") for x in text if isinstance(x, dict))
                text = str(text or "")
                bad = re.search(r"(?i)denied|blocked|not allowed|permission", text)
                if c.get("is_error") or bad:
                    errors += 1 if c.get("is_error") else 0
                    denied += 1 if bad else 0
                    print("RESULT", "error" if c.get("is_error") else "", red.sub("[token]", text)[:600].replace("\n", " "))
print("== summary conversations=%d calls=%d errors=%d denied_or_blocked=%d" % (len(paths), calls, errors, denied))
`

// keepTranscripts keeps transcriptSummary of instance's home in BILLET_TEST_PANE_DIR, root's
// alone on the host and never in the log, and logs its summary line alone.
func keepTranscripts(t *testing.T, sh *homeShell, instance string) {
	t.Helper()

	script := base64.StdEncoding.EncodeToString([]byte(transcriptSummary))

	out, status, err := sh.runErr("echo " + script + " | base64 -d | sudo timeout 60 python3 -")
	if err != nil {
		t.Logf("MEASURED: the agent's conversations in %s were not read", instance)

		return
	}

	if dir := os.Getenv("BILLET_TEST_PANE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "transcript-"+instance+".txt"), []byte(out), 0o600); err != nil {
			t.Logf("the agent's conversations in %s were not kept: %v", instance, err)
		}
	}

	summary := "none"

	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "== summary ") {
			summary = strings.TrimPrefix(line, "== summary ")
		}
	}

	t.Logf("MEASURED: the agent's conversations in %s (status %s): %s", instance, status, summary)
}

// A SCHEDULED RUN OPENS A PULL REQUEST, ON A REAL FIRECRACKER HOST, A REAL CEPHFS HOME AND A
// REAL REPOSITORY (#1321's done-when): the owner signs their home into claude.ai once, in a
// workspace of their own, through BILLET_TEST_LOGIN_HOLD; a schedule of theirs is fired; the
// control plane proves them again by GitHub's ids, opens the run's workspace from a golden of
// the repository, and its agent, Claude Code, is asked the schedule's prompt where its
// conversation begins, with nobody at its terminal. The run ends on the agent's own finish,
// records the branch and the pull request GitHub says has it as its head, and asks its
// workspace's guarded removal. On the way it records what the real agent does with the
// prompt beside --remote-control and --session-id, what its pane shows (classified in the log,
// kept whole only in BILLET_TEST_PANE_DIR on the host), and how it opened the pull request. At
// its end the pull request is closed, its branch deleted, and the agent signed out.
//
// It skips without BILLET_TEST_LOGIN_HOLD and the test organisation's workspaces App, as
// well as wherever the homes test does.
func TestRealFirecrackerAScheduledRunOpensAPullRequest(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}
	homes := requireRealHomes(t)
	live := requireMintedTokens(t)

	if hold, err := time.ParseDuration(os.Getenv("BILLET_TEST_LOGIN_HOLD")); err != nil || hold <= 0 {
		t.Skip("set BILLET_TEST_LOGIN_HOLD: a scheduled run's agent needs its owner's sign-in")
	}

	access := mintedAccess{m: live}
	owner := live.proved()

	var (
		current     provider.Provider
		computes    []string
		volumes     []string
		golden      workspace.Golden
		given       = map[string]agentauth.Owner{}
		provisioner *ceph.Homes
		signedIn    bool
		signedOut   bool
		// keeper is the sign-in workspace's compute, from which the login is revoked.
		keeper string
		// opened is the pull request the run opened, and its branch, which the cleanup ends.
		opened int
		branch string
	)

	homeOwner := agentauth.Owner{Org: owner.Organisation, User: owner.User}
	nonce := "sched-" + strings.ToLower(rand.Text()[:10])

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		if signedIn && !signedOut {
			t.Errorf("cleanup: the run's sign-in may still be live; revoke its session at claude.ai")
		}

		// THE PULL REQUEST AND ITS BRANCH, on the repository the run wrote to, and the minted
		// token, revoked last.
		endMinted(t, ctx, live, opened, branch)

		settled := map[string]bool{}

		for _, c := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(c)); err != nil {
					t.Logf("cleanup: destroy %s: %v", c, err)
				}

				_, found, err := current.Find(ctx, provider.InstanceName(c))
				if o, ok := given[c]; ok && provisioner != nil && err == nil && !found {
					if err := provisioner.Revoke(ctx, o, c); err != nil {
						t.Logf("cleanup: revoke %s's key: %v", c, err)
					} else {
						settled[c] = true
					}
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		for i, v := range volumes {
			if !settled[computes[i]] {
				t.Errorf("cleanup: the checkout %s is left: its compute %s is not proved gone", v, computes[i])

				continue
			}

			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+v)
			env.purgeTrashed(t, ctx, v)
		}

		// A HOME IS MADE ONLY FOR A COMPUTE: a run that launched none left none.
		if provisioner != nil && len(computes) > 0 {
			all := true
			for _, c := range computes {
				all = all && settled[c]
			}

			if all {
				out, err := exec.CommandContext(ctx, "ceph", "--conf", homes.cfg.ConfPath, "--keyring",
					homes.adminKeyring, "fs", "subvolume", "rm", homes.cfg.FS, provisioner.Name(homeOwner),
					"--group_name", homes.cfg.Group, "--force").CombinedOutput()
				if err != nil {
					t.Errorf("cleanup: remove the home: %v: %s", err, bytes.TrimSpace(out))
				}
			} else {
				t.Errorf("cleanup: the home %s is left: a VMM of its owner is not proved gone",
					provisioner.Name(homeOwner))
			}
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	nodeHomes := func(t *testing.T, deployment string) map[string]node.HomeAttacher {
		t.Helper()

		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{
			User: "billet", Homes: &config.CephHomesConfig{PublicNetwork: homes.network}}}})
		if err != nil {
			t.Fatalf("app.NodeHomes: %v", err)
		}

		if provisioner, err = ceph.NewHomes(homes.cfg, deployment); err != nil {
			t.Fatalf("ceph.NewHomes: %v", err)
		}

		return attachers
	}

	// THE WORKSPACES REACH CLAUDE.AI AND GITHUB, the two the run's agent works with.
	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withScheduleSteering(schedulectl.WithPullRequests(mintedPulls{m: live})),
		withNodeHomes(nodeHomes), withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: 2 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{
					"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com",
					"github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com"}}},
				Homes:     &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &homes.cfg},
				Schedules: &config.WorkspaceSchedulesConfig{Timezone: "UTC", Grace: "15m"},
			}
		}))
	stop := s.run(t)
	defer stop()

	// A FAILED RUN KEEPS ITS GUESTS' LOGS, registered before the sign-out so it runs after it.
	t.Cleanup(func() {
		if !t.Failed() || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for i := len(computes) - 1; i >= 0; i-- {
			instance := provider.InstanceName(computes[i])

			in, found, err := current.Find(ctx, instance)
			if err != nil || !found || in == nil || !in.Running {
				t.Logf("diagnosis: %s is not running, or could not be read, so nothing of it is kept", instance)

				continue
			}

			sh, closeShell, err := openHomeShellErr(ctx, current, instance, time.Minute)
			if err != nil {
				t.Logf("diagnosis: no terminal could be opened in %s", instance)

				continue
			}

			out, status, err := sh.runErr(guestDiagnosis)
			if err != nil {
				closeShell()
				t.Logf("diagnosis of %s: its terminal's answer did not end (status %q)", instance, status)

				continue
			}

			t.Logf("diagnosis of %s, kept before its teardown:\n%s", instance, diagnosisLines(out))

			keepTranscripts(t, sh, instance)
			closeShell()
		}
	})

	// THE LOGIN MADE FOR THE RUN IS REVOKED BEFORE ANYTHING IS TORN DOWN, from the sign-in
	// workspace, which shares the home.
	t.Cleanup(func() {
		if !signedIn || signedOut || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		signedOut = signOutFrom(t, ctx, current, []string{keeper}, computes)
	})

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: live.Repository, Image: env.image, VCPU: 2, Memory: 2 * config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, 10*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint", func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	// THE OWNER SIGNS THEIR HOME IN ONCE, in a workspace of their own: what a scheduled run's
	// admission requires (a home proved mounted) and its agent's Remote Control needs.
	signIn, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: live.Writer, Organisation: live.Organisation,
		Repository: live.Repository, Name: "sched-signin", GoldenID: golden.ID, By: live.Writer, OwnerID: owner.User})
	if err != nil {
		t.Fatalf("Create the sign-in workspace: %v", err)
	}

	computes, volumes = append(computes, signIn.CurrentCompute), append(volumes, signIn.Volume)
	given[signIn.CurrentCompute], keeper = homeOwner, signIn.CurrentCompute

	waitUntilWithin(t, 5*time.Minute, "the sign-in workspace to run", func() bool {
		return workspaceIn(t, s, signIn.ID).State == workspace.StateRunning
	})

	shSignIn := openHomeShell(t, s.provider, provider.InstanceName(signIn.CurrentCompute))

	waitUntilWithin(t, 2*time.Minute, "the sign-in workspace's agent to run", func() bool {
		out, _ := shSignIn.run(t, "systemctl is-active billet-guest-coding-agent.service")

		return out == "active"
	})

	signedIn = true
	t.Logf("SIGN IN with /login in the agent's session, wait for it to say you are signed in, then detach " +
		"(ctrl-b d). Nothing else is needed: the scheduled run works alone.")
	holdForLogin(t, s.provider, provider.InstanceName(signIn.CurrentCompute))

	signedInNow, _ := shSignIn.run(t, "sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude "+
		"timeout 30 /usr/local/bin/claude auth status </dev/null >/dev/null 2>&1 && echo yes || echo no")
	t.Logf("MEASURED: after the hold the home is signed in: %s", signedInNow)

	if signedInNow != "yes" {
		t.Fatalf("the owner's home is not signed in after the hold; a scheduled run's agent could not start")
	}

	// THE SCHEDULE, in auto so its agent works with nobody to approve it, and never stops at
	// bypassPermissions' one-time dialog (measured 2026-12-05, Claude Code 2.1.331).
	branch = "billet/" + nonce
	prompt := fmt.Sprintf("In this repository: create a branch named %s, add a file named %s.md whose only "+
		"line is %s, commit it, push the branch to origin, and open a pull request from it into the default "+
		"branch titled %q. Open the pull request with the GitHub CLI (gh); if gh is not signed in, set GH_TOKEN "+
		"from git's credential helper for https://github.com first. When the pull request is open, stop.",
		branch, nonce, nonce, nonce)

	sched, err := s.alloc.CreateSchedule(t.Context(), alloc.ScheduleRequest{
		Owner: live.Writer, Organisation: live.Organisation, OwnerID: owner.User, OrganisationID: owner.Organisation,
		Repository: live.Repository, RepositoryID: owner.Repository, Name: "nightly", Prompt: prompt,
		Agent: schedule.AgentClaudeCode, PermissionMode: schedule.PermissionAuto, TimeLimit: 20 * time.Minute,
		End:      schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: live.Writer,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// FIRED NOW, as the owner's `billet ws schedule run` fires it: a slot's own firing is the
	// end-to-end suite's, at a pace a real run cannot wait out.
	run, err := s.alloc.RunNow(t.Context(), sched.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true,
		Quotas: schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}})
	if err != nil || run.State != schedule.RunFiring {
		t.Fatalf("fire the schedule: %+v, %v", run, err)
	}

	var started schedule.Run

	waitUntilWithin(t, 10*time.Minute, "the run's workspace to run", func() bool {
		got, err := s.alloc.ScheduleRun(t.Context(), run.ID)
		if err != nil {
			t.Fatalf("read the run: %v", err)
		}

		started = got

		if got.State == schedule.RunEnded {
			t.Fatalf("the run ended before its workspace ran: %s/%s", got.Outcome, got.Reason)
		}

		return got.State == schedule.RunRunning
	})

	computes, volumes = append(computes, started.ComputeID), append(volumes, workspaceIn(t, s, started.WorkspaceID).Volume)
	given[started.ComputeID] = homeOwner

	shRun := openHomeShell(t, s.provider, provider.InstanceName(started.ComputeID))
	enteredAt := time.Now()

	// WHAT THE REAL AGENT WAS STARTED WITH, judged in the guest from its one process's command
	// line, which never leaves it: the prompt last after "--", the mode, the conversation.
	argv, status := shRun.run(t, agentTmux+"list-panes -t "+agentPane+" -F '#{pane_pid}' | head -n 1 | "+
		"{ read -r pid && tr '\\0' '\\n' </proc/$pid/cmdline >/tmp/argv && n=$(wc -l </tmp/argv) && "+
		"last=$(tail -n 1 /tmp/argv) && dash=$(tail -n 2 /tmp/argv | head -n 1) && "+
		"printf 'args=%s dashdash-before-last=%s prompt-last=%s session-id=%s permission-mode=%s\\n' \"$n\" "+
		"\"$([ \"$dash\" = -- ] && echo yes || echo no)\" "+
		"\"$(grep -qF -- "+strconv.Quote(nonce)+" <<<\"$last\" && echo yes || echo no)\" "+
		"\"$(grep -qx -- --session-id /tmp/argv && echo yes || echo no)\" "+
		"\"$(grep -A1 -x -- --permission-mode /tmp/argv | tail -n 1)\"; rm -f /tmp/argv; }")
	t.Logf("MEASURED: the scheduled agent's command line (%s): %s", status, argv)

	// WHAT ITS PANE SHOWS a moment in: a dialog its start stopped at says so at once.
	time.Sleep(20 * time.Second)

	if capturePane(t, shRun, "20s", nonce) {
		t.Fatal("the scheduled agent stopped at Claude Code's bypassPermissions dialog")
	}

	gh, _ := shRun.run(t, "sudo -u runner timeout 20 gh auth status </dev/null >/dev/null 2>&1 && echo signed-in || "+
		"echo not-signed-in")
	t.Logf("MEASURED: the GitHub CLI in the run's guest, before the agent sets anything: %s", gh)

	var ended schedule.Run

	// ITS PANE KEPT EVERY HALF MINUTE WHILE IT RUNS, AND ONCE AS IT ENDS, so a stuck agent, or
	// one that finished without doing what it was asked, always says why.
	captured, last := time.Now(), false

	waitUntilWithin(t, 25*time.Minute, "the scheduled run to end", func() bool {
		got, err := s.alloc.ScheduleRun(t.Context(), run.ID)
		if err != nil {
			t.Fatalf("read the run: %v", err)
		}

		ended = got

		if got.State != schedule.RunRunning && !got.StartedAt.IsZero() && !last {
			last = true
			capturePane(t, shRun, "end", nonce)
		}

		if got.State == schedule.RunRunning && time.Since(captured) >= 30*time.Second {
			captured = time.Now()

			if capturePane(t, shRun, "t"+strconv.Itoa(int(time.Since(enteredAt).Seconds()))+"s", nonce) {
				t.Fatal("the scheduled agent stopped at Claude Code's bypassPermissions dialog")
			}
		}

		return got.State == schedule.RunEnded
	})

	opened = ended.PRNumber
	t.Logf("MEASURED: the run ended %s/%s, agent %q (%s), branch %q %s, pull request %d %s, removal %q",
		ended.Outcome, ended.Reason, ended.AgentState, ended.AgentEvent, ended.Branch, ended.BranchPushed,
		ended.PRNumber, ended.PRURL, ended.Removal)

	if ended.Outcome != schedule.OutcomeFinished || ended.Branch != branch || ended.BranchPushed != schedule.Pushed ||
		ended.PRNumber == 0 {
		t.Errorf("the run ended %+v; want finished on its agent's word, its branch %s pushed and its pull request "+
			"recorded", ended, branch)
	}

	if ended.Removal != schedule.RemovalRequested && ended.Removal != schedule.RemovalRemoved &&
		ended.Removal != schedule.RemovalRefused {
		t.Errorf("the run's workspace's removal is %q, want its guarded removal asked", ended.Removal)
	}
}
