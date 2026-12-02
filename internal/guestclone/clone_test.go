package guestclone

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// cloneToken is the token the test's credential helper hands git, which must reach the
// server and nothing the clone leaves.
const cloneToken = "ghs_cloneTestTokenThatMustNotBeLeftAnywhere"

// gitServer is a git HTTP server answering as github.com does: every request asks for
// Basic credentials, a repository it does not hold is a 404, and what it holds is served
// by git's own http-backend.
type gitServer struct {
	*httptest.Server
	root   string
	authed atomic.Int64
	// hang holds every request until its client goes, or the test ends; hung counts the
	// requests held, and left those whose client went.
	hang       atomic.Bool
	hung, left atomic.Int64
	// onRequest runs as each request arrives, before it is served.
	onRequest atomic.Pointer[func()]
}

func gitEnviron() []string {
	var env []string

	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "GIT_") && name != "XDG_CONFIG_HOME" {
			env = append(env, entry)
		}
	}

	return env
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnviron(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+dir,
		"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@t")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// repository is what newGitServer's acme/api holds.
type repository struct {
	first, main, feature, tagged string
	// annotated is the object id of an annotated tag of first: a tag object, never a
	// commit.
	annotated string
}

func newGitServer(t *testing.T) (*gitServer, repository) {
	t.Helper()

	if os.Geteuid() == 0 {
		// A CLONE RUNS GIT AS THE CHECKOUT'S OWNER, and refuses a root-owned checkout:
		// a test that is root would have to hand every directory it makes to another
		// account first.
		t.Skip("a clone runs git as the checkout's owner, which a test run as root is not")
	}

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this host")
	}

	probe := exec.CommandContext(t.Context(), gitPath, "--exec-path")
	probe.Env = append(gitEnviron(), "GIT_CONFIG_NOSYSTEM=1")

	execPath, err := probe.Output()
	if err != nil {
		t.Skip("git has no exec path here")
	}

	root := t.TempDir()
	work := filepath.Join(root, "work")

	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}

	var repo repository

	gitIn(t, work, "init", "-q", "-b", "main")
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "first")
	repo.first = gitIn(t, work, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(work, "README"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, work, "add", "README")
	gitIn(t, work, "commit", "-q", "-m", "second")
	repo.main = gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "tag", "v1", repo.first)
	gitIn(t, work, "tag", "-a", "-m", "annotated", "v2", repo.first)
	repo.annotated = gitIn(t, work, "rev-parse", "v2")
	gitIn(t, work, "checkout", "-q", "-b", "feature")

	if err := os.WriteFile(filepath.Join(work, "FEATURE"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, work, "add", "FEATURE")
	gitIn(t, work, "commit", "-q", "-m", "feature")
	repo.feature = gitIn(t, work, "rev-parse", "HEAD")
	repo.tagged = repo.first
	gitIn(t, work, "checkout", "-q", "main")

	bare := filepath.Join(root, "acme", "api.git")
	gitIn(t, root, "clone", "-q", "--bare", work, bare)
	gitIn(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")

	// acme/empty HOLDS NO COMMIT, as a repository just made on GitHub does; acme/odd TRACKS
	// THE STAGING DIRECTORY'S OWN NAME at its top.
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", filepath.Join(root, "acme", "empty.git"))

	odd := filepath.Join(root, "odd")
	if err := os.MkdirAll(filepath.Join(odd, stagingName), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(odd, stagingName, "x"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, odd, "init", "-q", "-b", "main")
	gitIn(t, odd, "add", "-A")
	gitIn(t, odd, "commit", "-q", "-m", "odd")
	gitIn(t, root, "clone", "-q", "--bare", odd, filepath.Join(root, "acme", "odd.git"))

	s := &gitServer{root: root}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+cloneToken))
	release := make(chan struct{})

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook := s.onRequest.Load(); hook != nil {
			(*hook)()
		}

		if s.hang.Load() {
			s.hung.Add(1)

			select {
			case <-r.Context().Done():
				s.left.Add(1)
			case <-release:
			}

			return
		}

		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)

			return
		}

		s.authed.Add(1)

		if !strings.HasPrefix(r.URL.Path, "/acme/api.git/") && !strings.HasPrefix(r.URL.Path, "/acme/empty.git/") &&
			!strings.HasPrefix(r.URL.Path, "/acme/odd.git/") {
			http.Error(w, "Repository not found.", http.StatusNotFound)

			return
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		close(release)
		s.Close()
	})

	return s, repo
}

// tokenHelper is a helper that hands git the token, as the guest's does for its own
// repository, reading it from a file of the test's so it is in no command line: a
// placeholder the options replace with that file.
const tokenHelper = `!f() { test "$1" = get || exit 0; grep -q '^path=acme/[a-z]*\.git$' || exit 0; ` +
	`printf 'username=x-access-token\n'; printf 'password=%s\n' "$(cat TOKENFILE)"; }; f`

// quitHelper is a helper that tells git to stop, as the guest's does when its node gave
// it no token.
const quitHelper = `!f() { test "$1" = get && printf 'quit=1\n'; }; f`

func (s *gitServer) options(t *testing.T, helper string) Options {
	t.Helper()

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(cloneToken), 0o600); err != nil {
		t.Fatal(err)
	}

	return Options{
		Git:    gitPath,
		URL:    func(repository string) string { return s.URL + "/" + repository + ".git" },
		Helper: strings.ReplaceAll(helper, "TOKENFILE", token),
		Bound:  time.Minute,
	}
}

// checkout is an empty directory as a workspace's checkout root is before its clone.
func checkout(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "checkout")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	return dir
}

// readGit reads a checkout's git, as the test, not the guest.
func readGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	return gitIn(t, dir, append([]string{"-c", "safe.directory=*"}, args...)...)
}

// noTokenLeft fails when the token is anywhere under the checkout's .git, or in its
// remote's URL.
func noTokenLeft(t *testing.T, dir string, s *gitServer) {
	t.Helper()

	if got := readGit(t, dir, "config", "--get", "remote.origin.url"); got != s.URL+"/acme/api.git" {
		t.Errorf("the remote's URL is %q, want the URL cloned and nothing more", got)
	}

	err := filepath.WalkDir(filepath.Join(dir, ".git"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		if bytes.Contains(body, []byte(cloneToken)) {
			t.Errorf("the token is in %s", path)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if s.authed.Load() == 0 {
		t.Error("the server never saw the token, so the clone did not go through the credential helper")
	}
}

func TestACloneOfABranchIsThatBranchTrackingOrigin(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)

	got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "feature"}, dir, s.options(t, tokenHelper))
	if got != (Outcome{State: Cloned, Commit: repo.feature}) {
		t.Fatalf("Clone = %+v, want cloned at %s", got, repo.feature)
	}

	if branch := readGit(t, dir, "symbolic-ref", "--short", "HEAD"); branch != "feature" {
		t.Errorf("HEAD is on %q, want the local branch feature", branch)
	}

	if upstream := readGit(t, dir, "rev-parse", "--abbrev-ref", "feature@{upstream}"); upstream != "origin/feature" {
		t.Errorf("feature tracks %q, want origin/feature", upstream)
	}

	if _, err := os.Stat(filepath.Join(dir, "FEATURE")); err != nil {
		t.Errorf("the branch's file is not in the checkout: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, stagingName)); !os.IsNotExist(err) {
		t.Errorf("the staging directory is left: %v", err)
	}

	noTokenLeft(t, dir, s)
}

func TestACloneWithNoRefIsTheDefaultBranch(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got !=
		(Outcome{State: Cloned, Commit: repo.main}) {
		t.Fatalf("Clone = %+v, want cloned at main's %s", got, repo.main)
	}

	if branch := readGit(t, dir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Errorf("HEAD is on %q, want main", branch)
	}

	noTokenLeft(t, dir, s)
}

func TestACloneOfATagOrACommitIsDetachedAtIt(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)

	for _, ref := range []string{"v1", repo.first} {
		dir := checkout(t)

		if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: ref}, dir, s.options(t, tokenHelper)); got !=
			(Outcome{State: Cloned, Commit: repo.tagged}) {
			t.Fatalf("Clone(%s) = %+v, want cloned at %s", ref, got, repo.tagged)
		}

		cmd := exec.CommandContext(t.Context(), "git", "-c", "safe.directory=*", "symbolic-ref", "-q", "HEAD")
		cmd.Dir = dir

		if err := cmd.Run(); err == nil {
			t.Errorf("Clone(%s) left HEAD on a branch, want it detached", ref)
		}

		noTokenLeft(t, dir, s)
	}
}

func TestARefTheRepositoryDoesNotHaveIsRefNotFound(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	for _, ref := range []string{"no-such-branch", strings.Repeat("0", 40)} {
		dir := checkout(t)

		if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: ref}, dir, s.options(t, tokenHelper)); got !=
			(Outcome{State: Refused, Reason: RefNotFound}) {
			t.Errorf("Clone(%s) = %+v, want refused ref_not_found", ref, got)
		}
	}
}

func TestARepositoryGitHubWillNotShowIsUnreachable(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, checkout(t), s.options(t, quitHelper)); got !=
		(Outcome{State: Refused, Reason: Unreachable}) {
		t.Errorf("a clone with no token = %+v, want refused unreachable", got)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/gone"}, checkout(t), s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Unreachable}) {
		t.Errorf("a clone of a repository the server does not hold = %+v, want refused unreachable", got)
	}
}

func TestAGitHubThatCannotBeReachedIsNetwork(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	opts := s.options(t, tokenHelper)

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	opts.URL = func(repository string) string { return closed.URL + "/" + repository + ".git" }

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, checkout(t), opts); got !=
		(Outcome{State: Refused, Reason: Network}) {
		t.Errorf("a clone from nowhere = %+v, want refused network", got)
	}
}

func TestACloneThatRunsPastItsBoundIsTimedOut(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	s.hang.Store(true)

	opts := s.options(t, tokenHelper)
	opts.Bound = 2 * time.Second
	dir := checkout(t)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got !=
		(Outcome{State: Refused, Reason: TimedOut}) {
		t.Errorf("a clone that hangs = %+v, want refused timed_out", got)
	}

	// THE WHOLE GROUP WAS KILLED: git's transport helper, which holds the connection, is
	// gone, so every request the server held has lost its client. A helper left alive
	// would hold its request until the test ends, which the server would not count.
	if hung := s.hung.Load(); hung == 0 {
		t.Fatal("the server held no request, so the clone never reached it")
	}

	deadline := time.Now().Add(10 * time.Second)
	for s.left.Load() < s.hung.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	if left, hung := s.left.Load(), s.hung.Load(); left < hung {
		t.Errorf("%d of the %d requests the server held still have their client: git's group was not killed",
			hung-left, hung)
	}

	if names := entries(t, dir); len(names) != 0 {
		t.Errorf("a clone killed at its bound left %v in the checkout", names)
	}
}

func TestOnlyACheckoutHoldingNothingIsClonedInto(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)

	cases := map[string]struct {
		make func(t *testing.T, dir string)
		want Outcome
	}{
		"a file of the owner's": {
			make: func(t *testing.T, dir string) {
				t.Helper()

				if err := os.WriteFile(filepath.Join(dir, "notes"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: Outcome{State: Refused, Reason: NotEmpty},
		},
		// THE TEST IS NOT ROOT, so the lost+found it makes is not root's, and only root's
		// empty one is passed over.
		"a lost+found that is not root's": {
			make: func(t *testing.T, dir string) {
				t.Helper()

				if err := os.Mkdir(filepath.Join(dir, lostFound), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: Outcome{State: Refused, Reason: NotEmpty},
		},
		"an earlier clone that never finished": {
			make: func(t *testing.T, dir string) {
				t.Helper()

				if err := os.Mkdir(filepath.Join(dir, stagingName), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: Outcome{State: Refused, Reason: Interrupted},
		},
		"a .git that is a file": {
			make: func(t *testing.T, dir string) {
				t.Helper()

				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /elsewhere\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: Outcome{State: Refused, Reason: NotEmpty},
		},
		// A .git LINKED TO A REPOSITORY is read as a link, never followed: a repository
		// elsewhere is never this checkout's clone.
		"a .git that is a link to a repository": {
			make: func(t *testing.T, dir string) {
				t.Helper()

				elsewhere := t.TempDir()
				if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", elsewhere).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v\n%s", err, out)
				}

				if err := os.Symlink(filepath.Join(elsewhere, ".git"), filepath.Join(dir, ".git")); err != nil {
					t.Fatal(err)
				}
			},
			want: Outcome{State: Refused, Reason: NotEmpty},
		},
	}

	for name, c := range cases {
		dir := checkout(t)
		c.make(t, dir)

		before := s.authed.Load()

		if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, s.options(t, tokenHelper)); got != c.want {
			t.Errorf("%s: Clone = %+v, want %+v", name, got, c.want)
		}

		if s.authed.Load() != before {
			t.Errorf("%s: the clone asked the server anything", name)
		}
	}
}

func TestACheckoutAlreadyClonedIsAnsweredWithoutCloningAgain(t *testing.T) {
	t.Parallel()

	s, repo := newGitServer(t)
	dir := checkout(t)
	opts := s.options(t, tokenHelper)

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, dir, opts); got.State != Cloned {
		t.Fatalf("the first clone = %+v", got)
	}

	// THE OWNER'S WORK SINCE, which a second clone must never touch.
	if err := os.WriteFile(filepath.Join(dir, "work-in-progress"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	before := s.authed.Load()

	if got := Clone(t.Context(), Request{Repository: "acme/api", Ref: "feature"}, dir, opts); got !=
		(Outcome{State: Cloned, Commit: repo.main}) {
		t.Fatalf("a second clone = %+v, want the first's cloned at %s", got, repo.main)
	}

	if s.authed.Load() != before {
		t.Error("a second clone of a cloned checkout asked the server")
	}

	if body, err := os.ReadFile(filepath.Join(dir, "work-in-progress")); err != nil || string(body) != "mine" {
		t.Errorf("the owner's file is %q, %v after a second clone", body, err)
	}
}

func TestACheckoutThatIsALinkIsNotClonedInto(t *testing.T) {
	t.Parallel()

	s, _ := newGitServer(t)
	target := checkout(t)
	link := filepath.Join(t.TempDir(), "link")

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if got := Clone(t.Context(), Request{Repository: "acme/api"}, link, s.options(t, tokenHelper)); got !=
		(Outcome{State: Refused, Reason: Failed}) {
		t.Errorf("a checkout that is a link = %+v, want refused failed", got)
	}

	if names, err := os.ReadDir(target); err != nil || len(names) != 0 {
		t.Errorf("the link's target holds %d entries after the refusal", len(names))
	}
}
