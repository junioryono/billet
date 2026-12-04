package guestclone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	// NoCheckout clones a whole commit and points HEAD at it, detached, writing nothing to
	// the work tree, so git applies none of the commit's attributes while the token may be
	// held (#518): a golden's build, which reads its declaration from the commit's objects
	// and checks the commit out only once its token is gone. A ref that is no whole commit
	// is refused.
	NoCheckout bool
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
	if err := req.Check(); err != nil || (opts.NoCheckout && !IsCommit(req.Ref)) {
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
	case state == holdsRepository && r.opts.NoCheckout:
		// A GOLDEN'S BUILD CLONES INTO NOTHING, and never runs git against a repository it
		// did not make while its token may be held.
		return Outcome{State: Refused, Reason: NotEmpty}
	case state == holdsRepository:
		// A STAGED .git LEFT BEHIND is a move that never reached its end, whatever .git the
		// root now holds: both halves stay, read as interrupted.
		if staged, err := stagedRepository(root); err != nil || staged {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		// A MOVE THAT ENDED AFTER ITS LAST RENAME leaves its staging directory empty, and
		// only an empty one is removed; one that holds anything, or none, stays as it is.
		_ = unix.Unlinkat(root, stagingName, unix.AT_REMOVEDIR) //nolint:errcheck // whatever it holds stays

		// WRITTEN BACK BEFORE IT IS SAID, as a clone just made is: a run that ended after
		// publishing and before its write-back left it in the page cache.
		if err := syncFilesystem(root); err != nil {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		// THE ROOT'S REPOSITORY IS THE CLONE ONLY BY ITS REMOTE, the one URL a clone of the
		// workspace's repository leaves and nothing more, as it was verified while staged: a
		// repository made beside a clone that never finished is one the checkout holds, never
		// the clone.
		//
		// ITS REPOSITORY ON THE VOLUME: a .git naming another's objects, refs or configuration
		// (commondir, alternates), or whose configuration is no plain file, is no clone.
		//
		// AN INSPECTION THAT COULD NOT RUN SAYS NOTHING of what the checkout holds: it is
		// asked again within the bound, and one never answered is failed (timed out past the
		// bound), never a refusal for what the checkout holds, nor a clone pending for good.
		ours, err := retryInspection(ctx, func() (bool, error) {
			plain, err := plainGitDir(root)
			if err != nil || !plain {
				return false, err
			}

			return r.isOrigin(ctx, checkout, opts.url(req.Repository))
		})

		switch {
		case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
			return Outcome{State: Refused, Reason: TimedOut}
		case err != nil:
			return Outcome{State: Refused, Reason: Failed}
		case !ours:
			return Outcome{State: Refused, Reason: NotEmpty}
		}

		out := r.cloned(ctx, checkout)
		if out.State == Refused && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out.Reason = TimedOut
		}

		return out
	case state == holdsStaging:
		return Outcome{State: Refused, Reason: Interrupted}
	case state == holdsOther:
		return Outcome{State: Refused, Reason: NotEmpty}
	}

	// THE STAGING DIRECTORY IS THIS CLONE'S OWN, made here and given to the owner before git
	// runs, so a refusal removes only what this clone made: one already there is an earlier
	// clone's, left as it is.
	if err := unix.Mkdirat(root, stagingName, 0o700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		return Outcome{State: Refused, Reason: Failed}
	}

	// WHICH DIRECTORY THIS CLONE MADE, by its inode, so a refusal removes only that one.
	var made unix.Stat_t
	if err := unix.Fstatat(root, stagingName, &made, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return Outcome{State: Refused, Reason: Interrupted}
	}

	// A REFUSAL AFTER THIS REMOVES THE STAGING DIRECTORY, and one whose removal failed leaves
	// it, which reads as an interrupted clone, never as one that never began.
	refuse := refuser(ctx, root, made, st)

	if err := unix.Fchownat(root, stagingName, int(st.Uid), int(st.Gid), unix.AT_SYMLINK_NOFOLLOW); err != nil &&
		os.Geteuid() == 0 {
		return refuse(Failed)
	}

	// A REFUSED CLONE LEAVES THE CHECKOUT AS IT FOUND IT: whatever git made in the staging
	// directory (a whole clone whose ref was then not found, a clone killed at its bound)
	// is removed, so the next VMM to mount the checkout clones afresh rather than find an
	// earlier clone that never finished.
	staging := checkout + "/" + stagingName

	if reason, ok := r.clone(ctx, req, staging); !ok {
		return refuse(reason)
	}

	// VERIFIED WHILE IT IS STILL STAGED, so nothing read after the clone is published
	// decides it: the remote is the URL cloned and nothing more, since a URL carrying a
	// credential would leave it in the checkout's configuration, readable by everything
	// the owner runs; its HEAD is read here, and a commit asked for whole is HEAD itself,
	// never a tag object of that name peeled to another commit.
	outcome := r.cloned(ctx, staging)
	if ours, err := r.isOrigin(ctx, staging, opts.url(req.Repository)); err != nil || !ours ||
		outcome.State != Cloned {
		return refuse(Failed)
	}

	if IsCommit(req.Ref) && !strings.EqualFold(outcome.Commit, req.Ref) {
		return refuse(RefNotFound)
	}

	// THE CLONE WRITTEN BACK BEFORE ITS .git IS PUBLISHED, so a root that holds .git after
	// a crash of the guest holds the files it names, never only their names.
	if err := syncFilesystem(root); err != nil {
		return refuse(Failed)
	}

	// NOTHING IS PUBLISHED PAST THE BOUND: a write-back that outlived it is refused whole.
	if ctx.Err() != nil {
		return refuse(Failed)
	}

	if moved, err := moveIntoPlace(ctx, root); err != nil {
		// NOTHING IN THE ROOT WAS REPLACED: a name taken there refused the whole move before
		// any of it, and then the staging directory is removed. One taken since refuses its
		// own rename, leaving what was moved where it is and the rest in the staging
		// directory, .git among it, so the checkout reads as interrupted, never as cloned,
		// and both halves stay for its owner.
		if moved > 0 || rootHoldsGit(root) {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		return refuse(Failed)
	}

	// WRITTEN BACK BEFORE IT IS SAID: the outcome reaches the ledger, which a crash after
	// it must not find holding a clone whose files never left the guest's page cache. A
	// write-back that failed leaves a clone in place that may not be whole.
	if err := syncFilesystem(root); err != nil {
		return Outcome{State: Refused, Reason: Interrupted}
	}

	return outcome
}

// refuser is how a clone or a fork that made its staging directory, made, in the checkout's
// root, whose root's own stat is st, refuses: the staging directory removed and the
// checkout written back as it was found, or the refusal read as interrupted when either
// cannot be.
func refuser(ctx context.Context, root int, made, st unix.Stat_t) func(Reason) Outcome {
	return func(reason Reason) Outcome {
		// A .git IN THE ROOT NOW, which held none when the clone began, is another
		// repository's: the staging directory stays beside it, marked as a move staged
		// (a failed git clone empties what it did not make), so no later run reads the
		// other repository as the clone.
		// ONLY THE DIRECTORY THIS CLONE MADE IS MARKED OR REMOVED: one of the name that is not
		// it is left as it is, and read as interrupted.
		var now unix.Stat_t

		err := unix.Fstatat(root, stagingName, &now, unix.AT_SYMLINK_NOFOLLOW)
		ours := err == nil && now.Ino == made.Ino && devOf(&now) == devOf(&made)

		if rootHoldsGit(root) {
			if ours || errors.Is(err, unix.ENOENT) {
				markStaged(root, int(st.Uid), int(st.Gid))
			}

			return Outcome{State: Refused, Reason: Interrupted}
		}

		if !ours {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		if err := removeTree(root, stagingName, devOf(&st)); err != nil {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		// THE CHECKOUT LEFT AS IT WAS FOUND, WRITTEN BACK, before the refusal is said: a
		// staging directory a crash brought back would read as interrupted.
		if err := syncFilesystem(root); err != nil {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		// A STEP THE BOUND ENDED is the bound's, whichever step it was.
		if reason == Failed && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = TimedOut
		}

		return Outcome{State: Refused, Reason: reason}
	}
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
			// elsewhere) is no clone of this package's, and hides no staged move beside it.
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				other = true

				continue
			}

			repository = true
		case stagingName:
			// ONLY A DIRECTORY OF THE NAME IS STAGING, the one kind billet makes there.
			var st unix.Stat_t
			if err := unix.Fstatat(root, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return 0, err
			}

			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				other = true

				continue
			}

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
// answering how many it moved,
// .git last, so a root holding .git holds the whole clone, and removes the staging
// directory. Every name is read from, and moved between, directories held by their
// descriptors, so nothing a link names is followed.
//
// NOTHING IN THE ROOT IS EVER REPLACED: a name the root already holds (root's own
// lost+found, or the staging directory's own name tracked by the repository) refuses the
// move before any of it, and each rename refuses a name taken since (renameNoReplace), so
// a file written into the root while the clone ran is never lost.
func moveIntoPlace(ctx context.Context, root int) (int, error) {
	staging, err := openDir(root, stagingName)
	if err != nil {
		return 0, err
	}
	defer unix.Close(staging)

	names, err := dirNames(staging)
	if err != nil {
		return 0, err
	}

	ordered := make([]string, 0, len(names))
	hasGit := false

	for _, name := range names {
		if name == ".git" {
			hasGit = true

			continue
		}

		ordered = append(ordered, name)
	}

	if !hasGit {
		return 0, errors.New("guestclone: the clone holds no .git")
	}

	// .git LAST, so a root holding it holds the whole clone.
	ordered = append(ordered, ".git")

	for _, name := range ordered {
		var st unix.Stat_t

		err := unix.Fstatat(root, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil || name == stagingName {
			return 0, fmt.Errorf("guestclone: the checkout already holds %s, which the clone holds too",
				bounded(name))
		}

		if !errors.Is(err, unix.ENOENT) {
			return 0, fmt.Errorf("guestclone: read whether the checkout holds %s: %w", bounded(name), err)
		}
	}

	// NOTHING BEGINS TO MOVE PAST THE BOUND, and a move that has begun finishes: its renames
	// take microseconds, and one stopped between two would leave a checkout split for good.
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("guestclone: move the clone into place: %w", err)
	}

	for i, name := range ordered {
		if err := renameEntry(staging, name, root, name); err != nil {
			return i, fmt.Errorf("guestclone: move %s into place: %w", bounded(name), err)
		}
	}

	// THE CLONE IS IN PLACE ONCE .git IS: an empty staging directory left behind is the
	// next run's to remove (checkoutState), never a reason to call the clone interrupted.
	_ = unix.Unlinkat(root, stagingName, unix.AT_REMOVEDIR) //nolint:errcheck // removed by the next run

	return len(ordered), nil
}

// markStaged leaves the staging directory, made again if it is gone, holding a .git, so
// every later run reads the checkout as a move staged and never finished; what it makes
// is the checkout's owner's, uid and gid, so the owner can clear it; it is written back,
// and what fails of it leaves the checkout no worse than it was.
func markStaged(root, uid, gid int) {
	if err := unix.Mkdirat(root, stagingName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return
	}

	_ = unix.Fchownat(root, stagingName, uid, gid, unix.AT_SYMLINK_NOFOLLOW) //nolint:errcheck // root's or the owner's, either reads as staged

	staging, err := openDir(root, stagingName)
	if err != nil {
		return
	}
	defer unix.Close(staging)

	if err := unix.Mkdirat(staging, ".git", 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return
	}

	_ = unix.Fchownat(staging, ".git", uid, gid, unix.AT_SYMLINK_NOFOLLOW) //nolint:errcheck // root's or the owner's, either reads as staged

	_ = syncFilesystem(root) //nolint:errcheck // the refusal is interrupted either way
}

// rootHoldsGit reports whether the checkout's root holds a .git of any kind, or cannot
// say, which is read as holding one.
func rootHoldsGit(root int) bool {
	var st unix.Stat_t

	return !errors.Is(unix.Fstatat(root, ".git", &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT)
}

// stagedRepository reports whether the staging directory, if any, still holds a .git: a
// move that stopped before its last rename.
func stagedRepository(root int) (bool, error) {
	staging, err := openDir(root, stagingName)

	// A NAME THAT IS NO DIRECTORY, or a link, is nothing billet made: billet makes only a
	// directory there, so it holds no staged move.
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return false, nil
	}

	if err != nil {
		return false, err
	}
	defer unix.Close(staging)

	var st unix.Stat_t

	switch err := unix.Fstatat(staging, ".git", &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENOENT):
		return false, nil
	default:
		return false, err
	}
}

// renameEntry is the rename moveIntoPlace makes, a seam only its tests replace.
var renameEntry = renameNoReplace

// removeTree removes name under dir and everything beneath it, by descriptor, following
// no link and never leaving the filesystem dev names: a link is removed as itself, a
// directory is opened only as what it is, and one on another filesystem (a mount) is
// left whole.
func removeTree(dir int, name string, dev uint64) error {
	fd, err := openUnder(dir, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return err
	}

	var self unix.Stat_t
	if err := unix.Fstat(fd, &self); err != nil || devOf(&self) != dev {
		_ = unix.Close(fd)

		return fmt.Errorf("guestclone: %s is on another filesystem, or could not be read, so it is not removed",
			bounded(name))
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
			errs = append(errs, removeTree(fd, n, dev))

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
	// online lets git reach the repository: only the clone and its fetch of a commit. Every
	// other command, a checkout's inspection above all, reaches nothing and is asked for no
	// credential, so no object a repository's own configuration names is fetched for it.
	online bool
	// worktree, when set, pins every git this runs to the repository at worktree/.git and
	// that work tree, so git discovers none (a fork's copy, whose root may itself look like
	// a bare repository).
	worktree string
}

// at is r pinned to the repository whose work tree is dir.
func (r runner) at(dir string) runner {
	r.worktree = dir

	return r
}

// cloned is the outcome of a checkout that holds a repository: its HEAD's commit, or no
// commit for a repository with none (GitHub's empty repository), which holds no ref.
func (r runner) cloned(ctx context.Context, checkout string) Outcome {
	if commit, err := r.head(ctx, checkout); err == nil {
		return Outcome{State: Cloned, Commit: commit}
	}

	// AN EMPTY CLONE'S HEAD NAMES A BRANCH NOT YET BORN: one naming anything else (a tag,
	// a ref outside refs/heads/), or nothing, is no clone of an empty repository.
	target, err := r.quietOutput(ctx, checkout, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil ||
		!strings.HasPrefix(target, "refs/heads/") || len(target) == len("refs/heads/") ||
		strings.ContainsAny(target, " \t\n") {
		return Outcome{State: Refused, Reason: Failed}
	}

	// A BRANCH NAME GIT TAKES, and one no ref of that name holds, dangling or not.
	if _, err := r.quietOutput(ctx, checkout, "check-ref-format", target); err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}

	if _, err := r.quietOutput(ctx, checkout, "show-ref", "--exists", target); exitCode(err) != 2 {
		return Outcome{State: Refused, Reason: Failed}
	}

	// NO REF AT ALL, read by descriptor as well as by git: git leaves a dangling symbolic
	// ref out of its list without a word.
	if none, err := retryInspection(ctx, func() (bool, error) { return holdsNoRef(ctx, checkout) }); err != nil ||
		!none {
		return Outcome{State: Refused, Reason: Failed}
	}

	if refs, err := r.quietOutput(ctx, checkout, "for-each-ref", "--count=1", "--format=%(refname)"); err == nil &&
		refs == "" {
		return Outcome{State: Cloned}
	}

	return Outcome{State: Refused, Reason: Failed}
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
	flags := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "protocol.allow=never", "-c", "credential.helper="}

	allowed := ""

	if r.online {
		flags = append(flags, "-c", "protocol."+r.scheme()+".allow=always",
			"-c", "credential."+base+".helper="+r.opts.helper(), "-c", "credential."+base+".useHttpPath=true")
		allowed = r.scheme()
	}

	flags = append(flags, args...)

	cmd := exec.CommandContext(ctx, r.opts.git(), flags...) //nolint:gosec // G204: git, with arguments this package composes from a checked request
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LFS_SKIP_SMUDGE=1",
		"LC_ALL=C",
		// NO PROTOCOL BUT THE CLONE'S, AND NONE OFFLINE, whatever a repository configures;
		// and no object fetched lazily for a promisor remote.
		"GIT_ALLOW_PROTOCOL=" + allowed,
		"GIT_NO_LAZY_FETCH=1",
	}

	if r.worktree != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+r.worktree+"/.git", "GIT_WORK_TREE="+r.worktree)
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

	// REMOVED AS THE STAGING DIRECTORY IS, by descriptor, following no link and crossing no
	// mount: the owner's git wrote in it, and root removes it.
	remove := func() error {
		// THE SYSTEM'S TEMPORARY DIRECTORY, opened as it is configured (a link included, as
		// MkdirTemp followed it); nothing below it is followed.
		parent, err := unix.Open(filepath.Dir(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer unix.Close(parent)

		var st unix.Stat_t
		if err := unix.Fstat(parent, &st); err != nil {
			return err
		}

		return removeTree(parent, filepath.Base(dir), devOf(&st))
	}

	if os.Geteuid() == 0 {
		if err := os.Chown(dir, int(r.uid), int(r.gid)); err != nil {
			return "", nil, errors.Join(err, remove())
		}
	}

	return dir, func() { _ = remove() }, nil //nolint:errcheck // a home left behind holds nothing of the clone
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

// isOrigin reports whether dir's repository names exactly one origin, url byte for byte,
// holding no credential. A configuration git could not be asked about is an error; one
// with no origin, or another, is no match.
func (r runner) isOrigin(ctx context.Context, dir, url string) (bool, error) {
	home, done, err := r.home()
	if err != nil {
		return false, err
	}
	defer done()

	var stdout, stderr boundedBuffer

	cmd := r.command(ctx, home, "config", "--no-includes", "--null", "--get-all", "remote.origin.url")
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// git config's own answer for a key it does not hold.
		if exitCode(err) == 1 && stderr.b.Len() == 0 {
			return false, nil
		}

		return false, err
	}

	if stdout.b.String() != url+"\x00" || strings.Contains(url, "@") {
		return false, nil
	}

	// AND THE URL GIT WOULD FETCH FROM IS IT, no url.*.insteadOf rewriting it.
	fetched, err := r.quietOutput(ctx, dir, "ls-remote", "--get-url", "origin")
	if err != nil {
		return false, err
	}

	return fetched == url, nil
}

// exitCode is the status a command that ran to its end answered, -1 for one that did not.
func exitCode(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.Exited() {
		return exit.ExitCode()
	}

	if err == nil {
		return 0
	}

	return -1
}

// holdsAlternates reports whether git's objects/info holds an alternates entry, opening
// each directory beneath git by its parent's descriptor, following no link: a link or a
// file where a directory belongs answers true, as a repository that is not plain.
func holdsAlternates(git int) (bool, error) {
	objects, err := openDir(git, "objects")
	if err != nil {
		return notPlain(err)
	}
	defer unix.Close(objects)

	info, err := openDir(objects, "info")
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}

	if err != nil {
		return notPlain(err)
	}
	defer unix.Close(info)

	var st unix.Stat_t

	switch err := unix.Fstatat(info, "alternates", &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENOENT):
		return false, nil
	default:
		return false, err
	}
}

// notPlain reads an open of a directory: a link, or something else where the directory
// belongs, is an answer (not plain); any other error is could-not-tell.
func notPlain(err error) (bool, error) {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ENOENT) {
		return true, nil
	}

	return false, err
}

// plainGitDir reports whether root's .git is a repository of the volume's own: no
// commondir and no alternates naming another's, a configuration that is a plain file, and
// objects and refs that are directories of its own, not links. An error is could-not-tell.
func plainGitDir(root int) (bool, error) {
	git, err := openDir(root, ".git")
	if err != nil {
		return false, err
	}
	defer unix.Close(git)

	var st unix.Stat_t

	switch err := unix.Fstatat(git, "commondir", &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return false, nil
	case !errors.Is(err, unix.ENOENT):
		return false, err
	}

	// AN ALTERNATES FILE, looked up beneath objects and info each opened as the directory it
	// is, following no link: one that is not a directory is no plain repository.
	switch alternates, err := holdsAlternates(git); {
	case err != nil:
		return false, err
	case alternates:
		return false, nil
	}

	for name, kind := range map[string]uint32{"config": unix.S_IFREG, "objects": unix.S_IFDIR, "refs": unix.S_IFDIR} {
		var st unix.Stat_t
		if err := unix.Fstatat(git, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return false, nil
			}

			return false, err
		}

		if typeOf(&st) != kind {
			return false, nil
		}
	}

	return true, nil
}

// maxRefEntries bounds how many entries beneath .git/refs an empty clone's check reads: an
// empty clone holds a handful of directories, and anything past this many is no empty clone.
const maxRefEntries = 4096

// boundedNames reads dir's names a batch at a time, at most budget of them: nil, with no
// error, when dir holds more, so a directory wider than the budget is never read whole.
// ctx is checked before each batch.
func boundedNames(ctx context.Context, dir int, budget int) ([]string, error) {
	fd, err := openDir(dir, ".")
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(fd), "refs")
	defer f.Close()

	names := []string{}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		batch, err := f.Readdirnames(64)
		names = append(names, batch...)

		if len(names) > budget {
			return nil, nil
		}

		if errors.Is(err, io.EOF) {
			return names, nil
		}

		if err != nil {
			return nil, err
		}
	}
}

// holdsNoRef reports whether the repository in checkout holds no ref of the files backend:
// no entry but a directory beneath .git/refs, and no ref line in .git/packed-refs, which is
// read only as a regular file. It reads at most maxRefEntries entries and stops with ctx.
func holdsNoRef(ctx context.Context, checkout string) (bool, error) {
	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return false, err
	}
	defer unix.Close(root)

	git, err := openDir(root, ".git")
	if err != nil {
		return false, err
	}
	defer unix.Close(git)

	seen := 0

	var walk func(dir int) (bool, error)

	walk = func(dir int) (bool, error) {
		names, err := boundedNames(ctx, dir, maxRefEntries-seen)
		if err != nil || names == nil {
			return false, err
		}

		seen += len(names)

		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return false, err
			}

			sub, err := openDir(dir, name)
			if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
				// AN ENTRY THAT IS NO DIRECTORY is a ref, or what git would read as one.
				return false, nil
			}

			if err != nil {
				return false, err
			}

			none, err := walk(sub)
			unix.Close(sub)

			if err != nil || !none {
				return none, err
			}
		}

		return true, nil
	}

	refs, err := openDir(git, "refs")
	if err != nil {
		return false, err
	}
	defer unix.Close(refs)

	if none, err := walk(refs); err != nil || !none {
		return none, err
	}

	// NEVER WAITED ON, NOR A DEVICE OPENED: typed before it is opened, opened without
	// blocking, and read only once the descriptor is proved the same regular file.
	var before unix.Stat_t

	switch err := unix.Fstatat(git, "packed-refs", &before, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return true, nil
	case err != nil:
		return false, err
	case typeOf(&before) != unix.S_IFREG:
		return false, nil
	}

	packed, err := unix.Openat(git, "packed-refs", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}

	f := os.NewFile(uintptr(packed), "packed-refs")
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(packed, &st); err != nil {
		return false, err
	}

	if typeOf(&st) != unix.S_IFREG || st.Ino != before.Ino || devOf(&st) != devOf(&before) {
		return false, nil
	}

	body, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false, err
	}

	for _, line := range strings.Split(string(body), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			return false, nil
		}
	}

	return true, nil
}

// retryInspection asks inspect until it answers, at most four times a second apart within
// ctx: an inspection that could not run (a home not made, git not started) is asked again.
func retryInspection(ctx context.Context, inspect func() (bool, error)) (bool, error) {
	var err error

	for attempt := range 4 {
		if attempt > 0 {
			wait := time.NewTimer(time.Second)

			select {
			case <-ctx.Done():
				wait.Stop()

				return false, errors.Join(err, ctx.Err())
			case <-wait.C:
			}
		}

		var ok bool
		if ok, err = inspect(); err == nil {
			return ok, nil
		}
	}

	return false, err
}

// quietOutput is output, refused when git wrote anything to its standard error: a ref
// it skipped with a warning is a ref it did not list.
func (r runner) quietOutput(ctx context.Context, dir string, args ...string) (string, error) {
	home, done, err := r.home()
	if err != nil {
		return "", err
	}
	defer done()

	var stdout, stderr boundedBuffer

	cmd := r.command(ctx, home, args...)
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", err
	}

	if stderr.b.Len() > 0 {
		return "", errors.New("guestclone: git warned")
	}

	// AN ANSWER PAST THE BOUND IS NO ANSWER: what it left out may be what decides.
	if stdout.over {
		return "", errors.New("guestclone: git's answer is past its bound")
	}

	return strings.TrimSpace(stdout.b.String()), nil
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

	// NO TEMPLATE: the image's, or a golden's, would be copied into .git and read before
	// the fetch, and could name a rewrite or a filter. NOR AN AUTOMATIC MAINTENANCE, which
	// detaches from the process group the bound kills.
	args := []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "clone", "--template=", "--origin",
		"origin"}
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

	net := r
	net.online = true

	if stderr, err := net.run(ctx, parent, args...); err != nil {
		return reasonOf(ctx, stderr), false
	}

	if !IsCommit(ref) {
		return "", true
	}

	// A WHOLE COMMIT is checked out detached, fetched first when the clone did not bring
	// it (a commit no branch or tag reaches).
	// NO SUBMODULE: a fetch that recursed would read the default branch's .gitmodules, the
	// repository's own words, while the token may be held.
	if _, err := r.run(ctx, staging, "cat-file", "-e", ref+"^{commit}"); err != nil {
		if stderr, err := net.run(ctx, staging, "-c", "gc.auto=0", "-c", "maintenance.auto=false", "fetch", "--quiet",
			"--no-recurse-submodules", "origin", ref); err != nil {
			return reasonOf(ctx, stderr), false
		}
	}

	// NOTHING WRITTEN TO THE WORK TREE for a clone that asks none: HEAD names the commit,
	// detached, and git reads none of its attributes.
	if r.opts.NoCheckout {
		if stderr, err := r.run(ctx, staging, "update-ref", "--no-deref", "HEAD", ref); err != nil {
			return reasonOf(ctx, stderr), false
		}

		return "", true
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
type boundedBuffer struct {
	b bytes.Buffer
	// over is a write past the bound, whose bytes were discarded.
	over bool
}

func (w *boundedBuffer) Write(p []byte) (int, error) {
	room := maxStderr - w.b.Len()
	if room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}

	if len(p) > max(room, 0) {
		w.over = true
	}

	return len(p), nil
}
