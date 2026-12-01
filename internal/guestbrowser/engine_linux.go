//go:build linux

package guestbrowser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/regularfile"
)

// The engine's bounds.
const (
	versionBound    = 30 * time.Second
	portFileBound   = 10 * time.Second
	displayBound    = 10 * time.Second
	setupBound      = 10 * time.Second
	closeBound      = 20 * time.Second
	exitBound       = 30 * time.Second
	xvfbExitBound   = 5 * time.Second
	portFileName    = "DevToolsActivePort"
	launchPrefix    = "launch-"
	savedPrefix     = "saved-"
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

	// marker and markerOwner are the barrier's proof: UniqueMarker and root.
	marker      string
	markerOwner uint32
	// observedBy and exitedBy are the real tests' views: what a verification read, and
	// a profile after its browser exited cleanly and before it is packed.
	observedBy func(version, observed)
	exitedBy   func(profile string)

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

	return &Engine{cfg: cfg, marker: UniqueMarker}
}

// browser is one launch.
type browser struct {
	id      Identity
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

	attachMu sync.Mutex
	attached map[string]string
	ready    map[string]bool
	waiting  map[string]chan string
}

// child watches cmd's process without reaping it, and closes the returned channel once
// it has exited. UNREAPED, its pid and so its process group's id stay its own, so a
// signal to the group after it exits still reaches only what it started.
func child(cmd *exec.Cmd) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		var info unix.Siginfo

		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if !errors.Is(err, unix.EINTR) {
				return
			}
		}
	}()

	return done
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

// killGroup signals cmd's process group, which is its pid while it is unreaped.
func killGroup(cmd *exec.Cmd, sig syscall.Signal) {
	_ = syscall.Kill(-cmd.Process.Pid, sig) //nolint:errcheck // a group already gone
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
func executable(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return info.Mode().IsRegular() && info.Mode()&0o111 != 0, nil
}

// traversable answers whether every directory from / to dir lets another account pass,
// as the browser account must to reach its profile under a root-owned state directory.
func traversable(dir string) error {
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}

		if !info.IsDir() || info.Mode()&0o001 == 0 {
			return errors.New("guestbrowser: the browser account cannot pass " + p)
		}

		if p == "/" || p == "." {
			return nil
		}
	}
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

// Start launches from id, restoring pack first when it is not nil.
func (e *Engine) Start(ctx context.Context, id Identity, pack io.Reader) (Started, error) {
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

	b, add, err := e.admit(id)
	if err != nil {
		return Started{}, err
	}

	if err := e.prepare(b, pack); err != nil {
		return Started{}, err
	}

	b.scripts = add.DocumentScripts

	started, err := e.launch(ctx, b, add)
	if err != nil {
		e.stopProcesses(b)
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
// the launch to make.
func (e *Engine) admit(id Identity) (*browser, Addition, error) {
	if err := id.Validate(); err != nil {
		return nil, Addition{}, err
	}

	switch ok, err := executable(e.cfg.Chrome); {
	case err != nil:
		e.cfg.Log.Warn("could not tell whether Chrome is installed", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	case !ok:
		return nil, Addition{}, ErrChromeAbsent
	}

	if id.Mode == ModeHeadful {
		if ok, err := executable(e.cfg.Xvfb); err != nil || !ok {
			return nil, Addition{}, ErrStartFailed
		}
	}

	fonts, err := FontDigest(e.cfg.FontDirs)
	if err != nil {
		e.cfg.Log.Warn("could not read the guest's fonts", "error", ioClass(err))

		return nil, Addition{}, ErrInternal
	}

	if fonts != id.Fonts {
		return nil, Addition{}, &Error{Code: CodeIdentityMismatch, Field: "fonts"}
	}

	var add Addition

	if e.cfg.Hook != nil {
		if add, err = e.cfg.Hook.Launch(id); err != nil {
			return nil, Addition{}, ErrStartFailed
		}

		if err := checkAddition(add); err != nil {
			return nil, Addition{}, err
		}
	}

	if err := installPolicy(e.cfg.PolicyDir); err != nil {
		e.cfg.Log.Warn("could not install the browser policy", "error", err)

		return nil, Addition{}, ErrInternal
	}

	launch, err := newLaunch()
	if err != nil {
		return nil, Addition{}, ErrInternal
	}

	// A NEW LAUNCH ENDS WHAT THE LAST ONE LEFT: its kept pack, or its profile kept for a
	// save asked again, neither of which a stop of this launch could name.
	e.dropKept()
	e.dropPending()

	return &browser{id: id, launch: launch, exited: make(chan struct{}), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}}, add, nil
}

// prepare makes the launch's directory, its profile and a home of its own, and restores
// pack into the profile.
func (e *Engine) prepare(b *browser, pack io.Reader) error {
	uid, gid, err := e.account()
	if err != nil {
		e.cfg.Log.Warn("could not find the browser account", "error", err)

		return ErrStartFailed
	}

	if err := os.MkdirAll(e.cfg.State, stateDirMode); err != nil {
		e.cfg.Log.Warn("could not make the browser state directory", "error", ioClass(err))

		return ErrInternal
	}

	if err := traversable(e.cfg.State); err != nil {
		e.cfg.Log.Warn("the browser account cannot reach the browser state directory", "error", err)

		return ErrInternal
	}

	e.launches++
	b.dir = filepath.Join(e.cfg.State, launchPrefix+strconv.Itoa(e.launches))
	b.profile = filepath.Join(b.dir, "profile")
	b.home = filepath.Join(b.dir, "home")

	// A LEFTOVER OF AN EARLIER ENGINE is not this launch's: gone before it is made.
	_ = os.RemoveAll(b.dir)

	if err := os.Mkdir(b.dir, stateDirMode); err != nil {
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
	uid, gid, err := e.account()
	if err != nil {
		return Started{}, ErrStartFailed
	}

	cred := &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}

	display, xauth := "", ""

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

	go b.hub.run(loops)
	go e.events(loops, b)

	// A BROWSER THAT ENDS ON ITS OWN ENDS ITS VIEWERS, and its CDP connection, whose
	// reader then ends; the stop that follows reaps it.
	go func() {
		select {
		case <-b.exited:
			b.hub.close()
			_ = b.cdp.Close()
		case <-loops.Done():
		}
	}()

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

	field, err := e.verify(ctx, b, v)
	if err != nil {
		e.cfg.Log.Warn("the identity could not be read from a page", "error", err)

		return Started{}, ErrStartFailed
	}

	if field != "" {
		return Started{}, &Error{Code: CodeIdentityMismatch, Field: field}
	}

	return Started{Product: v.Product, Launch: b.launch}, nil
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

	exited := child(cmd)

	go func() {
		<-exited
		close(b.exited)
	}()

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

// events handles the browser's events until its connection ends. What a page's
// lifetime is (attached, gone) is recorded here, in the order Chrome said it, so a
// page's preparation, which runs apart, never publishes a page already gone.
func (e *Engine) events(ctx context.Context, b *browser) {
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
			b.attached[p.TargetInfo.TargetID] = p.SessionID
			b.attachMu.Unlock()

			go e.setupPage(ctx, b, p.SessionID, p.TargetInfo, p.Waiting)
		case "Target.detachedFromTarget":
			var p struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil {
				b.forget(p.TargetID, p.SessionID)
				b.hub.removePage(p.SessionID, p.TargetID)
			}
		case "Target.targetDestroyed":
			var p struct {
				TargetID string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil {
				b.forget(p.TargetID, "")
				b.hub.removePage("", p.TargetID)
			}
		case "Target.targetInfoChanged":
			var p struct {
				TargetInfo targetInfo `json:"targetInfo"`
			}

			if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
				b.hub.updatePage(p.TargetInfo.TargetID, p.TargetInfo.URL, p.TargetInfo.Title)
			}
		case "Page.screencastFrame":
			b.hub.onFrame(ctx, ev.Session, ev.Params)
		}
	}
}

// forget is a page gone: its records go with it.
func (b *browser) forget(target, session string) {
	b.attachMu.Lock()
	defer b.attachMu.Unlock()

	if s, ok := b.attached[target]; ok && (session == "" || s == session) {
		delete(b.attached, target)
		delete(b.ready, target)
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

	if !prepared {
		e.cfg.Log.Info("a page could not be prepared, so it was closed")
		callBounded(rctx, b.cdp, "", "Target.closeTarget", map[string]any{"targetId": info.TargetID})

		return
	}

	if waiting {
		if err := b.cdp.Call(rctx, session, "Runtime.runIfWaitingForDebugger", nil, nil); err != nil {
			return
		}
	}

	b.attachMu.Lock()
	current := b.attached[info.TargetID] == session

	if current {
		b.ready[info.TargetID] = true

		if ch, ok := b.waiting[info.TargetID]; ok {
			ch <- session
			delete(b.waiting, info.TargetID)
		}
	}
	b.attachMu.Unlock()

	if current {
		b.hub.addPage(session, info.TargetID, info.URL, info.Title)
	}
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
// back from it and from the request Chrome sent for it, answering the first field that
// differs.
func (e *Engine) verify(ctx context.Context, b *browser, v version) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, verifyBound)
	defer cancel()

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}

	var (
		headerMu sync.Mutex
		header   string
	)

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				headerMu.Lock()
				header = r.Header.Get("Accept-Language")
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

	url := "http://" + l.Addr().String() + "/"

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": url}, &created); err != nil {
		return "", err
	}

	defer callBounded(context.WithoutCancel(ctx), b.cdp, "", "Target.closeTarget",
		map[string]any{"targetId": created.TargetID})

	session, err := b.sessionFor(ctx, created.TargetID)
	if err != nil {
		return "", err
	}

	if err := awaitReady(ctx, b.cdp, session, url); err != nil {
		return "", err
	}

	var o observed
	if err := evaluate(ctx, b.cdp, session, observeScript, &o); err != nil {
		return "", err
	}

	if e.observedBy != nil {
		e.observedBy(v, o)
	}

	if field := b.id.mismatch(v, o); field != "" {
		return field, nil
	}

	headerMu.Lock()
	defer headerMu.Unlock()

	if header != acceptLanguage(b.id.Languages) {
		return "languages", nil
	}

	return "", nil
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
		if !save {
			e.dropKept()

			return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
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
	e.stopProcesses(b)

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

// retryPending is a stop of the launch whose profile is kept for a save asked again:
// packed now, or discarded without a save.
func (e *Engine) retryPending(save bool) (*Saved, error) {
	b := e.pending

	if !save {
		e.dropPending()

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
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

	if !within(b.exited, exitBound) {
		asked = false
	}

	// WHAT IT LEFT BEHIND GOES WITH IT, and its group is still its own: it is unreaped.
	killGroup(b.chrome, syscall.SIGKILL)

	err := b.chrome.Wait()

	return asked && err == nil
}

// stopProcesses ends what a launch runs and reaps it: its viewers, its loops, Chrome if
// it is still there, and its display.
func (e *Engine) stopProcesses(b *browser) {
	if b.hub != nil {
		b.hub.close()
	}

	if b.cancel != nil {
		b.cancel()
	}

	if b.cdp != nil {
		_ = b.cdp.Close()
	}

	if b.chrome != nil && b.chrome.ProcessState == nil {
		killGroup(b.chrome, syscall.SIGKILL)
		_ = b.chrome.Wait() //nolint:errcheck // reaped, whatever its status
	}

	if b.xvfb != nil && b.xvfb.ProcessState == nil {
		exited := child(b.xvfb)
		killGroup(b.xvfb, syscall.SIGTERM)

		within(exited, xvfbExitBound)
		killGroup(b.xvfb, syscall.SIGKILL)
		_ = b.xvfb.Wait() //nolint:errcheck // reaped, whatever its status
	}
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

	path := filepath.Join(e.cfg.State, savedPrefix+b.launch)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, savedPackMode)
	if err != nil {
		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		return ErrInternal
	}

	root, err := os.OpenRoot(b.profile)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)

		return ErrInternal
	}

	err = Pack(root, f)
	_ = root.Close()

	if err == nil {
		err = f.Sync()
	}

	info, statErr := f.Stat()
	_ = f.Close()

	if err == nil {
		err = statErr
	}

	if err != nil {
		_ = os.Remove(path)

		e.cfg.Log.Warn("a profile could not be packed", "error", ioClass(err))

		if errors.Is(err, ErrPackTooLarge) || errors.Is(err, ErrPackInvalid) {
			return packErr(err)
		}

		return ErrInternal
	}

	e.kept = &kept{launch: b.launch, path: path, size: info.Size()}

	return nil
}

// openKept is the kept pack, to be answered.
func (e *Engine) openKept() (*Saved, error) {
	f, err := os.OpenFile(e.kept.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		e.kept = nil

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

// reclaim removes what an earlier engine left in the state directory: a launch's
// directory, its profile among it, and a saved pack, none of which this engine's
// stops can name.
func (e *Engine) reclaim() {
	entries, err := os.ReadDir(e.cfg.State)
	if err != nil {
		return
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, launchPrefix) && !strings.HasPrefix(name, savedPrefix) {
			continue
		}

		if err := os.RemoveAll(filepath.Join(e.cfg.State, name)); err != nil {
			e.cfg.Log.Warn("an earlier engine's launch was not removed", "error", ioClass(err))
		}
	}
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

	e.dropPending()
	e.dropKept()
}

// devtools is where the running browser's DevTools endpoint is.
func (e *Engine) devtools() (int, string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil || e.stopping {
		return 0, "", false
	}

	select {
	case <-e.cur.exited:
		return 0, "", false
	default:
	}

	return e.cur.port, e.cur.path, true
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
	e.reclaim()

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
