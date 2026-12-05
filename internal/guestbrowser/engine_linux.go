//go:build linux

package guestbrowser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/regularfile"
)

// The engine's bounds.
const (
	versionBound  = 30 * time.Second
	portFileBound = 10 * time.Second
	displayBound  = 10 * time.Second
	setupBound    = 10 * time.Second
	closeBound    = 20 * time.Second
	exitBound     = 30 * time.Second
	xvfbExitBound = 5 * time.Second
	// drainBound is how long a browser that ended is given for its pipe to say what it
	// last wrote, its answer to a close among it, before the connection is ended.
	drainBound = 5 * time.Second
	// killBound is how long a process killed is given to exit before its stop stops
	// waiting for it: one held in the kernel can outlast any signal.
	killBound = 5 * time.Second
	// reclaimTries and reclaimPause bound how long an engine waits for an earlier one's
	// leftovers to be removable before it refuses to serve.
	reclaimTries    = 5
	reclaimPause    = time.Second
	portFileName    = "DevToolsActivePort"
	launchPrefix    = "launch-"
	savedPrefix     = "saved-"
	partialSuffix   = ".partial"
	maxPortFile     = 512
	maxDisplayLine  = 16
	stateDirMode    = 0o711
	profileDirMode  = 0o700
	xauthorityMode  = 0o600
	savedPackMode   = 0o600
	verifyPageTitle = "billet"
)

// kept is a saved pack, answered again to a stop of its launch that asks again.
type kept struct {
	launch string
	path   string
	size   int64
}

// Engine runs one browser at a time and answers the control server.
//
// TWO LOCKS: op is held across a whole start or stop and only ever tried, so a second
// one answers busy at once; mu guards what a status, a proxy or a viewer reads, and is
// held for no longer than that read.
type Engine struct {
	cfg Config

	// marker and markerOwner are the barrier's proof: UniqueMarker and root. stateOwner
	// is who must own the state directory and every directory above it: root.
	marker      string
	markerOwner uint32
	// hardened is the proof Chrome's whole path was taken (HardenedMarker), owned as the
	// barrier's marker is.
	hardened   string
	stateOwner uint32
	// observedBy and exitedBy are the real tests' views: what a verification read, with
	// the Accept-Language header Chrome sent for it, and
	// a profile after its browser exited cleanly and before it is packed.
	observedBy func(version, observed, string)
	exitedBy   func(profile string)
	// accountEnded ends every process of the browser account and says none remains: an
	// error is one that would not end, or could not be told. A unit test stands in for
	// it, since its own account is no browser's.
	accountEnded func(uid uint32) error

	op       sync.Mutex
	kept     *kept
	pending  *browser
	launches int

	mu       sync.Mutex
	cur      *browser
	starting bool
	stopping bool
	unsaved  string
}

// NewEngine is an engine with cfg's defaults filled.
func NewEngine(cfg Config) *Engine {
	if cfg.PolicyDir == "" {
		cfg.PolicyDir = PolicyDir
	}

	if cfg.FontDirs == nil {
		cfg.FontDirs = FontDirs
	}

	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}

	return &Engine{cfg: cfg, marker: UniqueMarker, hardened: HardenedMarker, accountEnded: endAccount}
}

// browser is one launch.
type browser struct {
	id Identity
	// learn is a launch whose guest fields are read from its verification page (#1022).
	learn   bool
	uid     uint32
	gid     uint32
	launch  string
	dir     string
	profile string
	home    string
	chrome  *exec.Cmd
	xvfb    *exec.Cmd
	cdp     *cdpConn
	hub     *hub
	port    int
	path    string
	scripts []string
	cancel  context.CancelFunc
	exited  chan struct{}
	// closedClean is whether Chrome closed cleanly when it was stopped, and saveAsked
	// whether that stop asked for its profile, both kept for a stop asked again of a
	// launch whose cleanup could not be proved.
	closedClean bool
	saveAsked   bool
	lost        *atomic.Bool
	// xvfbExited and xvfbLost watch the display once its stop has begun.
	xvfbExited <-chan struct{}
	xvfbLost   *atomic.Bool
	// loops are the launch's own goroutines (the events loop, the hub's, each page's
	// preparation), joined before a stop answers.
	loops sync.WaitGroup

	attachMu sync.Mutex
	attached map[string]string
	ready    map[string]bool
	waiting  map[string]chan string
	// info is each attached target's latest address and title, as Chrome last said
	// them, which its page is published with once it is prepared.
	info map[string]targetInfo
	// order is each attached target's place, by when it attached.
	order    map[string]uint64
	attaches uint64
	// reaped is closed once the launch's Chrome is reaped, so nothing waits on a watch
	// that was lost.
	reaped     chan struct{}
	reapedOnce sync.Once
	// chromeWait and xvfbWait are a lost watch's recovery: the one wait on each process's
	// own handle, and its answer.
	chromeWait fallbackWait
	xvfbWait   fallbackWait
}

// child watches cmd's process without reaping it, and closes the returned channel once
// it has exited. UNREAPED, its pid and so its process group's id stay its own, so a
// signal to the group after it exits still reaches only what it started. A watch that
// failed proves nothing: the channel stays open and lost says so, and no group is
// signalled on the strength of a pid the engine cannot show is still its own.
func child(cmd *exec.Cmd) (<-chan struct{}, *atomic.Bool, <-chan struct{}) {
	done := make(chan struct{})
	lost := new(atomic.Bool)
	gone := make(chan struct{})

	go func() {
		var info unix.Siginfo

		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)

			switch {
			case err == nil:
				close(done)

				return
			case !errors.Is(err, unix.EINTR):
				lost.Store(true)
				close(gone)

				return
			}
		}
	}()

	return done, lost, gone
}

// within waits up to d for ch to close, and says whether it did.
func within(ch <-chan struct{}, d time.Duration) bool {
	wait := time.NewTimer(d)
	defer wait.Stop()

	select {
	case <-ch:
		return true
	case <-wait.C:
		return false
	}
}

// ioClass names what kind of failure err was, for a log line that must not carry a
// profile's path: an IndexedDB directory is named for the site that made it.
func ioClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "no space"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case errors.Is(err, syscall.EROFS):
		return "read-only"
	case errors.Is(err, ErrPackTooLarge):
		return "too large"
	case errors.Is(err, ErrPackInvalid):
		return "not a profile pack can hold"
	default:
		return "other"
	}
}

// account is the browser account's uid and gid: 32-bit, not root, and not the invalid
// id, read so no larger number can narrow to root.
func (e *Engine) account() (uint32, uint32, error) {
	u, err := user.Lookup(e.cfg.User)
	if err != nil {
		return 0, 0, err
	}

	return parseIDs(u.Uid, u.Gid)
}

// parseIDs reads an account's uid and gid as 32-bit numbers, refusing root's and the
// invalid id's.
func parseIDs(uidText, gidText string) (uint32, uint32, error) {
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	gid, err := strconv.ParseUint(gidText, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	if uid == 0 || gid == 0 || uid == math.MaxUint32 || gid == math.MaxUint32 {
		return 0, 0, errors.New("guestbrowser: the browser account is root or not a valid id")
	}

	return uint32(uid), uint32(gid), nil
}

// executable answers whether path is a regular file someone may run: false for one
// absent, an error for one whose answer could not be read.
// errUntrustedPath is a program's path that some account but root (or the engine's owner,
// in tests) owns or may change: the engine never runs it, whatever is asked again.
var errUntrustedPath = errors.New("guestbrowser: the program's path is not root's alone")

func executable(path string, owner uint32) (bool, error) {
	// THE FILE CHECKED IS THE FILE RUN: a bare name is found through PATH and a relative
	// one from the launch's own directory, neither what is checked here.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false, errors.New("guestbrowser: " + path + " is not an absolute, clean path")
	}

	resolved, steps, err := walkPath(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	// AND NO ONE BUT ROOT CAN CHANGE WHAT IT IS: every directory and link the path passes
	// through, and the program, root's (or the engine's owner's, in tests) and written by
	// no other account; a world-writable directory with its sticky bit may be passed, as
	// no one may replace another's names in it. The path the launch runs then leads to
	// this file whenever it is run.
	for _, step := range steps {
		st, ok := step.info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && st.Uid != owner) {
			return false, fmt.Errorf("%w: %s passes through a name another account owns", errUntrustedPath, path)
		}

		if step.info.Mode()&fs.ModeSymlink == 0 && step.info.Mode().Perm()&0o022 != 0 &&
			(!step.info.IsDir() || step.info.Mode()&fs.ModeSticky == 0) {
			return false, fmt.Errorf("%w: %s passes through a name another account may write", errUntrustedPath,
				path)
		}
	}

	info := steps[len(steps)-1].info

	// AND THE PATH ITSELF LEADS THERE, as exec will open it.
	opened, err := os.Stat(path)
	if err != nil || !os.SameFile(opened, info) {
		return false, errors.New("guestbrowser: " + path + " does not lead where it was resolved")
	}

	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return false, nil
	}

	// A PROGRAM THAT GRANTS ITSELF MORE, by a set-ID bit or a file capability, would run as
	// more than the account its credentials name: the kernel applies either at exec,
	// after the engine has dropped to the account.
	if info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return false, fmt.Errorf("%w: %s is set-ID", errUntrustedPath, path)
	}

	if _, err := unix.Getxattr(resolved, "security.capability", nil); !errors.Is(err, unix.ENODATA) {
		if err == nil {
			return false, fmt.Errorf("%w: %s carries file capabilities", errUntrustedPath, path)
		}

		if !errors.Is(err, unix.ENOTSUP) {
			return false, err
		}
	}

	return true, nil
}

// passable answers whether the account uid:gid may search every directory from / to
// dir, and, with file, read file there: the permission bits of the class the kernel
// would judge it by, owner, group or other, never a laxer class's.
func passable(dir, file string, uid, gid uint32) error {
	allowed := func(info fs.FileInfo, bit fs.FileMode) bool { return permits(info, uid, gid, bit) }

	if !filepath.IsAbs(dir) {
		return errors.New("guestbrowser: " + dir + " is not absolute")
	}

	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}

		if !info.IsDir() || !allowed(info, 0o001) {
			return errors.New("guestbrowser: the browser account cannot pass " + p)
		}

		// A FILE THERE IS FOUND BY LISTING ITS DIRECTORY, as Chrome finds its policies.
		if p == filepath.Clean(dir) && file != "" && !allowed(info, 0o004) {
			return errors.New("guestbrowser: the browser account cannot list " + p)
		}

		if p == "/" {
			break
		}
	}

	if file == "" {
		return nil
	}

	info, err := os.Lstat(filepath.Join(dir, file))
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || !allowed(info, 0o004) {
		return errors.New("guestbrowser: the browser account cannot read " + file)
	}

	return nil
}

// Status is what the engine is doing.
func (e *Engine) Status() Report {
	e.mu.Lock()
	defer e.mu.Unlock()

	switch {
	case e.starting:
		return Report{State: StateStarting}
	case e.cur == nil && e.unsaved != "":
		return Report{State: StateUnsaved, Launch: e.unsaved}
	case e.cur == nil:
		return Report{State: StateIdle}
	case e.stopping:
		return Report{State: StateStopping, Launch: e.cur.launch}
	}

	select {
	case <-e.cur.exited:
		return Report{State: StateExited, Launch: e.cur.launch}
	default:
		return Report{State: StateRunning, Launch: e.cur.launch}
	}
}

// Start launches from id, restoring pack first when it is not nil; with learn, the
// guest fields are read from the verification page rather than held to id's.
func (e *Engine) Start(ctx context.Context, id Identity, learn bool, pack io.Reader) (Started, error) {
	if !e.op.TryLock() {
		return Started{}, ErrBusy
	}
	defer e.op.Unlock()

	e.mu.Lock()
	busy := e.cur != nil
	e.starting = !busy
	e.mu.Unlock()

	if busy {
		return Started{}, ErrBusy
	}

	defer func() {
		e.mu.Lock()
		e.starting = false
		e.mu.Unlock()
	}()

	// NOTHING STARTS BEFORE THE BARRIER: nothing of the pack is unpacked and nothing run.
	if err := proveUnique(e.marker, e.markerOwner); err != nil {
		return Started{}, err
	}

	b, add, err := e.admit(id, learn)
	if err != nil {
		return Started{}, err
	}

	if err := e.prepare(b, pack); err != nil {
		return Started{}, err
	}

	b.scripts = add.DocumentScripts

	started, err := e.launch(ctx, b, add)
	if err != nil {
		// A LAUNCH THAT FAILED IS REMOVED ONLY ONCE NOTHING OF IT RUNS. One whose processes
		// could not be proved ended is kept, its handles with it, for the next start to end
		// before it starts anything: a launch forgotten could not be reaped.
		if !e.stopProcesses(b) {
			b.closedClean, b.saveAsked = false, false
			e.keepPending(b)
			e.cfg.Log.Warn("a launch that failed could not be proved ended, so it is kept")

			return Started{}, ErrInternal
		}

		e.removeDir(b)

		return Started{}, err
	}

	e.mu.Lock()
	e.cur = b
	e.mu.Unlock()

	e.cfg.Log.Info("a browser started")

	return started, nil
}

// admit checks everything a launch needs before anything is made for it, and answers
// the launch to make. A launch that learns names no guest field, and takes the guest's
// fonts as the engine reads them.
func (e *Engine) admit(id Identity, learn bool) (*browser, Addition, error) {
	validate := id.Validate
	if learn {
		validate = id.ValidateChosen
	}

	if err := validate(); err != nil {
		return nil, Addition{}, err
	}

	// NO CHROME WHOSE WHOLE PATH WAS NOT TAKEN: the program's own path may be root's while
	// a library beside it is not, which the check below never reads (#1022). The proof names
	// the Chrome it took, and a proof that could not be read is could-not-tell.
	switch taken, err := pathTaken(e.hardened, e.markerOwner, e.cfg.Chrome); {
	case err != nil:
		e.cfg.Log.Warn("could not read whether Chrome's path was taken", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	case !taken:
		e.cfg.Log.Warn("Chrome's path was not taken, so it is not run")

		return nil, Addition{}, ErrChromeAbsent
	}

	switch ok, err := executable(e.cfg.Chrome, e.stateOwner); {
	case errors.Is(err, errUntrustedPath):
		// A CHROME ANOTHER ACCOUNT COULD CHANGE IS NO CHROME THE ENGINE RUNS, and asking
		// again changes nothing: said as absent, so its node ends the fork rather than
		// ask again for ever (#1022).
		e.cfg.Log.Warn("Chrome's path is one another account may change, so it is not run")

		return nil, Addition{}, ErrChromeAbsent
	case err != nil:
		e.cfg.Log.Warn("could not tell whether Chrome is installed", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	case !ok:
		return nil, Addition{}, ErrChromeAbsent
	}

	if id.Mode == ModeHeadful {
		if ok, err := executable(e.cfg.Xvfb, e.stateOwner); err != nil || !ok {
			return nil, Addition{}, ErrStartFailed
		}
	}

	uid, gid, err := e.account()
	if err != nil {
		e.cfg.Log.Warn("could not find the browser account", "error", err)

		return nil, Addition{}, ErrStartFailed
	}

	fonts, err := FontDigest(e.cfg.FontDirs)
	if err != nil {
		e.cfg.Log.Warn("could not read the guest's fonts", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	}

	switch {
	case learn:
		id.Fonts = fonts
	case fonts != id.Fonts:
		return nil, Addition{}, &Error{Code: CodeIdentityMismatch, Field: "fonts"}
	}

	var add Addition

	if e.cfg.Hook != nil {
		// A COPY OF ITS OWN: what the hook does to it is never what is applied or verified.
		if add, err = e.cfg.Hook.Launch(id.clone()); err != nil {
			return nil, Addition{}, ErrStartFailed
		}

		// AND WHAT IT ANSWERS IS COPIED before it is checked, so what is checked is what
		// is used, whatever the hook does with its own slices after.
		add = Addition{Args: slices.Clone(add.Args), Env: slices.Clone(add.Env),
			DocumentScripts: slices.Clone(add.DocumentScripts)}

		if err := checkAddition(add); err != nil {
			return nil, Addition{}, err
		}
	}

	if err := installPolicy(e.cfg.PolicyDir, e.stateOwner, uid, gid); err != nil {
		e.cfg.Log.Warn("could not install the browser policy", "error", err)

		return nil, Addition{}, ErrInternal
	}

	// A POLICY CHROME CANNOT READ IS NO POLICY: read as Chrome's account would.
	if err := passable(e.cfg.PolicyDir, policyFile, uid, gid); err != nil {
		e.cfg.Log.Warn("the browser account cannot read the browser policy", "error", err)

		return nil, Addition{}, ErrInternal
	}

	launch, err := newLaunch()
	if err != nil {
		return nil, Addition{}, ErrInternal
	}

	// A NEW LAUNCH ENDS THE LAST ONE'S KEPT PACK, which a stop of this launch could not
	// name; a profile kept for a stop asked again goes only once the account is proved
	// empty, in prepare.
	e.dropKept()

	return &browser{id: id, learn: learn, uid: uid, gid: gid, launch: launch, exited: make(chan struct{}),
		reaped: make(chan struct{}), attached: map[string]string{}, ready: map[string]bool{},
		waiting: map[string]chan string{}, info: map[string]targetInfo{}, order: map[string]uint64{}}, add, nil
}

// prepare makes the launch's directory, its profile and a home of its own, and restores
// pack into the profile.
func (e *Engine) prepare(b *browser, pack io.Reader) error {
	uid, gid := b.uid, b.gid

	if err := e.stateDir(); err != nil {
		e.cfg.Log.Warn("the browser state directory is not one the engine trusts", "error", err)

		return ErrInternal
	}

	if err := passable(e.cfg.State, "", uid, gid); err != nil {
		e.cfg.Log.Warn("the browser account cannot reach the browser state directory", "error", err)

		return ErrInternal
	}

	// NOTHING OF AN EARLIER LAUNCH RUNS ON BESIDE THIS ONE, as the same account, and only
	// then does a profile the last launch kept go: nothing is removed while a process of
	// the account may still be writing it.
	if err := e.accountEnded(uid); err != nil {
		e.cfg.Log.Warn("a process of the browser account is still running, so none starts", "error", err)

		return ErrInternal
	}

	// A KEPT LAUNCH GOES ONLY ONCE ITS OWN PROCESSES ARE PROVED ENDED, by its own handles
	// and its own account, whatever the account is now.
	if e.pending != nil && !e.processesEnded(e.pending) {
		return ErrInternal
	}

	e.dropPending()

	// NOTHING OF AN EARLIER LAUNCH IS LEFT FOR THIS ONE TO FIND: its Chrome runs as the
	// same account, and a profile that outlived its launch would be in reach.
	if err := e.sweep(); err != nil {
		e.cfg.Log.Warn("an earlier launch could not be removed, so none starts", "error", ioClass(err))

		return ErrInternal
	}

	e.launches++
	b.dir = filepath.Join(e.cfg.State, launchPrefix+strconv.Itoa(e.launches))
	b.profile = filepath.Join(b.dir, "profile")
	b.home = filepath.Join(b.dir, "home")

	// ITS MODE IS SET, not left to the umask: the account must pass it.
	if err := os.Mkdir(b.dir, stateDirMode); err != nil || os.Chmod(b.dir, stateDirMode) != nil {
		e.cfg.Log.Warn("could not make a launch directory", "error", ioClass(err))

		return ErrInternal
	}

	// A HOME OF THE LAUNCH'S OWN, so nothing a session wrote there (a font, a font
	// configuration, a cache) reaches the next.
	for _, d := range []string{b.profile, b.home} {
		if err := os.Mkdir(d, profileDirMode); err != nil || os.Chown(d, int(uid), int(gid)) != nil {
			e.removeDir(b)

			return ErrInternal
		}
	}

	if pack == nil {
		return nil
	}

	root, err := os.OpenRoot(b.profile)
	if err != nil {
		e.removeDir(b)

		return ErrInternal
	}

	err = Unpack(pack, root, int(uid), int(gid))
	_ = root.Close()

	if err != nil {
		e.cfg.Log.Info("a profile pack was refused", "error", ioClass(err))
		e.removeDir(b)

		return packErr(err)
	}

	return nil
}

// launch starts the display and Chrome, prepares every page, and verifies the identity.
func (e *Engine) launch(ctx context.Context, b *browser, add Addition) (Started, error) {
	// THE ACCOUNT THE LAUNCH WAS PREPARED FOR, not looked up again: what owns its profile
	// and what a stop ends is what runs.
	cred := &syscall.Credential{Uid: b.uid, Gid: b.gid, Groups: []uint32{}}

	var (
		display, xauth string
		err            error
	)

	if b.id.Mode == ModeHeadful {
		if display, xauth, err = e.startDisplay(ctx, b, cred); err != nil {
			e.cfg.Log.Warn("could not start the virtual display", "error", err)

			return Started{}, ErrStartFailed
		}
	}

	if err := e.startChrome(ctx, b, add, cred, display, xauth); err != nil {
		e.cfg.Log.Warn("could not start the browser", "error", err)

		return Started{}, ErrStartFailed
	}

	loops, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b.cancel = cancel
	b.hub = newHub(b.cdp, e.cfg.Log)

	b.watchCommits()

	b.loops.Go(func() { b.hub.run(loops) })
	b.loops.Go(func() { e.events(loops, b) })

	// A BROWSER THAT ENDS ON ITS OWN ENDS ITS VIEWERS and its loops; the stop that
	// follows reaps it. ITS PIPE IS READ TO ITS END FIRST: what Chrome wrote before it
	// exited, its answer to a close among it, is still in the pipe, and a connection
	// closed under it would lose that answer and call a clean exit unclean.
	b.loops.Go(func() {
		select {
		case <-b.exited:
			b.hub.close()

			if !within(b.cdp.Done(), drainBound) {
				_ = b.cdp.Close()
			}

			cancel()
		case <-loops.Done():
		}
	})

	var v version

	vctx, vcancel := context.WithTimeout(ctx, versionBound)
	defer vcancel()

	if err := b.cdp.Call(vctx, "", "Browser.getVersion", nil, &v); err != nil {
		e.cfg.Log.Warn("the browser did not answer", "error", err)

		return Started{}, ErrStartFailed
	}

	if err := e.readPortFile(vctx, b); err != nil {
		e.cfg.Log.Warn("the browser did not say where DevTools is", "error", ioClass(err))

		return Started{}, ErrStartFailed
	}

	if err := b.cdp.Call(vctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil); err != nil {
		return Started{}, ErrStartFailed
	}

	if err := b.cdp.Call(vctx, "", "Target.setAutoAttach", map[string]any{"autoAttach": true,
		"waitForDebuggerOnStart": true, "flatten": true, "filter": []map[string]any{{"type": "page"}}}, nil); err != nil {
		return Started{}, ErrStartFailed
	}

	verified, field, err := e.verify(ctx, b, v)
	if err != nil {
		e.cfg.Log.Warn("the identity could not be read from a page", "error", err)

		return Started{}, ErrStartFailed
	}

	if field != "" {
		return Started{}, &Error{Code: CodeIdentityMismatch, Field: field}
	}

	return Started{Product: v.Product, Launch: b.launch, Identity: verified}, nil
}

// startDisplay starts Xvfb as the account on a display it chooses, admitting only the
// holder of the cookie, and answers its DISPLAY and the cookie's file.
func (e *Engine) startDisplay(ctx context.Context, b *browser, cred *syscall.Credential) (string, string, error) {
	cookie, err := xauthority()
	if err != nil {
		return "", "", err
	}

	xauth := filepath.Join(b.dir, "Xauthority")

	if err := os.WriteFile(xauth, cookie, xauthorityMode); err != nil {
		return "", "", err
	}

	if err := os.Chown(xauth, int(cred.Uid), int(cred.Gid)); err != nil {
		return "", "", err
	}

	r, w, err := os.Pipe()
	if err != nil {
		return "", "", err
	}
	defer r.Close()

	size := b.id.displaySize()

	// ITS LIFE IS THE LAUNCH'S, not the request's that started it: teardown ends it.
	//nolint:gosec // G204: the configured Xvfb, with the engine's own arguments
	cmd := exec.CommandContext(context.WithoutCancel(ctx), e.cfg.Xvfb, "-displayfd", "3", "-auth", xauth,
		"-nolisten", "tcp", "-screen", "0", strconv.Itoa(size.Width)+"x"+strconv.Itoa(size.Height)+"x24")
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + b.home}
	cmd.Dir = b.home
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true, Pdeathsig: syscall.SIGKILL}

	err = cmd.Start()
	_ = w.Close()

	if err != nil {
		return "", "", err
	}

	b.xvfb = cmd

	line := make(chan string, 1)

	go func() {
		s, err := bufio.NewReader(io.LimitReader(r, maxDisplayLine)).ReadString('\n')
		if err != nil {
			s = ""
		}

		line <- s
	}()

	wait := time.NewTimer(displayBound)
	defer wait.Stop()

	select {
	case s := <-line:
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 0 {
			return "", "", errors.New("guestbrowser: the display did not say which it is")
		}

		return ":" + strconv.Itoa(n), xauth, nil
	case <-wait.C:
		return "", "", errors.New("guestbrowser: the display did not start in time")
	}
}

// startChrome starts Chrome as the account, in the launch's own home, with its CDP pipe
// on fds 3 and 4.
func (e *Engine) startChrome(ctx context.Context, b *browser, add Addition, cred *syscall.Credential, display,
	xauth string,
) error {
	toChrome, ours, err := os.Pipe()
	if err != nil {
		return err
	}

	theirs, fromChrome, err := os.Pipe()
	if err != nil {
		_ = toChrome.Close()
		_ = ours.Close()

		return err
	}

	args := append(b.id.chromeArgs(b.profile), add.Args...)
	args = append(args, "about:blank")

	// ITS LIFE IS THE LAUNCH'S, not the request's that started it: a stop ends it.
	//nolint:gosec // G204: the configured Chrome, with the engine's own arguments and the hook's checked ones
	cmd := exec.CommandContext(context.WithoutCancel(ctx), e.cfg.Chrome, args...)
	cmd.Env = append(b.id.chromeEnv(b.home, display, xauth), add.Env...)
	cmd.Dir = b.home
	cmd.ExtraFiles = []*os.File{toChrome, fromChrome}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true, Pdeathsig: syscall.SIGKILL}

	err = cmd.Start()
	_ = toChrome.Close()
	_ = fromChrome.Close()

	if err != nil {
		_ = ours.Close()
		_ = theirs.Close()

		return err
	}

	b.chrome = cmd
	b.cdp = newCDP(theirs, ours)

	exited, lost, watchLost := child(cmd)
	b.lost = lost

	go b.observe(exited, watchLost)

	return nil
}

// readPortFile reads Chrome's DevToolsActivePort, which names its loopback port and the
// browser target's path, once Chrome has written it.
func (e *Engine) readPortFile(ctx context.Context, b *browser) error {
	ctx, cancel := context.WithTimeout(ctx, portFileBound)
	defer cancel()

	for {
		data, err := regularfile.ReadFile(filepath.Join(b.profile, portFileName), maxPortFile,
			regularfile.Options{NoFollow: true})
		if err == nil {
			port, path, ok := parsePortFile(string(data))
			if ok {
				b.port, b.path = port, path

				return nil
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		wait := time.NewTimer(verifyPoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			return ctx.Err()
		case <-wait.C:
		}
	}
}

// parsePortFile reads "port\npath\n".
func parsePortFile(s string) (int, string, bool) {
	portText, rest, ok := strings.Cut(s, "\n")
	if !ok {
		return 0, "", false
	}

	port, err := strconv.Atoi(portText)
	path := strings.TrimSuffix(rest, "\n")

	return port, path, err == nil && port > 0 && port < 65536 && validBrowserPath(path)
}

// targetInfo is the parts of a TargetInfo the engine reads.
type targetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Title    string `json:"title"`
}

// clipped is t with its address and title clipped as the live view shows them, so a
// page's text is held at its bound wherever it is kept.
func (t targetInfo) clipped() targetInfo {
	t.URL, t.Title = clip(t.URL), clip(t.Title)

	return t
}

// events handles the browser's events until its connection ends. What a page's
// lifetime is (attached, gone) is recorded here, in the order Chrome said it, so a
// page's preparation, which runs apart, never publishes a page already gone.
func (e *Engine) events(ctx context.Context, b *browser) {
	// THE FRAMES' ACKNOWLEDGEMENTS THIS LOOP STARTED END BEFORE IT DOES: it alone adds
	// them, so it alone waits for them.
	defer b.hub.acks.Wait()

	for ev := range b.cdp.Events() {
		switch ev.Method {
		case "Target.attachedToTarget":
			var p struct {
				SessionID  string     `json:"sessionId"`
				TargetInfo targetInfo `json:"targetInfo"`
				Waiting    bool       `json:"waitingForDebugger"`
			}

			if json.Unmarshal(ev.Params, &p) != nil || p.SessionID == "" || p.TargetInfo.TargetID == "" {
				continue
			}

			b.attachMu.Lock()
			b.attaches++
			b.attached[p.TargetInfo.TargetID] = p.SessionID
			b.info[p.TargetInfo.TargetID] = p.TargetInfo.clipped()
			b.order[p.TargetInfo.TargetID] = b.attaches
			b.attachMu.Unlock()

			// NOTHING NEW ONCE THE LAUNCH IS ENDING: its loops are being joined.
			if ctx.Err() != nil {
				continue
			}

			b.loops.Go(func() { e.setupPage(ctx, b, p.SessionID, p.TargetInfo, p.Waiting) })
		case "Target.detachedFromTarget":
			var p struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.SessionID != "" {
				b.forget("", p.SessionID)
			}
		case "Target.targetDestroyed":
			var p struct {
				TargetID string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.TargetID != "" {
				b.forget(p.TargetID, "")
			}
		case "Target.targetInfoChanged":
			var p struct {
				TargetInfo targetInfo `json:"targetInfo"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
				b.changed(p.TargetInfo)
			}
		case "Page.screencastFrame":
			b.hub.onFrame(ctx, ev.Session, ev.Params, ev.Doc)
		}
	}
}

// changed is a target's new address or title: kept for its page's publishing, and told
// to the live view, in one step under attachMu, so a page published at the same time is
// published with it.
func (b *browser) changed(info targetInfo) {
	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if _, ok := b.attached[info.TargetID]; ok {
		b.info[info.TargetID] = info.clipped()
	}

	b.hub.updatePage(info.TargetID, info.URL, info.Title)
}

// observe tells the launch its Chrome exited, by its watch or, once that is lost, by the
// wait on Chrome's own handle, whenever that answers: a Chrome that exits by itself is
// never left reported running. A reap the launch made first ends it.
func (b *browser) observe(exited, watchLost <-chan struct{}) {
	select {
	case <-exited:
		close(b.exited)
	case <-watchLost:
		<-b.chromeWait.start(b.chrome, b.reap)

		// TOLD ONLY ON A STATUS: a wait that failed proved no exit.
		if reaped, _ := b.chromeWait.result(); reaped { //nolint:errcheck // only whether it was reaped is told
			close(b.exited)
		}
	case <-b.reaped:
	}
}

// watchCommits makes a commit of a page's main frame a new document, whatever its
// address, from the moment the reader reads it: input for the last document is dropped
// from then, not from when the events loop reaches it.
//
// A FRAME IS STAMPED WITH ITS DOCUMENT AS IT IS READ, too: read before a commit, it is the
// last document's pixels, whenever the events loop reaches it.
func (b *browser) watchCommits() {
	b.cdp.tellOnRead(func(ev *cdpEvent) {
		if ev.Method == "Page.screencastFrame" {
			ev.Doc = b.hub.docOf(ev.Session)

			return
		}

		if ev.Method != "Page.frameNavigated" || ev.Session == "" {
			return
		}

		var p struct {
			Frame struct {
				ParentID string `json:"parentId"`
			} `json:"frame"`
		}

		if json.Unmarshal(ev.Params, &p) == nil && p.Frame.ParentID == "" {
			b.hub.navigated(ev.Session)
		}
	})
}

// reap says the launch's Chrome is reaped, once however often it is said: a wait that
// failed leaves the process unreaped to exec, and a second stop waits again.
func (b *browser) reap() { b.reapedOnce.Do(func() { close(b.reaped) }) }

// forget is a page gone, by its target or by its session: its records go with it, and
// it leaves the live view in the same step, under attachMu, so a preparation finishing
// at the same time can never add it back.
func (b *browser) forget(target, session string) {
	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if target == "" {
		for t, s := range b.attached {
			if s == session {
				target = t
			}
		}
	}

	if s, ok := b.attached[target]; ok && (session == "" || s == session) {
		delete(b.attached, target)
		delete(b.ready, target)
		delete(b.info, target)
		delete(b.order, target)
	}

	if session != "" {
		b.hub.removePage(session, "")
	} else {
		b.hub.removePage("", target)
	}
}

// pageStep is one command a page is given before it runs.
type pageStep struct {
	method string
	params any
}

// setupPage gives an attached page what every page gets before it runs: its page
// events, which a screencast needs, the hook's scripts and a compact device's
// emulation, and then lets it run. A page any of that failed for is closed rather than
// let run with less than the identity, and is never shown to a viewer.
func (e *Engine) setupPage(ctx context.Context, b *browser, session string, info targetInfo, waiting bool) {
	steps := []pageStep{{"Page.enable", nil}}

	for _, s := range b.scripts {
		steps = append(steps, pageStep{"Page.addScriptToEvaluateOnNewDocument",
			map[string]any{"source": s, "runImmediately": true}})
	}

	if em := b.id.emulated(); em != nil {
		steps = append(steps,
			pageStep{"Emulation.setDeviceMetricsOverride", map[string]any{"width": em.viewport.Width,
				"height": em.viewport.Height, "deviceScaleFactor": em.scale, "mobile": false,
				"screenWidth": em.screen.Width, "screenHeight": em.screen.Height}},
			pageStep{"Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": em.touch}},
		)
	}

	prepared := true

	sctx, cancel := context.WithTimeout(ctx, setupBound)

	for _, s := range steps {
		if err := b.cdp.Call(sctx, session, s.method, s.params, nil); err != nil {
			prepared = false

			break
		}
	}

	cancel()

	// A FRESH BOUND for what follows, whatever the steps took of theirs.
	rctx, rcancel := context.WithTimeout(ctx, setupBound)
	defer rcancel()

	if prepared && waiting {
		prepared = b.cdp.Call(rctx, session, "Runtime.runIfWaitingForDebugger", nil, nil) == nil
	}

	if !prepared {
		e.unprepared(ctx, b, session, info.TargetID)

		return
	}

	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if b.attached[info.TargetID] != session {
		return
	}

	b.ready[info.TargetID] = true

	if ch, ok := b.waiting[info.TargetID]; ok {
		ch <- session
		delete(b.waiting, info.TargetID)
	}

	// PUBLISHED AS CHROME LAST SAID IT IS, not as it was when it attached, and in its
	// place by when it attached, not when its preparation ended.
	latest := b.info[info.TargetID]
	b.hub.addPageAt(b.order[info.TargetID], session, info.TargetID, latest.URL, latest.Title)
}

// unprepared ends a page that could not be prepared. A page that might run without its
// identity is closed; one already gone, as a page closed while it was being prepared
// is, needs nothing; and one that can be neither closed nor shown gone ends its
// browser, since nothing runs with less than it was promised. Each step has a bound of
// its own, whatever the preparation spent of its.
func (e *Engine) unprepared(ctx context.Context, b *browser, session, target string) {
	// A BROWSER ENDING, OR A PAGE ALREADY GONE, IS NOTHING TO END: the preparation
	// failed because it went.
	b.attachMu.Lock()
	current := b.attached[target] == session
	b.attachMu.Unlock()

	select {
	case <-b.cdp.Done():
		return
	default:
	}

	if ctx.Err() != nil || !current {
		return
	}

	if callBoundedErr(ctx, b.cdp, "", "Target.closeTarget", map[string]any{"targetId": target}, setupBound) == nil {
		e.cfg.Log.Info("a page could not be prepared, so it was closed")

		return
	}

	var targets struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}

	if callResult(ctx, b.cdp, "", "Target.getTargets", nil, &targets) == nil &&
		!slices.ContainsFunc(targets.TargetInfos, func(t targetInfo) bool { return t.TargetID == target }) {
		e.cfg.Log.Info("a page closed while it was being prepared")

		return
	}

	e.cfg.Log.Warn("a page could not be prepared or closed, so its browser was ended")

	_ = b.cdp.Close()
}

// sessionFor waits for target's session, once its page is prepared.
func (b *browser) sessionFor(ctx context.Context, target string) (string, error) {
	b.attachMu.Lock()

	if b.ready[target] {
		s := b.attached[target]
		b.attachMu.Unlock()

		return s, nil
	}

	ch := make(chan string, 1)
	b.waiting[target] = ch
	b.attachMu.Unlock()

	select {
	case s := <-ch:
		return s, nil
	case <-ctx.Done():
		b.attachMu.Lock()
		delete(b.waiting, target)
		b.attachMu.Unlock()

		return "", ctx.Err()
	}
}

// verify opens the engine's own page on the guest's loopback and reads the identity
// back from it and from the request Chrome sent for it, answering the identity it held
// the launch to and the first field that differs. A launch that learns is held to its
// own identity with the guest fields as Chrome and the page reported them, which must
// be ones an identity may pin: a value Validate refuses is that field's mismatch.
func (e *Engine) verify(ctx context.Context, b *browser, v version) (Identity, string, error) {
	ctx, cancel := context.WithTimeout(ctx, verifyBound)
	defer cancel()

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return Identity{}, "", err
	}

	// A PATH OF THE VERIFICATION'S OWN, so the header compared is the one Chrome sent for
	// this page, and only the first.
	token, err := newLaunch()
	if err != nil {
		_ = l.Close()

		return Identity{}, "", err
	}

	pagePath := "/" + token

	var (
		headerMu sync.Mutex
		header   *string
	)

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == pagePath {
				headerMu.Lock()
				if header == nil {
					h := r.Header.Get("Accept-Language")
					header = &h
				}
				headerMu.Unlock()
			}

			w.Header().Set("Content-Type", "text/html; charset=utf-8")

			if _, err := io.WriteString(w, "<!doctype html><title>"+verifyPageTitle+"</title>"); err != nil {
				return
			}
		}),
		ReadHeaderTimeout: cdpHeaderBound,
	}

	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			e.cfg.Log.Info("the verification page stopped serving", "error", err)
		}
	}()
	defer srv.Close()

	url := "http://" + l.Addr().String() + pagePath

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": url}, &created); err != nil {
		return Identity{}, "", err
	}

	defer callBounded(context.WithoutCancel(ctx), b.cdp, "", "Target.closeTarget",
		map[string]any{"targetId": created.TargetID})

	session, err := b.sessionFor(ctx, created.TargetID)
	if err != nil {
		return Identity{}, "", err
	}

	if err := awaitReady(ctx, b.cdp, session, url); err != nil {
		return Identity{}, "", err
	}

	var o observed
	if err := evaluate(ctx, b.cdp, session, observeScript, &o); err != nil {
		return Identity{}, "", err
	}

	headerMu.Lock()
	defer headerMu.Unlock()

	if e.observedBy != nil {
		sent := ""
		if header != nil {
			sent = *header
		}

		e.observedBy(v, o, sent)
	}

	// WHAT A LAUNCH THAT LEARNS IS HELD TO is its own identity with the guest's fields
	// as this one reading reported them: never read twice, so the verification below is
	// of the same values the answer carries.
	want := b.id
	if b.learn {
		want = b.id.learned(v, o, b.id.Fonts)

		if err := want.Validate(); err != nil {
			e, ok := errors.AsType[*Error](err)
			if !ok {
				return Identity{}, "", err
			}

			return Identity{}, e.Field, nil
		}
	}

	if field := want.mismatch(v, o); field != "" {
		return Identity{}, field, nil
	}

	if header == nil || *header != acceptLanguage(want.Languages) {
		return Identity{}, "languages", nil
	}

	return want, "", nil
}

// Probe opens p's URL in a page of launch's running browser and answers whether its
// profile is signed in (#1032). It holds the engine's operation for its length, so a stop
// asked meanwhile is answered busy and asked again, and never ends the browser under it.
func (e *Engine) Probe(ctx context.Context, launch string, p Probe) (ProbeAnswer, error) {
	if !e.op.TryLock() {
		return ProbeAnswer{}, ErrBusy
	}
	defer e.op.Unlock()

	e.mu.Lock()
	b, stopping := e.cur, e.stopping
	e.mu.Unlock()

	if b == nil || b.launch != launch || stopping {
		return ProbeAnswer{}, ErrNotRunning
	}

	select {
	case <-b.exited:
		return ProbeAnswer{}, ErrNotRunning
	default:
	}

	return runProbe(ctx, b.cdp, b.sessionFor, p), nil
}

// Stop ends launch's browser and, if save, packs its profile.
func (e *Engine) Stop(ctx context.Context, launch string, save bool) (*Saved, error) {
	if !e.op.TryLock() {
		return nil, ErrBusy
	}
	defer e.op.Unlock()

	e.mu.Lock()
	b := e.cur

	if b != nil && b.launch == launch {
		e.stopping = true
	}
	e.mu.Unlock()

	switch {
	case b != nil && b.launch == launch:
		return e.stopRunning(ctx, b, save)
	case e.pending != nil && e.pending.launch == launch:
		return e.retryPending(save)
	case e.kept != nil && e.kept.launch == launch:
		// A KEPT PACK IS A SAVE THE FIRST STOP ASKED FOR: a stop asked again without one is
		// not the same stop, and the pack, the node's only copy, stays.
		if !save {
			return nil, ErrRequestInvalid
		}

		return e.openKept()
	default:
		return nil, ErrNotRunning
	}
}

// stopRunning ends the running browser b and, if save, packs its profile; a pack that
// could not be made leaves the profile, cleanly closed, for a save asked again.
func (e *Engine) stopRunning(ctx context.Context, b *browser, save bool) (*Saved, error) {
	defer func() {
		e.mu.Lock()
		e.cur = nil
		e.stopping = false
		e.mu.Unlock()
	}()

	clean := e.end(ctx, b)
	b.closedClean, b.saveAsked = clean, save

	// NOTHING IS PACKED OR REMOVED UNTIL NOTHING OF THE LAUNCH RUNS: a helper of Chrome's
	// still running could be writing the profile. One that could not be proved gone keeps
	// the profile and the launch, and a stop of it asked again tries again; a clean
	// profile is never lost to a cleanup that could not tell.
	if !e.stopProcesses(b) {
		e.keepPending(b)
		e.cfg.Log.Warn("a browser stopped but its account could not be proved empty, so its profile is kept")

		return nil, ErrInternal
	}

	if !save {
		e.removeDir(b)
		e.cfg.Log.Info("a browser stopped")

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
	}

	if !clean {
		e.removeDir(b)
		e.cfg.Log.Info("a browser stopped uncleanly, so its profile is not saved")

		return nil, ErrUncleanExit
	}

	if e.exitedBy != nil {
		e.exitedBy(b.profile)
	}

	if err := e.save(b); err != nil {
		e.keepPending(b)

		return nil, err
	}

	e.removeDir(b)
	e.cfg.Log.Info("a browser stopped and its profile was packed")

	return e.openKept()
}

// retryPending is a stop of the launch whose profile is kept, after a save that failed
// or a cleanup that could not be proved: once nothing of the account runs, packed now,
// or discarded without a save, or refused as unclean if Chrome did not close cleanly.
func (e *Engine) retryPending(save bool) (*Saved, error) {
	b := e.pending

	// THE STOP ASKED AGAIN ASKS WHAT THE FIRST ASKED: a discard is never made a save, nor
	// a save a discard, by a node that lost its first answer.
	if save != b.saveAsked {
		return nil, ErrRequestInvalid
	}

	if !e.processesEnded(b) {
		e.cfg.Log.Warn("the launch's processes could still not be proved ended")

		return nil, ErrInternal
	}

	if !save {
		e.dropPending()

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
	}

	if !b.closedClean {
		e.dropPending()

		return nil, ErrUncleanExit
	}

	if err := e.save(b); err != nil {
		return nil, err
	}

	e.dropPending()
	e.cfg.Log.Info("a kept profile was packed")

	return e.openKept()
}

// keepPending keeps b's profile for a save asked again.
func (e *Engine) keepPending(b *browser) {
	e.pending = b

	e.mu.Lock()
	e.unsaved = b.launch
	e.mu.Unlock()
}

// dropPending discards a profile kept for a save asked again.
func (e *Engine) dropPending() {
	if e.pending != nil {
		e.removeDir(e.pending)
	}

	e.pending = nil

	e.mu.Lock()
	e.unsaved = ""
	e.mu.Unlock()
}

// end closes the browser and reaps it, answering whether it exited cleanly: closed
// when asked, with status zero.
func (e *Engine) end(ctx context.Context, b *browser) bool {
	asked := false

	select {
	case <-b.exited:
	default:
		cctx, cancel := context.WithTimeout(ctx, closeBound)
		asked = b.cdp.Call(cctx, "", "Browser.close", nil, nil) == nil
		cancel()
	}

	if !chromeExited(b, exitBound) {
		asked = false
	}

	reaped, err := reapChrome(b)

	return asked && reaped && err == nil
}

// chromeExited waits up to d for Chrome to exit, by its watch or, once that is lost, by
// the one wait on its own handle, which it starts then: a lost watch is never read as a
// Chrome that went on running, so a clean exit is not taken for an unclean one.
func chromeExited(b *browser, d time.Duration) bool {
	deadline := time.Now().Add(d)

	for {
		if b.lost != nil && b.lost.Load() {
			return within(b.chromeWait.start(b.chrome, b.reap), max(time.Until(deadline), 0))
		}

		select {
		case <-b.exited:
			return true
		default:
		}

		left := time.Until(deadline)
		if left <= 0 {
			return false
		}

		if within(b.exited, min(left, exitPoll)) {
			return true
		}
	}
}

// exitPoll is how often a wait for Chrome's exit looks again for its watch lost.
const exitPoll = 100 * time.Millisecond

// fallbackWait is a process's one wait by its own handle, for when its watch was lost:
// started once, by whichever finds the watch lost first, and from then the only answer
// to whether it was reaped.
type fallbackWait struct {
	mu     sync.Mutex
	done   chan struct{}
	err    error
	reaped bool
}

// start begins the wait if it has not begun, calling after once the process is reaped
// and before the channel it answers says so.
func (f *fallbackWait) start(cmd *exec.Cmd, after func()) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.done != nil {
		return f.done
	}

	done := make(chan struct{})
	f.done = done

	go func() {
		err := cmd.Wait()

		// REAPED ONLY ON A STATUS: a wait that failed proved nothing.
		reaped := cmd.ProcessState != nil

		f.mu.Lock()
		f.err, f.reaped = err, reaped
		f.mu.Unlock()

		if reaped && after != nil {
			after()
		}

		close(done)
	}()

	return done
}

// signalGroup sends sig to cmd's process group, which is its pid while its leader is
// unreaped, but only while no wait on its handle has begun and its watch was not lost:
// UNDER THE LOCK THAT WAIT BEGINS UNDER, so no wait reaps the leader, and frees its
// group's id for reuse, between the decision and the signal. It answers whether cmd was
// reaped already, or whether the wait on its handle has begun instead.
func (f *fallbackWait) signalGroup(cmd *exec.Cmd, lost *atomic.Bool, sig syscall.Signal) groupSignal {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.done != nil:
		return groupHanded
	case cmd.ProcessState != nil:
		return groupReaped
	case lost != nil && lost.Load():
		return groupUnsignalled
	}

	_ = syscall.Kill(-cmd.Process.Pid, sig) //nolint:errcheck // a group already gone

	return groupSignalled
}

// groupSignal is what signalGroup found.
type groupSignal int

const (
	groupSignalled groupSignal = iota
	groupUnsignalled
	groupReaped
	groupHanded
)

// started is the wait's channel, nil before it began.
func (f *fallbackWait) started() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.done
}

// result is what the wait found, read once its channel is closed.
func (f *fallbackWait) result() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.reaped, f.err
}

// reapProcess ends cmd and what its group holds, and reaps it once it has exited,
// answering whether it was reaped and its wait's error; after is called once it is.
// WHAT IT LEFT BEHIND GOES WITH IT, and its group is still its own: it is unreaped. Its
// leader is ended besides through its own handle. A process that does not exit within
// killBound of being killed (one held in the kernel) is not waited for: the stop holds no
// lock for good on it, and the launch is kept, unproved, for a stop asked again. A watch
// that was lost closes nothing, so the process is waited on by its own handle instead,
// once, and that wait alone answers from then; a process still running then is killed
// through its handle all the same.
func reapProcess(cmd *exec.Cmd, exited <-chan struct{}, lost *atomic.Bool, fb *fallbackWait, after func()) (bool, error) {
	if cmd == nil {
		return true, nil
	}

	switch fb.signalGroup(cmd, lost, syscall.SIGKILL) {
	case groupHanded:
		return joinFallback(cmd, fb.started(), fb)
	case groupReaped:
		return true, nil
	case groupSignalled, groupUnsignalled:
	}

	_ = cmd.Process.Kill() //nolint:errcheck // a process already gone

	if lost != nil && lost.Load() {
		return joinFallback(cmd, fb.start(cmd, after), fb)
	}

	if !within(exited, killBound) {
		return false, nil
	}

	// A WATCH LOST WHILE THIS WAITED handed the process to the wait on its handle, which
	// has reaped it: that wait answers, never a second one.
	if done := fb.started(); done != nil {
		return joinFallback(cmd, done, fb)
	}

	err := cmd.Wait()
	if cmd.ProcessState == nil {
		return false, err
	}

	if after != nil {
		after()
	}

	return true, err
}

// joinFallback kills cmd through its handle unless its wait has answered, and joins that
// wait within killBound.
func joinFallback(cmd *exec.Cmd, done <-chan struct{}, fb *fallbackWait) (bool, error) {
	select {
	case <-done:
	default:
		_ = cmd.Process.Kill() //nolint:errcheck // a process already gone

		if !within(done, killBound) {
			return false, nil
		}
	}

	return fb.result()
}

// reapChrome is reapProcess for the launch's Chrome.
func reapChrome(b *browser) (bool, error) {
	return reapProcess(b.chrome, b.exited, b.lost, &b.chromeWait, b.reap)
}

// reapDisplay ends the launch's display, asked first, and reaps it, answering whether it
// was reaped, within the same bounds as Chrome.
func reapDisplay(b *browser) bool {
	if b.xvfb == nil {
		return true
	}

	if b.xvfbWait.started() == nil && b.xvfb.ProcessState == nil {
		if b.xvfbExited == nil {
			b.xvfbExited, b.xvfbLost, _ = child(b.xvfb)
		}

		b.xvfbWait.signalGroup(b.xvfb, b.xvfbLost, syscall.SIGTERM)

		if within(b.xvfbExited, xvfbExitBound) {
			// REAPED ONLY ON A STATUS, as everywhere: a wait that failed leaves the
			// display unproved, and the launch kept.
			_ = b.xvfb.Wait() //nolint:errcheck // judged by the status it leaves

			return b.xvfb.ProcessState != nil
		}
	}

	ok, _ := reapProcess(b.xvfb, b.xvfbExited, b.xvfbLost, &b.xvfbWait, nil) //nolint:errcheck // only whether it was reaped is asked

	return ok
}

// stopProcesses ends what a launch runs and reaps it: its viewers, its loops, Chrome if
// it is still there, its display, and every other process of the browser account. It
// answers whether none of the account's remains.
func (e *Engine) stopProcesses(b *browser) bool {
	if b.hub != nil {
		b.hub.close()
	}

	if b.cancel != nil {
		b.cancel()
	}

	if b.cdp != nil {
		_ = b.cdp.Close()
	}

	reaped, _ := reapChrome(b) //nolint:errcheck // its wait's status says nothing a stop without a close asks

	// THE LAUNCH'S OWN WORK HAS ENDED before its stop answers: nothing of it acts or
	// logs after.
	b.loops.Wait()

	return e.processesEnded(b) && reaped
}

// processesEnded reaps what of the launch is still unreaped, Chrome and its display, and
// ends every other process of the browser account, answering whether none remains: a
// process that would not exit, or an account not proved empty, is no proof.
func (e *Engine) processesEnded(b *browser) bool {
	if ok, _ := reapChrome(b); !ok { //nolint:errcheck // only whether it was reaped is asked here
		e.cfg.Log.Warn("Chrome did not exit when it was killed")

		return false
	}

	if !reapDisplay(b) {
		e.cfg.Log.Warn("the display did not exit when it was killed")

		return false
	}

	if b.uid == 0 {
		return false
	}

	if err := e.accountEnded(b.uid); err != nil {
		e.cfg.Log.Warn("a process of the browser account outlived its launch", "error", err)

		return false
	}

	return true
}

// removeDir removes a launch's directory, its profile and home with it.
func (e *Engine) removeDir(b *browser) {
	if b.dir == "" {
		return
	}

	if err := os.RemoveAll(b.dir); err != nil {
		e.cfg.Log.Warn("a launch directory was not removed", "error", ioClass(err))
	}
}

// save packs b's profile into a kept pack of b's launch.
func (e *Engine) save(b *browser) error {
	e.dropKept()

	// WRITTEN APART AND PUBLISHED WHOLE: an attempt that fails leaves nothing under the
	// pack's name, and the next attempt starts from nothing whatever the last left.
	path := filepath.Join(e.cfg.State, savedPrefix+b.launch)
	partial := path + partialSuffix

	if err := os.Remove(partial); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		return ErrInternal
	}

	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, savedPackMode)
	if err != nil {
		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		return ErrInternal
	}

	size, err := packInto(b.profile, f)
	if err == nil {
		err = os.Rename(partial, path)
	}

	if err != nil {
		_ = os.Remove(partial)

		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		if errors.Is(err, ErrPackTooLarge) || errors.Is(err, ErrPackInvalid) {
			return packErr(err)
		}

		return ErrInternal
	}

	e.kept = &kept{launch: b.launch, path: path, size: size}

	return nil
}

// packInto packs the profile at dir into f, durably, and closes f: a write, a sync or a
// close that failed is the pack's failure. It answers the pack's size.
func packInto(dir string, f *os.File) (int64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = f.Close()

		return 0, err
	}

	err = Pack(root, f)
	_ = root.Close()

	if err == nil {
		err = f.Sync()
	}

	info, statErr := f.Stat()
	closeErr := f.Close()

	if err := errors.Join(err, statErr, closeErr); err != nil {
		return 0, err
	}

	return info.Size(), nil
}

// openKept is the kept pack, to be answered. One that could not be opened is still
// kept, for a stop of its launch that asks again.
func (e *Engine) openKept() (*Saved, error) {
	f, err := os.OpenFile(e.kept.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		e.cfg.Log.Warn("a kept profile pack could not be opened", "error", ioClass(err))

		return nil, ErrInternal
	}

	return &Saved{Size: e.kept.size, Body: f}, nil
}

// dropKept forgets the kept pack.
func (e *Engine) dropKept() {
	if e.kept != nil {
		_ = os.Remove(e.kept.path)
	}

	e.kept = nil
}

// stateDir proves the state directory one the engine trusts, making it if it is absent:
// the nearest of it and its ancestors that exists is proved before anything is made
// under it, so nothing is made through a link or in another account's directory.
func (e *Engine) stateDir() error { return provedDir(e.cfg.State, e.stateOwner, stateDirMode) }

// engineName says name is one the engine makes in its state directory: a launch's
// directory or a saved pack, by its exact shape.
func engineName(name string) bool {
	if n, ok := strings.CutPrefix(name, launchPrefix); ok {
		_, err := strconv.ParseUint(n, 10, 63)

		return err == nil && n == strings.TrimLeft(n, "0") && n != ""
	}

	if l, ok := strings.CutPrefix(name, savedPrefix); ok {
		return launchShape.MatchString(strings.TrimSuffix(l, partialSuffix))
	}

	return false
}

// sweep removes every launch directory and saved pack in the state directory that the
// engine is not keeping, and answers the first that could not be: a directory that
// cannot be read is no proof it holds none.
func (e *Engine) sweep() error {
	entries, err := os.ReadDir(e.cfg.State)
	if err != nil {
		return err
	}

	var first error

	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(e.cfg.State, name)

		if !engineName(name) || (e.kept != nil && path == e.kept.path) ||
			(e.pending != nil && path == e.pending.dir) {
			continue
		}

		if err := os.RemoveAll(path); err != nil && first == nil {
			first = err
		}
	}

	return first
}

// reclaim removes what an earlier engine left in the state directory, none of which
// this engine's stops can name, once the directory is proved one the engine trusts.
func (e *Engine) reclaim() error {
	if err := e.stateDir(); err != nil {
		return fmt.Errorf("guestbrowser: the browser state directory: %w", err)
	}

	// NOTHING OF AN EARLIER ENGINE'S BROWSER RUNS ON, as its account, before what it left
	// is removed: a helper of its Chrome's could still be writing there.
	if e.cfg.User != "" {
		uid, _, err := e.account()
		if err != nil {
			return fmt.Errorf("guestbrowser: the browser account: %w", err)
		}

		if err := e.accountEnded(uid); err != nil {
			return fmt.Errorf("guestbrowser: an earlier engine's browser account: %w", err)
		}
	}

	// WHAT AN EARLIER ENGINE LEFT MUST GO before this one serves: a profile it could not
	// remove would be in reach of the next launch's Chrome. A process of the last engine's
	// still ending under it can keep a directory from going for a moment, so the sweep is
	// tried again a few times before the engine gives up.
	var err error

	for range reclaimTries {
		if err = e.sweep(); err == nil {
			return nil
		}

		time.Sleep(reclaimPause)
	}

	return fmt.Errorf("guestbrowser: an earlier engine's launch could not be removed: %s", ioClass(err))
}

// Shutdown ends any browser without saving, and discards what was kept, for the
// engine's own stop, waiting for a start or stop under way to finish first.
func (e *Engine) Shutdown(ctx context.Context) {
	e.op.Lock()
	defer e.op.Unlock()

	e.mu.Lock()
	b := e.cur
	e.mu.Unlock()

	if b != nil {
		_, _ = e.stopRunning(ctx, b, false) //nolint:errcheck // a stop without a save refuses nothing
	}

	// A KEPT PROFILE GOES ONLY ONCE NOTHING OF THE ACCOUNT RUNS; otherwise the next
	// engine's reclaim, which asks the same, removes it.
	if e.pending != nil && e.processesEnded(e.pending) {
		e.dropPending()
	}

	e.dropKept()
}

// devtools is where the running browser's DevTools endpoint is, and its launch.
func (e *Engine) devtools() (endpoint, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.stopping {
		return endpoint{}, false
	}

	select {
	case <-e.cur.exited:
		return endpoint{}, false
	default:
	}

	return endpoint{port: e.cur.port, path: e.cur.path, launch: e.cur.launch}, true
}

// liveHub is the running browser's live view, or nil.
func (e *Engine) liveHub() *hub {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.stopping {
		return nil
	}

	select {
	case <-e.cur.exited:
		return nil
	default:
	}

	return e.cur.hub
}

// ServeOn serves the engine on ls until ctx ends or one of them fails, then ends any
// browser without saving. What an earlier engine left is removed first.
func ServeOn(ctx context.Context, e *Engine, ls Listeners) error {
	if err := e.reclaim(); err != nil {
		for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
			_ = l.Close()
		}

		return err
	}

	return serveAll(ctx, e, e.devtools, e.liveHub, ls, e.cfg.Log, e.Shutdown)
}

// Serve listens on the four vsock ports, admitting only the host, and serves the
// engine on them until ctx ends.
func Serve(ctx context.Context, cfg Config) error {
	var ls Listeners

	ports := []struct {
		port uint32
		into *net.Listener
	}{{ControlPort, &ls.Control}, {CDPPort, &ls.CDP}, {ViewPort, &ls.View}, {InputPort, &ls.Input}}

	for _, p := range ports {
		l, err := ListenVsock(p.port)
		if err != nil {
			for _, q := range ports {
				if *q.into != nil {
					_ = (*q.into).Close()
				}
			}

			return err
		}

		*p.into = l
	}

	return ServeOn(ctx, NewEngine(cfg), ls)
}
