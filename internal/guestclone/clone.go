package guestclone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultBound is how long a clone may run before it is killed and refused as timed out:
// long enough for a large repository over a slow link, short enough that a terminal
// waiting on it is not held for good.
const DefaultBound = 30 * time.Minute

// stagingName is the directory a clone is made in, inside the checkout, before it is
// moved into place: on the checkout's own filesystem, so every move is a rename.
const stagingName = ".billet-clone"

// lostFound is the directory mkfs.ext4 leaves at a new filesystem's root.
const lostFound = "lost+found"

// maxStderr bounds what is kept of git's standard error, which is read only to say
// which reason of the closed set a failure is.
const maxStderr = 64 << 10

// Options are what a clone runs with. The zero value is the guest's.
type Options struct {
	// Git is git's path; empty is /usr/bin/git.
	Git string
	// URL is the repository's address; nil is https://github.com/<owner>/<name>.git.
	// ONLY A TEST SETS IT, to a server of its own: the guest's is GitHub, which the
	// credential helper answers for and nothing else.
	URL func(repository string) string
	// Bound is how long the clone may run; zero is DefaultBound.
	Bound time.Duration
	// Helper is git's credential helper for the repository's host, as a credential.helper
	// value; empty is the guest's billet (DefaultHelper). ONLY A TEST SETS IT.
	Helper string
}

// DefaultHelper is the guest's credential helper: billet, reading the repository's token
// where the node keeps it, answering only for its repository's path.
const DefaultHelper = "!/usr/libexec/billet/billet guest repository-token"

func (o Options) helper() string {
	if o.Helper == "" {
		return DefaultHelper
	}

	return o.Helper
}

// GitHubURL is the repository's address as the guest clones it: no credential in it.
func GitHubURL(repository string) string { return "https://github.com/" + repository + ".git" }

func (o Options) git() string {
	if o.Git == "" {
		return "/usr/bin/git"
	}

	return o.Git
}

func (o Options) url(repository string) string {
	if o.URL == nil {
		return GitHubURL(repository)
	}

	return o.URL(repository)
}

func (o Options) bound() time.Duration {
	if o.Bound <= 0 {
		return DefaultBound
	}

	return o.Bound
}

// Clone clones req into checkout, the root of the workspace's checkout filesystem, as
// the account that owns that root, and answers what became of it.
//
// WHAT THE CHECKOUT HOLDS DECIDES, NEVER WHAT THIS GUEST REMEMBERS: the volume outlives
// every VMM that mounts it, so a checkout whose root holds a .git directory is answered
// cloned without cloning again, one holding an earlier clone that never finished is left
// as it is (Interrupted), and one holding anything else is NotEmpty. Only a root holding
// nothing but an empty lost+found of root's is cloned into.
//
// THE TOKEN IS NEVER HANDED TO GIT: the URL names no credential and git asks the
// system's credential helper, which reads the token where the node keeps it. git runs in
// an environment built from nothing, with no global configuration, no hook and no
// protocol but https, in a process group of its own that is killed whole at the bound.
func Clone(ctx context.Context, req Request, checkout string, opts Options) Outcome {
	if err := req.Check(); err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}

	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}
	defer unix.Close(root)

	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil || st.Uid == 0 || st.Gid == 0 {
		// GIT NEVER RUNS AS ROOT, nor as the root group: a checkout whose root is theirs
		// is no workspace owner's.
		return Outcome{State: Refused, Reason: Failed}
	}

	r := runner{opts: opts, uid: st.Uid, gid: st.Gid}

	// ONE BOUND FOR EVERY GIT THIS RUNS, a read of a checkout cloned before included: the
	// agent waits on it, and nothing of the owner's starts until it returns.
	ctx, cancel := context.WithTimeout(ctx, opts.bound())
	defer cancel()

	switch state, err := checkoutState(root); {
	case err != nil:
		return Outcome{State: Refused, Reason: Failed}
	case state == holdsRepository:
		// A MOVE THAT ENDED AFTER ITS LAST RENAME leaves its staging directory empty, and
		// only an empty one is removed.
		_ = unix.Unlinkat(root, stagingName, unix.AT_REMOVEDIR)

		return r.cloned(ctx, checkout)
	case state == holdsStaging:
		return Outcome{State: Refused, Reason: Interrupted}
	case state == holdsOther:
		return Outcome{State: Refused, Reason: NotEmpty}
	}

	// A REFUSED CLONE LEAVES THE CHECKOUT AS IT FOUND IT: whatever git made in the staging
	// directory (a whole clone whose ref was then not found, a clone killed at its bound)
	// is removed, so the next VMM to mount the checkout clones afresh rather than find an
	// earlier clone that never finished.
	staging := checkout + "/" + stagingName

	if reason, ok := r.clone(ctx, req, staging); !ok {
		_ = removeTree(root, stagingName)

		return Outcome{State: Refused, Reason: reason}
	}

	// VERIFIED WHILE IT IS STILL STAGED, so nothing read after the clone is published
	// decides it: the remote is the URL cloned and nothing more, since a URL carrying a
	// credential would leave it in the checkout's configuration, readable by everything
	// the owner runs; and its HEAD is read here.
	outcome := r.cloned(ctx, staging)
	if got, err := r.output(ctx, staging, "config", "--get", "remote.origin.url"); err != nil ||
		got != opts.url(req.Repository) || strings.Contains(got, "@") || outcome.State != Cloned {
		_ = removeTree(root, stagingName)

		return Outcome{State: Refused, Reason: Failed}
	}

	if err := moveIntoPlace(root); err != nil {
		// NOTHING IN THE ROOT WAS REPLACED: a name taken there refused the whole move before
		// any of it, and one taken since refuses its own rename; what was moved stays, and
		// .git, moved last, is not among it, so the checkout never reads as cloned.
		_ = removeTree(root, stagingName)

		return Outcome{State: Refused, Reason: Failed}
	}

	// WRITTEN BACK BEFORE IT IS SAID: the outcome reaches the ledger, which a crash after
	// it must not find holding a clone whose files never left the guest's page cache.
	if err := syncFilesystem(root); err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}

	return outcome
}

// cloned is the outcome of a checkout that holds a repository: its HEAD's commit, or no
// commit for a repository with none (GitHub's empty repository), which holds no ref.
func (r runner) cloned(ctx context.Context, checkout string) Outcome {
	if commit, err := r.head(ctx, checkout); err == nil {
		return Outcome{State: Cloned, Commit: commit}
	}

	if refs, err := r.output(ctx, checkout, "for-each-ref", "--count=1", "--format=%(refname)"); err == nil &&
		refs == "" {
		return Outcome{State: Cloned}
	}

	return Outcome{State: Refused, Reason: Failed}
}

// The states a checkout's root is found in before a clone.
type rootState int

const (
	holdsNothing rootState = iota
	holdsRepository
	holdsStaging
	holdsOther
)

// checkoutState reads what the checkout's root holds, by its descriptor. A .git
// directory decides, since it is moved into place last: a staging directory beside it is
// a move that ended before its last step.
func checkoutState(root int) (rootState, error) {
	names, err := dirNames(root)
	if err != nil {
		return 0, err
	}

	var repository, staging, other bool

	for _, name := range names {
		switch name {
		case ".git":
			var st unix.Stat_t
			if err := unix.Fstatat(root, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return 0, err
			}

			// A .git THAT IS NOT A DIRECTORY (a link, or a file naming a repository
			// elsewhere) is no clone of this package's.
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				return holdsOther, nil
			}

			repository = true
		case stagingName:
			staging = true
		case lostFound:
			empty, err := emptyRootDir(root, name)
			if err != nil {
				return 0, err
			}

			other = other || !empty
		default:
			other = true
		}
	}

	switch {
	case repository:
		return holdsRepository, nil
	case staging:
		return holdsStaging, nil
	case other:
		return holdsOther, nil
	}

	return holdsNothing, nil
}

// emptyRootDir reports whether name under dir is an empty directory of root's.
func emptyRootDir(dir int, name string) (bool, error) {
	fd, err := openDir(dir, name)
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return false, nil
	}

	if err != nil {
		return false, err
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}

	names, err := dirNames(fd)
	if err != nil {
		return false, err
	}

	return st.Uid == 0 && len(names) == 0, nil
}

// moveIntoPlace renames every entry of the staging directory into the checkout's root,
// .git last, so a root holding .git holds the whole clone, and removes the staging
// directory. Every name is read from, and moved between, directories held by their
// descriptors, so nothing a link names is followed.
//
// NOTHING IN THE ROOT IS EVER REPLACED: a name the root already holds (root's own
// lost+found, or the staging directory's own name tracked by the repository) refuses the
// move before any of it, and each rename refuses a name taken since (renameNoReplace), so
// a file written into the root while the clone ran is never lost.
func moveIntoPlace(root int) error {
	staging, err := openDir(root, stagingName)
	if err != nil {
		return err
	}
	defer unix.Close(staging)

	names, err := dirNames(staging)
	if err != nil {
		return err
	}

	gitLast := make([]string, 0, len(names))
	hasGit := false

	for _, name := range names {
		if name == ".git" {
			hasGit = true

			continue
		}

		gitLast = append(gitLast, name)
	}

	if !hasGit {
		return errors.New("guestclone: the clone holds no .git")
	}

	names = append(gitLast, ".git")

	for _, name := range names {
		var st unix.Stat_t

		err := unix.Fstatat(root, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil || name == stagingName {
			return fmt.Errorf("guestclone: the checkout already holds %s, which the clone holds too", bounded(name))
		}

		if !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("guestclone: read whether the checkout holds %s: %w", bounded(name), err)
		}
	}

	for _, name := range names {
		if err := renameNoReplace(staging, name, root, name); err != nil {
			return fmt.Errorf("guestclone: move %s into place: %w", bounded(name), err)
		}
	}

	return unix.Unlinkat(root, stagingName, unix.AT_REMOVEDIR)
}

// removeTree removes name under dir and everything beneath it, by descriptor, following
// no link: a link is removed as itself, and a directory is opened only as what it is.
func removeTree(dir int, name string) error {
	fd, err := openDir(dir, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return err
	}

	names, err := dirNames(fd)
	if err != nil {
		_ = unix.Close(fd)

		return err
	}

	var errs []error

	for _, n := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			errs = append(errs, err)

			continue
		}

		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			errs = append(errs, removeTree(fd, n))

			continue
		}

		errs = append(errs, unix.Unlinkat(fd, n, 0))
	}

	errs = append(errs, unix.Close(fd), unix.Unlinkat(dir, name, unix.AT_REMOVEDIR))

	return errors.Join(errs...)
}

// openDir opens name under dir as a directory, following no link.
func openDir(dir int, name string) (int, error) {
	for {
		fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		return fd, err
	}
}

// dirNames lists dir's names, by a descriptor of its own so dir's offset is untouched.
func dirNames(dir int) ([]string, error) {
	fd, err := openDir(dir, ".")
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(fd), "dir")
	defer f.Close()

	return f.Readdirnames(-1)
}

// runner runs git as the checkout's owner.
type runner struct {
	opts     Options
	uid, gid uint32
}

// command is git with args, as the checkout's owner, in an environment built from
// nothing, in a process group of its own that ctx's end kills whole.
func (r runner) command(ctx context.Context, home string, args ...string) *exec.Cmd {
	// NO CONFIGURATION BUT THIS, NO HOOK, AND ONE CREDENTIAL HELPER: neither the system's
	// configuration, which a golden's build may have given a helper of its own that git
	// would hand the token to store, nor the owner's, from a home the golden carried, is
	// read. The helper list is emptied and billet's alone named, for the repository's host
	// and path. Only https reaches a remote.
	base := r.base()
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "protocol.allow=never", "-c", "protocol." + r.scheme() + ".allow=always",
		"-c", "credential.helper=", "-c", "credential." + base + ".helper=" + r.opts.helper(),
		"-c", "credential." + base + ".useHttpPath=true"}, args...)

	cmd := exec.CommandContext(ctx, r.opts.git(), full...)
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LFS_SKIP_SMUDGE=1",
		"LC_ALL=C",
	}

	cred := &syscall.Credential{Uid: r.uid, Gid: r.gid}
	if os.Geteuid() != 0 {
		// A PROCESS THAT IS NOT ROOT may not set its groups: a test runs git as itself.
		cred.NoSetGroups = true
	} else {
		cred.Groups = []uint32{}
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}

		// THE WHOLE GROUP: git's transport helpers are processes of their own.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second

	return cmd
}

// scheme is the one protocol git may use: https, the guest's, unless a test's URL is
// plain http.
func (r runner) scheme() string {
	if strings.HasPrefix(r.opts.url("o/n"), "http://") {
		return "http"
	}

	return "https"
}

// base is the repository's host as a credential's URL names it, scheme and host alone:
// https://github.com for the guest's.
func (r runner) base() string {
	url := r.opts.url("o/n")
	scheme, rest, _ := strings.Cut(url, "://")
	host, _, _ := strings.Cut(rest, "/")

	return scheme + "://" + host
}

// home is an empty directory of the owner's for git's HOME, removed by the returned
// function.
func (r runner) home() (string, func(), error) {
	dir, err := os.MkdirTemp("", "billet-clone-home-")
	if err != nil {
		return "", nil, err
	}

	if os.Geteuid() == 0 {
		if err := os.Chown(dir, int(r.uid), int(r.gid)); err != nil {
			return "", nil, errors.Join(err, os.RemoveAll(dir))
		}
	}

	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

// run runs git with args in dir, answering its standard error, bounded, and its error.
func (r runner) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	home, done, err := r.home()
	if err != nil {
		return nil, err
	}
	defer done()

	var stderr boundedBuffer

	cmd := r.command(ctx, home, args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr

	err = cmd.Run()

	return stderr.b.Bytes(), err
}

// output runs git with args in dir and answers its standard output, trimmed.
func (r runner) output(ctx context.Context, dir string, args ...string) (string, error) {
	home, done, err := r.home()
	if err != nil {
		return "", err
	}
	defer done()

	var stdout boundedBuffer

	cmd := r.command(ctx, home, args...)
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		return "", err
	}

	return strings.TrimSpace(stdout.b.String()), nil
}

// head is the commit dir's checkout holds, refused unless it is a commit's whole name.
func (r runner) head(ctx context.Context, dir string) (string, error) {
	commit, err := r.output(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}

	if !canonicalCommit.MatchString(commit) {
		return "", errors.New("guestclone: HEAD is not a commit's name")
	}

	return commit, nil
}

// clone makes the clone in staging, at the ref asked, and answers a reason when it
// could not.
func (r runner) clone(ctx context.Context, req Request, staging string) (Reason, bool) {
	url := r.opts.url(req.Repository)
	parent := staging[:strings.LastIndex(staging, "/")]

	args := []string{"clone", "--origin", "origin"}
	ref := req.Ref

	switch {
	case IsCommit(ref):
		// A COMMIT IS GIT'S IN LOWER CASE, however it was written.
		ref = strings.ToLower(ref)
		args = append(args, "--no-checkout")
	case req.Ref != "":
		// --branch TAKES A BRANCH OR A TAG: a branch is checked out as a local branch
		// tracking origin's, and a tag leaves HEAD detached at it.
		args = append(args, "--branch="+ref)
	}

	args = append(args, "--", url, staging)

	if stderr, err := r.run(ctx, parent, args...); err != nil {
		return reasonOf(ctx, stderr), false
	}

	if !IsCommit(ref) {
		return "", true
	}

	// A WHOLE COMMIT is checked out detached, fetched first when the clone did not bring
	// it (a commit no branch or tag reaches).
	if _, err := r.run(ctx, staging, "cat-file", "-e", ref+"^{commit}"); err != nil {
		if stderr, err := r.run(ctx, staging, "fetch", "--quiet", "origin", ref); err != nil {
			return reasonOf(ctx, stderr), false
		}
	}

	if stderr, err := r.run(ctx, staging, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach",
		ref); err != nil {
		return reasonOf(ctx, stderr), false
	}

	return "", true
}

// reasonOf says which reason of the closed set a failed git's standard error is, in
// git's own words under LC_ALL=C (measured against git 2.43 and a server answering as
// GitHub does, guestclone's tests). Nothing of it is kept.
func reasonOf(ctx context.Context, stderr []byte) Reason {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return TimedOut
	}

	text := strings.ToLower(string(stderr))

	contains := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(text, w) {
				return true
			}
		}

		return false
	}

	// git's own words for a repository the server answered 404 for, whatever the
	// server's own (GitHub adds "remote: Repository not found.").
	missing := strings.Contains(text, "fatal: repository '") && strings.Contains(text, "' not found")

	switch {
	case missing:
		return Unreachable
	case contains("remote branch", "couldn't find remote ref", "did not match any", "reference is not a tree",
		"not a valid object name", "unadvertised object", "not our ref"):
		return RefNotFound
	case contains("repository not found", "authentication failed", "could not read username",
		"terminal prompts disabled", "told us to quit", "invalid username or password",
		"error: 403", "error: 401"):
		return Unreachable
	case contains("could not resolve host", "failed to connect", "connection timed out", "connection refused",
		"operation timed out", "network is unreachable", "couldn't connect"):
		return Network
	}

	return Failed
}

// boundedBuffer keeps the first maxStderr bytes written to it and discards the rest.
type boundedBuffer struct{ b bytes.Buffer }

func (w *boundedBuffer) Write(p []byte) (int, error) {
	if room := maxStderr - w.b.Len(); room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}
