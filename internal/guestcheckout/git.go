package guestcheckout

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Git reports a checkout through git, run as the checkout's owner and never as the
// service's own account, from an environment built from nothing.
//
// NOTHING THE REPOSITORY CONFIGURES RUNS: core.fsmonitor and core.hooksPath are set off
// on the command line, which outranks every file; log.showSignature is off, so no gpg
// runs; every filter driver the repository's configuration names is given an empty
// command, which git reads as none; the system and global files are not read; and a
// repository holding submodules is not read at all (WhySubmodules), since git would run
// itself under each submodule's own configuration. git is run with
// --no-optional-locks, so a report writes nothing, and a frozen checkout's report waits
// on nothing (measured 2026-12-01, git 2.43.0: the index unchanged across a report under
// FIFREEZE). Whatever still ran would run as the owner, with nothing of this process's,
// killed with its process group at the report's bound.
type Git struct {
	// Dir is the checkout, a directory or a link to one.
	Dir string
	// Binary is git, by an absolute path; empty is /usr/bin/git.
	Binary string
}

// The names a checkout's root holds that are not the owner's: the directory ext4 makes.
var notOwners = []string{"lost+found"}

// maxDrivers bounds the filter drivers one repository may name before it is unread.
const maxDrivers = 64

// errSubmodules is a repository whose index holds a gitlink.
var errSubmodules = errors.New("the repository holds submodules")

// Report is what the checkout holds that is nowhere else, as its git says: unread for
// anything it cannot tell.
func (g *Git) Report(ctx context.Context) Report {
	dir, err := filepath.EvalSymlinks(g.Dir)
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

	// A CHECKOUT WITH NO REPOSITORY AT ITS ROOT holds whatever is in it, all of it
	// nowhere else: nothing, or every entry named.
	if _, err := os.Lstat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		return entriesOf(dir)
	} else if err != nil {
		return unread(WhyGit)
	}

	run := &gitRun{binary: g.Binary, dir: dir, owner: owner}
	if run.binary == "" {
		run.binary = "/usr/bin/git"
	}

	rep, err := run.report(ctx)
	if errors.Is(err, errSubmodules) {
		return unread(WhySubmodules)
	}

	if err != nil {
		return unread(WhyGit)
	}

	return rep
}

// entriesOf is a checkout with no repository at its root: saved when it holds nothing
// of its owner's, and otherwise unsaved, every entry named.
func entriesOf(dir string) Report {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return unread(WhyNoCheckout)
	}

	var names namer

	for _, e := range entries {
		if slices.Contains(notOwners, e.Name()) {
			continue
		}

		name := e.Name()
		if e.IsDir() {
			name += "/"
		}

		names.add(name)
	}

	if names.count() == 0 {
		return Report{State: Saved}
	}

	return Report{State: Unsaved, Uncommitted: names.names, UncommittedMore: names.more}
}

// namer keeps the first MaxNamed names it is given, each as Name makes it, and counts
// the rest.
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

	n.more++
}

func (n *namer) count() int { return len(n.names) + n.more }

// gitRun is one report's git: the binary, the checkout and its owner.
type gitRun struct {
	binary string
	dir    string
	owner  *syscall.Credential
	// overrides are the filter drivers' empty commands, set once read.
	overrides []string
}

// report reads the checkout: its filter drivers, whether it holds submodules, what is
// not committed and what is on no remote.
func (r *gitRun) report(ctx context.Context) (Report, error) {
	drivers, err := r.drivers(ctx)
	if err != nil {
		return Report{}, err
	}

	for _, d := range drivers {
		r.overrides = append(r.overrides, "filter."+d+".clean", "", "filter."+d+".smudge", "",
			"filter."+d+".process", "", "filter."+d+".required", "false")
	}

	// A GITLINK IN THE INDEX IS A SUBMODULE, whatever .gitmodules says.
	submodules := false
	if err := r.records(ctx, func(rec []byte) {
		if bytes.HasPrefix(rec, []byte("160000 ")) {
			submodules = true
		}
	}, "ls-files", "--stage", "-z"); err != nil {
		return Report{}, err
	}

	if submodules {
		return Report{}, errSubmodules
	}

	var uncommitted namer

	renamed := false

	// --ignore-submodules=all though none is in the index: one added since must not be
	// read under its own configuration either.
	if err := r.records(ctx, func(rec []byte) {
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
	}, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all", "--",
		".", ":(exclude)lost+found"); err != nil {
		return Report{}, err
	}

	var unpushed namer

	// EVERY LOCAL REF, judged against this repository's own remote-tracking refs as they
	// last were, with nothing fetched: a commit a remote holds that this checkout never
	// fetched reads as unpushed, which refuses a removal and never loses one. A stash and
	// a tag's commits are local refs too.
	if err := r.records(ctx, func(rec []byte) {
		unpushed.add(string(rec))
	}, "log", "--all", "--not", "--remotes", "--format=%h %s", "-z"); err != nil {
		return Report{}, err
	}

	if uncommitted.count() == 0 && unpushed.count() == 0 {
		return Report{State: Saved}, nil
	}

	return Report{State: Unsaved, Uncommitted: uncommitted.names, UncommittedMore: uncommitted.more,
		Unpushed: unpushed.names, UnpushedMore: unpushed.more}, nil
}

// drivers are the filter drivers this repository's configuration names, read without
// running any: git config reads files.
func (r *gitRun) drivers(ctx context.Context) ([]string, error) {
	var drivers []string

	seen := map[string]bool{}

	err := r.records(ctx, func(rec []byte) {
		name := strings.TrimPrefix(strings.TrimSpace(string(rec)), "filter.")

		if i := strings.LastIndexByte(name, '.'); i > 0 && !seen[name[:i]] {
			seen[name[:i]] = true
			drivers = append(drivers, name[:i])
		}
	}, "config", "-z", "--name-only", "--get-regexp", `^filter\.`)

	var exit *exec.ExitError

	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		// NONE NAMED: git config answers 1 for a key it does not find.
		return nil, nil
	case err != nil:
		return nil, err
	case len(drivers) > maxDrivers:
		return nil, fmt.Errorf("the repository names %d filter drivers, more than %d", len(drivers), maxDrivers)
	}

	return drivers, nil
}

// records runs git with args in the checkout, handing each NUL-terminated record of
// its output to each, and answers its exit: an error for any status but zero.
func (r *gitRun) records(ctx context.Context, each func([]byte), args ...string) error {
	cmd := exec.CommandContext(ctx, r.binary, append(r.flags(), args...)...)
	cmd.Dir = r.dir
	cmd.Env = r.env()
	cmd.Stdin = nil
	cmd.Stderr = nil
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

	readRecords(bufio.NewReader(out), each)

	// WHAT WAS NOT READ IS READ AWAY, so a git still writing is never left blocked on a
	// pipe until the bound kills it.
	_, _ = io.Copy(io.Discard, out)

	return cmd.Wait()
}

// readRecords hands each NUL-terminated record of r to each, a last one without its NUL
// too, until r ends or fails. A record longer than r's buffer is one record, given as
// far as the buffer holds.
func readRecords(r *bufio.Reader, each func([]byte)) {
	for {
		rec, err := r.ReadSlice(0)

		switch {
		case err == nil:
			each(rec[:len(rec)-1])
		case errors.Is(err, bufio.ErrBufferFull):
			each(rec)

			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice(0)
			}

			if err != nil {
				return
			}
		default:
			if len(rec) > 0 {
				each(rec)
			}

			return
		}
	}
}

// flags are what every git run is given first: nothing the repository configures runs.
func (r *gitRun) flags() []string {
	return []string{"--no-pager", "--no-optional-locks",
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.untrackedCache=false",
		"-c", "log.showSignature=false", "-c", "core.quotePath=false"}
}

// env is git's environment, built from nothing, and the filter drivers' empty commands,
// which every git it runs inherits.
func (r *gitRun) env() []string {
	env := []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"}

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
// root's; nil when this process already is the owner; and false when it cannot be,
// a checkout root owns or one this process may not switch to.
func ownerOf(info os.FileInfo) (*syscall.Credential, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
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
