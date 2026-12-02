package guestcheckout

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/guestclone"
)

// Git reports a checkout through git, run as the checkout's owner and never as the
// service's own account, from an environment built from nothing.
//
// NOTHING THE REPOSITORY CONFIGURES RUNS: core.fsmonitor and core.hooksPath are set off
// on the command line, which outranks every file; log.showSignature is off, so no gpg
// runs; every filter driver the repository's configuration names is given an empty
// command, which git reads as none; no protocol is allowed, so nothing is fetched (a
// partial clone's missing objects included); the system and global files are not read;
// and a repository holding submodules is not read at all (WhySubmodules), since git would
// run itself under each submodule's own configuration. git is run with
// --no-optional-locks, so a report writes nothing, and a frozen checkout's report waits
// on nothing (measured 2026-12-01, git 2.43.0: the index unchanged across a report under
// FIFREEZE). Whatever still ran would run as the owner, with nothing of this process's,
// killed with its process group at the report's bound.
//
// WHAT GIT CANNOT VOUCH FOR IS UNREAD, never saved: a `.git` that is not a directory of
// the checkout's own (a linked worktree's, whose refs and index live elsewhere), an entry
// git is told not to look at (assume-unchanged, skip-worktree), and any run that wrote a
// diagnostic (a directory it could not read among them) or whose output could not be read
// whole.
type Git struct {
	// Dir is the checkout, a directory or a link to one.
	Dir string
	// Binary is git, by an absolute path; empty is /usr/bin/git.
	Binary string
	// OwnerConfigs are the configuration files git reads for the checkout's owner besides
	// the repository's own, read as data and never run with: nil is the system's and the
	// owner's own, by the owner's home.
	OwnerConfigs []string
}

// ownerConfigFiles are the configuration files git reads for an account besides a
// repository's. A test replaces it.
var ownerConfigFiles = defaultOwnerConfigFiles

// defaultOwnerConfigFiles are the system's, and the account uid's own under its home as
// its passwd entry says.
func defaultOwnerConfigFiles(uid uint32) ([]string, error) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))

	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: the owner's account could not be found: %w", errLayout, err)
	case !filepath.IsAbs(u.HomeDir):
		return nil, fmt.Errorf("%w: the owner's home is not an absolute path", errLayout)
	}

	return []string{"/etc/gitconfig", filepath.Join(u.HomeDir, ".gitconfig"),
		filepath.Join(u.HomeDir, ".config", "git", "config")}, nil
}

// lostFound is the directory ext4 makes at a filesystem's root, which is not the owner's
// while it is root's and empty.
const lostFound = "lost+found"

// maxDrivers bounds the filter drivers one repository may name before it is unread.
const maxDrivers = 64

// dirBatch is how many entries of a checkout with no repository are read at once.
const dirBatch = 256

var (
	// errSubmodules is a repository whose index holds a gitlink.
	errSubmodules = errors.New("the repository holds submodules")
	// errHidden is a repository whose index marks an entry git is told not to look at.
	errHidden = errors.New("the repository marks entries git does not look at")
	// errLayout is a checkout whose repository is laid out in a way the report cannot
	// judge: not a directory of its own, or configured from outside it, or with remotes
	// whose tracking refs could be one another's.
	errLayout = errors.New("the checkout's repository is laid out in a way that cannot be judged")
	// errDiagnostics is a git run that wrote a diagnostic: what it answered is not whole.
	errDiagnostics = errors.New("git said something on its standard error")
	// errTruncated is a record longer than can be read whole where it must be.
	errTruncated = errors.New("git wrote a record too long to read whole")
	// errNoCheckout is a checkout that could not be read at all.
	errNoCheckout = errors.New("the checkout could not be read")
)

// maxNested bounds the repositories a checkout with none at its root may hold one level
// down before it is unread.
const maxNested = 16

// Report is what the checkout holds that is nowhere else, as its git says: unread for
// anything it cannot tell.
func (g *Git) Report(ctx context.Context) Report {
	abs, err := filepath.Abs(g.Dir)
	if err != nil {
		return unread(WhyNoCheckout)
	}

	dir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return unread(WhyNoCheckout)
	}

	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return unread(WhyNoCheckout)
	}

	owner, ok := ownerOf(info)
	if !ok {
		return unread(WhyOwner)
	}

	exempt := emptyRootDir(filepath.Join(dir, lostFound))

	// A CHECKOUT WITH NO REPOSITORY AT ITS ROOT holds whatever is in it, all of it
	// nowhere else: nothing, or every entry named.
	repo, err := os.Lstat(filepath.Join(dir, ".git"))

	binary := g.Binary
	if binary == "" {
		binary = "/usr/bin/git"
	}

	configs := g.OwnerConfigs
	if configs == nil {
		uid := uint32(os.Geteuid())
		if owner != nil {
			uid = owner.Uid
		}

		found, err := ownerConfigFiles(uid)
		if err != nil {
			return unread(WhyLayout)
		}

		configs = found
	}

	read := func(repoDir string, exemptLostFound bool) (Report, error) {
		return (&gitRun{binary: binary, dir: repoDir, owner: owner, configs: configs, root: repoDir == dir}).report(ctx,
			exemptLostFound)
	}

	var rep Report

	switch {
	case errors.Is(err, os.ErrNotExist):
		rep, err = entriesOf(ctx, dir, exempt, read)
	case err != nil:
		return unread(WhyGit)
	case !repo.IsDir():
		return unread(WhyLayout)
	default:
		rep, err = read(dir, exempt)
	}

	switch {
	case err == nil:
		return rep
	case errors.Is(err, errSubmodules):
		return unread(WhySubmodules)
	case errors.Is(err, errHidden):
		return unread(WhyHidden)
	case errors.Is(err, errLayout):
		return unread(WhyLayout)
	case errors.Is(err, errNoCheckout):
		return unread(WhyNoCheckout)
	default:
		return unread(WhyGit)
	}
}

// emptyRootDir reports whether path is a directory root owns that holds nothing: the
// lost+found ext4 made, as it made it.
func emptyRootDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
		return false
	}

	// OPENED AS A DIRECTORY, through no link and waiting on nothing: what is there may
	// have changed since its look, and a FIFO in its place would block the report beyond
	// any bound. Its owner is judged again on what was opened.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|
		syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	opened, err := f.Stat()
	if err != nil {
		return false
	}

	if st, ok := opened.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 || !opened.IsDir() {
		return false
	}

	_, err = f.Readdirnames(1)

	return errors.Is(err, io.EOF)
}

// entriesOf is a checkout with no repository at its root: saved when it holds nothing
// of its owner's, and otherwise unsaved, every entry named but a repository one level
// down, which is read as the root's would be, its names under its own. ext4's lost+found
// keeps `git clone <url> .` out of a checkout's root, so a clone lands one level down.
// Read in batches, so a checkout of many entries costs no more than the names a report
// gives.
func entriesOf(ctx context.Context, dir string, exempt bool,
	read func(repoDir string, exemptLostFound bool) (Report, error),
) (Report, error) {
	f, err := os.Open(dir)
	if err != nil {
		return Report{}, errNoCheckout
	}
	defer f.Close()

	var uncommitted, unpushed namer

	nested := 0

	for {
		if ctx.Err() != nil {
			return Report{}, ctx.Err()
		}

		entries, err := f.ReadDir(dirBatch)

		for _, e := range entries {
			name := e.Name()

			switch {
			case name == lostFound && exempt:
				continue
			case e.IsDir() && isRepository(filepath.Join(dir, name)):
				nested++
				if nested > maxNested {
					return Report{}, errLayout
				}

				rep, err := read(filepath.Join(dir, name), false)
				if err != nil {
					return Report{}, err
				}

				for _, n := range rep.Uncommitted {
					uncommitted.add(name + "/" + n)
				}

				for _, n := range rep.Unpushed {
					unpushed.add(name + ": " + n)
				}

				uncommitted.more = min(uncommitted.more+rep.UncommittedMore, MaxCount)
				unpushed.more = min(unpushed.more+rep.UnpushedMore, MaxCount)
			case e.IsDir():
				uncommitted.add(name + "/")
			default:
				uncommitted.add(name)
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return Report{}, errNoCheckout
		}
	}

	if uncommitted.count() == 0 && unpushed.count() == 0 {
		return Report{State: Saved}, nil
	}

	return Report{State: Unsaved, Uncommitted: uncommitted.names, UncommittedMore: uncommitted.more,
		Unpushed: unpushed.names, UnpushedMore: unpushed.more}, nil
}

// holdsAny reports whether dir holds anything, reading at most one name: absent is
// nothing, and anything that cannot be read is an error.
func holdsAny(dir string) (bool, error) {
	// AS A DIRECTORY, through no link and waiting on nothing: a FIFO in its place would
	// hold the report beyond any bound.
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|
		syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("open %s: %w", filepath.Base(dir), err)
	}

	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()

	names, err := f.Readdirnames(1)

	switch {
	case errors.Is(err, io.EOF):
		return false, nil
	case err != nil:
		return false, err
	}

	return len(names) > 0, nil
}

// isRepository reports whether dir holds a repository of its own: a `.git` directory.
// One whose `.git` is a file (a linked worktree's) is not, and is named as an entry.
func isRepository(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))

	return err == nil && info.IsDir()
}

// namer keeps the first MaxNamed names it is given, each as Name makes it, and counts
// the rest, at most MaxCount.
type namer struct {
	names []string
	more  int
}

func (n *namer) add(s string) {
	if len(n.names) < MaxNamed {
		if name := Name(s); name != "" {
			n.names = append(n.names, name)

			return
		}
	}

	n.more = min(n.more+1, MaxCount)
}

func (n *namer) count() int { return len(n.names) + n.more }

// gitRun is one report's git: the binary, the checkout and its owner.
type gitRun struct {
	binary string
	dir    string
	owner  *syscall.Credential
	// configs are the owner's and the system's configuration files, read as data.
	configs []string
	// overrides are the filter drivers' empty commands, set once read.
	overrides []string
	// root says the repository is the checkout's own, at its root: the one whose branch a
	// report names (#1037).
	root bool
}

// report reads the checkout: its filter drivers, whether its index holds submodules or
// entries git does not look at, what is not committed and what is on no remote.
func (r *gitRun) report(ctx context.Context, exemptLostFound bool) (Report, error) {
	// A REPOSITORY THAT SHARES ANOTHER'S (commondir) keeps its refs and objects where no
	// freeze of the checkout holds them.
	if _, err := os.Lstat(filepath.Join(r.dir, ".git", "commondir")); !errors.Is(err, os.ErrNotExist) {
		return Report{}, fmt.Errorf("%w: the repository shares another's", errLayout)
	}

	// REMOTES GIT READS FROM FILES OF THEIR OWN (.git/remotes, .git/branches) are not in
	// its configuration, so neither their URLs nor their fetches can be judged.
	for _, legacy := range []string{"remotes", "branches"} {
		if named, err := holdsAny(filepath.Join(r.dir, ".git", legacy)); named || err != nil {
			return Report{}, fmt.Errorf("%w: the repository names remotes in .git/%s", errLayout, legacy)
		}
	}

	// A SUBMODULE'S REPOSITORY IS KEPT under .git/modules after it leaves the index, with
	// whatever commits only it holds, which nothing here reads.
	if kept, err := holdsAny(filepath.Join(r.dir, ".git", "modules")); kept || err != nil {
		return Report{}, errSubmodules
	}

	// A LINKED WORKTREE'S INDEX AND REFS are kept under .git/worktrees, in the checkout and
	// nowhere else, and neither this status nor this log reads them.
	if linked, err := holdsAny(filepath.Join(r.dir, ".git", "worktrees")); linked || err != nil {
		return Report{}, fmt.Errorf("%w: the repository has linked worktrees", errLayout)
	}

	// ITS CONFIGURATION IS A FILE OF ITS OWN, on the frozen checkout: one linked elsewhere
	// can change between the runs that read it.
	for _, own := range []string{"config", "config.worktree"} {
		info, err := os.Lstat(filepath.Join(r.dir, ".git", own))

		switch {
		case errors.Is(err, os.ErrNotExist) && own == "config.worktree":
		case err != nil || !info.Mode().IsRegular():
			return Report{}, fmt.Errorf("%w: the repository's %s is not a file of its own", errLayout, own)
		}
	}

	// THE CONFIGURATION IS JUDGED BEFORE ANY GIT RUN READS IT: an include, read by the runs
	// below, could name a filter outside the frozen checkout.
	remotes, err := r.networkRemotes(ctx)
	if err != nil {
		return Report{}, err
	}

	drivers, err := r.drivers(ctx)
	if err != nil {
		return Report{}, err
	}

	for _, d := range drivers {
		r.overrides = append(r.overrides, "filter."+d+".clean", "", "filter."+d+".smudge", "",
			"filter."+d+".process", "", "filter."+d+".required", "false")
	}

	// EACH ENTRY'S TAG AND MODE: a gitlink is a submodule, whatever .gitmodules says; a
	// tag in lower case is an entry assumed unchanged, and S one skipped in the worktree,
	// whose edits status would not show.
	submodules, hidden := false, false

	if err := r.records(ctx, true, func(rec []byte) {
		if len(rec) < 2 {
			return
		}

		tag := rec[0]
		hidden = hidden || (tag >= 'a' && tag <= 'z') || tag == 'S'
		submodules = submodules || bytes.HasPrefix(rec[2:], []byte("160000 "))
	}, "ls-files", "-v", "--stage", "-z"); err != nil {
		return Report{}, err
	}

	switch {
	case submodules:
		return Report{}, errSubmodules
	case hidden:
		return Report{}, errHidden
	}

	var uncommitted namer

	renamed := false

	// --ignore-submodules=all though none is in the index: one added since must not be
	// read under its own configuration either. lost+found is left out only while it is
	// the empty directory root's ext4 made, which git, as the owner, could not read.
	status := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all",
		"--", "."}
	if exemptLostFound {
		status = append(status, ":(exclude)"+lostFound)
	}

	if err := r.records(ctx, false, func(rec []byte) {
		// A RENAME OR A COPY IS TWO RECORDS, the new path then the old, which is one change.
		if renamed {
			renamed = false

			return
		}

		if len(rec) < 4 {
			uncommitted.add(string(rec))

			return
		}

		renamed = bytes.ContainsAny(rec[:2], "RC")
		uncommitted.add(string(rec[3:]))
	}, status...); err != nil {
		return Report{}, err
	}

	var unpushed namer

	// EVERY LOCAL REF, judged against the remote-tracking refs of this repository's
	// remotes reached over a network, as they last were, with nothing fetched. A remote
	// that is a path in the guest is on the disk the removal destroys, so what only it
	// holds is unpushed. A commit a remote holds that this checkout never fetched reads as
	// unpushed, which refuses a removal; a remote branch rewritten since the last fetch
	// still counts what it held, which this guest cannot know. A stash and a tag's commits
	// are local refs too.
	logArgs := []string{"log", "--all"}
	if len(remotes) > 0 {
		logArgs = append(logArgs, "--not")
		for _, name := range remotes {
			logArgs = append(logArgs, "--remotes="+name)
		}
	}

	logArgs = append(logArgs, "--format=%h %s", "-z")

	if err := r.records(ctx, false, func(rec []byte) {
		unpushed.add(string(rec))
	}, logArgs...); err != nil {
		return Report{}, err
	}

	branch := ""
	if r.root {
		branch = r.branch(ctx)
	}

	if uncommitted.count() == 0 && unpushed.count() == 0 {
		return Report{State: Saved, Branch: branch}, nil
	}

	return Report{State: Unsaved, Uncommitted: uncommitted.names, UncommittedMore: uncommitted.more,
		Unpushed: unpushed.names, UnpushedMore: unpushed.more, Branch: branch}, nil
}

// branch is the branch the checkout is on, by its short name, or empty when HEAD is
// detached, names one git does not take, or cannot be read (#1037): what a conversation
// this checkout's agent held is resumed on by default. IT DECIDES NOTHING ABOUT A
// REMOVAL, so a read that fails is no branch claimed, never an unread report.
func (r *gitRun) branch(ctx context.Context) string {
	var name []byte

	// ONE LINE, NO NUL: an unborn branch is still its name, and a detached HEAD nothing.
	if r.records(ctx, false, func(rec []byte) {
		name = append(name, rec...)
	}, "branch", "--show-current") != nil {
		return ""
	}

	branch := strings.TrimSuffix(string(name), "\n")
	if guestclone.CheckRef(branch) != nil || guestclone.IsCommit(branch) {
		return ""
	}

	return branch
}

// maxRemotes bounds the remotes one repository may name before it is unread, and
// maxRemoteEntries the URLs and fetches one remote may name.
const (
	maxRemotes       = 64
	maxRemoteEntries = 64
)

// remote is what a repository's configuration says of one remote.
type remote struct {
	urls, pushURLs, fetch []string
}

// networkRemotes are the names of this repository's remotes that are reached only over a
// network: one URL at least, and every URL it is fetched from or pushed to reaching a
// network (a scheme other than file, or scp's host:path). A remote fetched from a
// network and pushed to a path in the guest is not one: what it holds is on the disk the
// removal destroys.
//
// WHAT IT CANNOT JUDGE IS errLayout, never a remote: configuration it does not hold (an
// include, read from outside the frozen checkout), a URL rewritten (insteadOf, which the
// raw URL does not show), a remote whose name another's tracking refs could share (one
// with a slash or a glob in it), and a fetch that writes outside the remote's own
// tracking refs, where another remote's commits could be counted as its.
func (r *gitRun) networkRemotes(ctx context.Context) ([]string, error) {
	remotes := map[string]*remote{}

	var layout error

	see := func(rec []byte) {
		key, value, _ := strings.Cut(string(rec), "\n")
		lower := strings.ToLower(key)

		switch {
		case layout != nil:
			return
		case strings.HasPrefix(lower, "include.") || strings.HasPrefix(lower, "includeif."):
			layout = errors.New("the repository's configuration includes another file")

			return
		case strings.HasPrefix(lower, "url.") &&
			(strings.HasSuffix(lower, ".insteadof") || strings.HasSuffix(lower, ".pushinsteadof")):
			layout = errors.New("the repository's configuration rewrites a URL")

			return
		case lower == "core.sshcommand" || lower == "ssh.variant" || lower == "core.gitproxy" ||
			(strings.HasPrefix(lower, "http.") && strings.HasSuffix(lower, ".curloptresolve")) ||
			(strings.HasSuffix(lower, ".proxy") && value != "" &&
				(strings.HasPrefix(lower, "http.") || strings.HasPrefix(lower, "remote."))):
			layout = errors.New("the repository's configuration chooses how its transport connects")

			return
		case lower == "core.worktree" ||
			(lower == "core.bare" && !slices.Contains([]string{"false", "no", "off", "0"}, strings.ToLower(value))):
			// git init writes bare = false; any other answer places the work tree.
			layout = errors.New("the repository's configuration places its work tree")

			return
		case !strings.HasPrefix(lower, "remote."):
			return
		}

		rest := key[len("remote."):]

		dot := strings.LastIndexByte(rest, '.')
		if dot <= 0 {
			return
		}

		name, variable := rest[:dot], strings.ToLower(rest[dot+1:])

		if variable == "vcs" {
			// A REMOTE HELPER'S, which reaches whatever its helper reaches.
			layout = errors.New("a remote is reached through a helper")

			return
		}

		if variable != "url" && variable != "pushurl" && variable != "fetch" {
			return
		}

		if strings.ContainsAny(name, "/*?[\\") {
			layout = errors.New("a remote's name could share another's tracking refs")

			return
		}

		rm := remotes[name]
		if rm == nil {
			if len(remotes) == maxRemotes {
				layout = fmt.Errorf("the repository names more than %d remotes", maxRemotes)

				return
			}

			rm = &remote{}
			remotes[name] = rm
		}

		if len(rm.urls)+len(rm.pushURLs)+len(rm.fetch) == maxRemoteEntries {
			layout = fmt.Errorf("a remote names more than %d URLs and fetches", maxRemoteEntries)

			return
		}

		switch variable {
		case "url":
			rm.urls = append(rm.urls, value)
		case "pushurl":
			rm.pushURLs = append(rm.pushURLs, value)
		default:
			rm.fetch = append(rm.fetch, value)
		}
	}

	if err := r.records(ctx, true, see, "config", "-z", "--no-includes", "--list"); err != nil {
		return nil, err
	}

	// THE OWNER'S AND THE SYSTEM'S, which every git the owner runs reads too: a rewrite or
	// a push URL there sends a push where the repository's own URL does not say.
	for _, file := range r.configs {
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err := r.records(ctx, true, see, "config", "-z", "--no-includes", "--list", "--file", file); err != nil {
			return nil, err
		}
	}

	if layout != nil {
		return nil, fmt.Errorf("%w: %w", errLayout, layout)
	}

	var names []string

	for name, rm := range remotes {
		for _, spec := range rm.fetch {
			_, dst, _ := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
			if dst != "" && !strings.HasPrefix(dst, "refs/remotes/"+name+"/") {
				return nil, fmt.Errorf("%w: a remote's fetch writes outside its own tracking refs", errLayout)
			}
		}

		if len(rm.urls) > 0 && all(rm.urls, networkURL) && all(rm.pushURLs, networkURL) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names, nil
}

// all reports whether every one of xs is what ok says.
func all(xs []string, ok func(string) bool) bool {
	for _, x := range xs {
		if !ok(x) {
			return false
		}
	}

	return true
}

// networkURL reports whether url reaches a network: a scheme other than file, or scp's
// [user@]host:path with no slash before its colon.
func networkURL(url string) bool {
	// A REMOTE HELPER'S ADDRESS (<transport>::<address>, ext::, fd::) reaches whatever
	// its helper does, a path in the guest among them.
	if transport, _, found := strings.Cut(url, "::"); found && !strings.ContainsAny(transport, "/:") {
		return false
	}

	if scheme, rest, found := strings.Cut(url, "://"); found {
		authority, _, _ := strings.Cut(rest, "/")

		// SPELLED AS GIT DISPATCHES IT: a scheme in another case is a helper's.
		return networkSchemes[scheme] && networkAuthority(authority, true)
	}

	// SCP'S [user@]host:path. LOCAL WHEREVER GIT READS IT SO: a slash before the first
	// colon is a path, a bundle's among them.
	colon := strings.IndexByte(url, ':')
	if slash := strings.IndexByte(url, '/'); colon <= 0 || (slash >= 0 && slash < colon) {
		return false
	}

	// THE AUTHORITY ENDS AT THE COLON AFTER ITS HOST, a bracketed one's after its ].
	authority := url[:colon]
	if open := strings.IndexByte(url, '['); open >= 0 && open < colon {
		end := strings.IndexByte(url, ']')
		if end < 0 || end+1 >= len(url) || url[end+1] != ':' {
			return false
		}

		authority = url[:end+1]
	}

	return networkAuthority(authority, false)
}

// networkAuthority reports whether a URL's authority, [user@]host[:port], names another
// machine, read only where every reader of it reads the same host: no escape, nothing
// beyond ASCII, nothing a reader ends it at (?, #) and no white space or backslash; a
// bracketed host an IPv6 literal with nothing after it but a port; and the host not the
// guest itself. withPort is whether a :port may follow the host.
func networkAuthority(authority string, withPort bool) bool {
	if authority == "" || !ascii(authority) || strings.ContainsAny(authority, "%?#\\ \t") {
		return false
	}

	// THE HOST FOLLOWS THE LAST @, as ssh reads it; what precedes it names no host.
	userinfo, host := "", authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userinfo, host = authority[:at], authority[at+1:]
	}

	if strings.ContainsAny(userinfo, "[]") {
		return false
	}

	if strings.HasPrefix(host, "[") {
		inside, after, found := strings.Cut(host[1:], "]")
		// AN IPv6 LITERAL, as brackets are for: anything else in them is no host.
		if !found || !strings.Contains(inside, ":") || net.ParseIP(inside) == nil || !validPort(after, withPort) {
			return false
		}

		return !loopback("[" + inside + "]")
	}

	if strings.ContainsAny(host, "[]") {
		return false
	}

	name, port, _ := strings.Cut(host, ":")
	if port != "" && !validPort(":"+port, withPort) {
		return false
	}

	return name != "" && !loopback(name)
}

// validPort reports whether after, what follows a host, is nothing or, where a port may
// follow, a colon and its digits.
func validPort(after string, withPort bool) bool {
	if after == "" {
		return true
	}

	digits, found := strings.CutPrefix(after, ":")
	if !withPort || !found || digits == "" {
		return false
	}

	return strings.Trim(digits, "0123456789") == ""
}

// ascii reports whether s is ASCII alone.
func ascii(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

// networkSchemes are the transports that reach another machine: anything else (a path
// with "://" in it, file, a scheme a helper serves) does not.
var networkSchemes = map[string]bool{"http": true, "https": true, "ssh": true, "git": true, "git+ssh": true,
	"ssh+git": true}

// loopback reports whether a URL's authority ([user@]host[:port]) names the guest itself,
// whose disks a removal destroys.
func loopback(authority string) bool {
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}

	// AN ADDRESS WITH A ZONE is one of the guest's own links'.
	if strings.Contains(authority, "%") {
		return true
	}

	host := authority
	if strings.HasPrefix(host, "[") {
		host, _, _ = strings.Cut(strings.TrimPrefix(host, "["), "]")
	} else if h, _, found := strings.Cut(host, ":"); found {
		host = h
	}

	host = strings.ToLower(strings.TrimSuffix(host, "."))

	if host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "ip6-localhost" ||
		host == "ip6-loopback" || host == "_outbound" || host == "_localdnsstub" || host == "_localdnsproxy" ||
		host == "localhost.localdomain" || strings.HasSuffix(host, ".localhost.localdomain") {
		return true
	}

	// AN ADDRESS IN ANY FORM A RESOLVER TAKES (127.1, 0x7f000001, 2130706433): only one the
	// strict parser reads, and that is not the guest's, is another machine.
	if strings.Trim(host, "0123456789abcdefx.") == "" && net.ParseIP(host) == nil {
		return true
	}

	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified() || ownAddress(ip)
	}

	// THE GUEST'S OWN NAME, and every name its hosts file maps to itself. Any other name
	// is judged by its spelling, never resolved: the guest's resolver is the guest's.
	if name, err := os.Hostname(); err == nil {
		name = strings.ToLower(name)
		if host == name || host == name+".local" || strings.HasPrefix(host, name+".") {
			return true
		}
	}

	return hostsFileSelf(host)
}

// hostsFile is the guest's hosts file. A test replaces it.
var hostsFile = "/etc/hosts"

// hostsFileSelf reports whether the guest's hosts file maps name to a loopback,
// unspecified or own address, or could not be read.
func hostsFileSelf(name string) bool {
	data, err := os.ReadFile(hostsFile)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}

	if err != nil {
		return true
	}

	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")

		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		// THE NAME FIRST, the address only for a line that names it: spelled as the URL's
		// host is, without case or a trailing dot.
		named := false

		for _, alias := range fields[1:] {
			named = named || strings.EqualFold(strings.TrimSuffix(alias, "."), name)
		}

		if !named {
			continue
		}

		if ip := net.ParseIP(fields[0]); ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ownAddress(ip) {
			return true
		}
	}

	return false
}

// ownAddress reports whether ip is one of this machine's own interfaces' addresses, or
// could not be told apart from one.
func ownAddress(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}

	return false
}

// drivers are the filter drivers this repository's configuration names, read without
// running any: git config reads files. More than maxDrivers is an error, found without
// keeping the rest.
func (r *gitRun) drivers(ctx context.Context) ([]string, error) {
	var drivers []string

	seen := map[string]bool{}
	tooMany := false

	err := r.records(ctx, true, func(rec []byte) {
		name := strings.TrimPrefix(string(rec), "filter.")

		i := strings.LastIndexByte(name, '.')
		if i <= 0 || seen[name[:i]] || tooMany {
			return
		}

		if len(drivers) == maxDrivers {
			tooMany = true

			return
		}

		seen[name[:i]] = true
		drivers = append(drivers, name[:i])
	}, "config", "-z", "--name-only", "--get-regexp", `^filter\.`)

	exit, isExit := errors.AsType[*exec.ExitError](err)

	switch {
	case isExit && exit.ExitCode() == 1 && len(drivers) == 0:
		// NONE NAMED: git config answers 1 for a key it does not find.
		return nil, nil
	case err != nil:
		return nil, err
	case tooMany:
		return nil, fmt.Errorf("the repository names more than %d filter drivers", maxDrivers)
	}

	return drivers, nil
}

// records runs git with args in the checkout, handing each NUL-terminated record of its
// output to each, and answers an error for any exit status but zero, for anything it
// wrote on its standard error, for output that could not be read, and, when strict, for a
// record too long to read whole.
func (r *gitRun) records(ctx context.Context, strict bool, each func([]byte), args ...string) error {
	diagnostics := &said{}

	cmd := exec.CommandContext(ctx, r.binary, append(r.flags(), args...)...) //nolint:gosec // G204: git by the absolute path the service was started with, and billet's own arguments.
	cmd.Dir = r.dir
	cmd.Env = r.env()
	cmd.Stdin = nil
	cmd.Stderr = diagnostics
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: r.owner}
	// THE WHOLE GROUP, so nothing git started outlives the report's bound.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}

		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second

	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	readErr := readRecords(bufio.NewReader(out), strict, each)

	// WHAT WAS NOT READ IS READ AWAY, so a git still writing is never left blocked on a
	// pipe until the bound kills it.
	if _, err := io.Copy(io.Discard, out); err != nil && readErr == nil {
		readErr = err
	}

	waitErr := cmd.Wait()

	// WHAT WAS NOT WHOLE FIRST: an exit status, even the 1 that answers "none", says
	// nothing about output that could not be read or a run that said something.
	switch {
	case readErr != nil:
		return readErr
	case diagnostics.any():
		return errDiagnostics
	}

	return waitErr
}

// said records whether anything was written to it, and keeps none of it: git's
// diagnostics are its own words about the owner's files, never quoted.
type said struct {
	mu    sync.Mutex
	wrote bool
}

func (s *said) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.wrote = s.wrote || len(p) > 0

	return len(p), nil
}

func (s *said) any() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.wrote
}

// readRecords hands each NUL-terminated record of r to each until r ends. When strict, a
// record longer than r's buffer, or a last one without its NUL, is errTruncated; when
// not, the first is given as far as the buffer holds and the second as it is, for names
// that are only shown. A read that fails is its error.
func readRecords(r *bufio.Reader, strict bool, each func([]byte)) error {
	var truncated error

	for {
		rec, err := r.ReadSlice(0)

		switch {
		case err == nil:
			each(rec[:len(rec)-1])
		case errors.Is(err, bufio.ErrBufferFull):
			if strict {
				truncated = errTruncated
			} else {
				each(rec)
			}

			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice(0)
			}

			if errors.Is(err, io.EOF) {
				return truncated
			}

			if err != nil {
				return err
			}
		case errors.Is(err, io.EOF):
			// A LAST RECORD WITH NO NUL is git's output cut short where every record must
			// end in one.
			if len(rec) > 0 && strict {
				return errTruncated
			}

			if len(rec) > 0 {
				each(rec)
			}

			return truncated
		default:
			return err
		}
	}
}

// flags are what every git run is given first: nothing the repository configures runs,
// and nothing is fetched.
func (r *gitRun) flags() []string {
	return []string{"--no-pager", "--no-optional-locks",
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.untrackedCache=false",
		"-c", "log.showSignature=false", "-c", "core.quotePath=false", "-c", "protocol.allow=never",
		// THE FILESYSTEM'S OWN SEMANTICS, whatever the repository says: on ext4 a mode is
		// kept and case is told apart, so a change of either is a change.
		"-c", "core.fileMode=true", "-c", "core.ignoreCase=false", "-c", "core.trustctime=true",
		"-c", "core.checkStat=default", "-c", "core.symlinks=true"}
}

// env is git's environment, built from nothing, and the filter drivers' empty commands,
// which every git it runs inherits.
func (r *gitRun) env() []string {
	// THE REPOSITORY AND ITS WORK TREE ARE THE CHECKOUT'S, named here, which outranks any
	// core.worktree its configuration sets: a work tree configured elsewhere would be read
	// in its place.
	env := []string{"GIT_DIR=" + filepath.Join(r.dir, ".git"), "GIT_WORK_TREE=" + r.dir,
		"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1"}

	if n := len(r.overrides) / 2; n > 0 {
		env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(n))
		for i := range n {
			env = append(env, "GIT_CONFIG_KEY_"+strconv.Itoa(i)+"="+r.overrides[2*i],
				"GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"="+r.overrides[2*i+1])
		}
	}

	return env
}

// ownerOf is the credential git runs under for a checkout of info: its owner's, never
// root's, with its group, never root's either; nil when this process already is the
// owner; and false when it cannot be, a checkout root's user or group owns or one this
// process may not switch to.
func ownerOf(info os.FileInfo) (*syscall.Credential, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 || st.Gid == 0 {
		return nil, false
	}

	switch euid := os.Geteuid(); {
	case uint32(euid) == st.Uid:
		return nil, true
	case euid != 0:
		return nil, false
	default:
		return &syscall.Credential{Uid: st.Uid, Gid: st.Gid, Groups: []uint32{}}, true
	}
}
