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
	savedPackName   = "saved.pack"
	maxPortFile     = 512
	maxDisplayLine  = 16
	stateDirMode    = 0o711
	profileDirMode  = 0o700
	xauthorityMode  = 0o600
	savedPackMode   = 0o600
	verifyPageTitle = "billet"
)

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
	kept     string
	keptSize int64
	launches int

	mu       sync.Mutex
	cur      *browser
	starting bool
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
	dir     string
	profile string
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

// account is the browser account's uid, gid and home.
func (e *Engine) account() (int, int, string, error) {
	u, err := user.Lookup(e.cfg.User)
	if err != nil {
		return 0, 0, "", err
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, "", err
	}

	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, "", err
	}

	if uid == 0 {
		return 0, 0, "", errors.New("guestbrowser: the browser account is root")
	}

	return uid, gid, u.HomeDir, nil
}

// executable says path is a regular file someone may run.
func executable(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// Status is what the engine is doing.
func (e *Engine) Status() State {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.starting {
		return StateStarting
	}

	if e.cur == nil {
		return StateIdle
	}

	select {
	case <-e.cur.exited:
		return StateExited
	default:
		return StateRunning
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

	// NOTHING STARTS BEFORE THE BARRIER: not even the pack is read.
	if err := proveUnique(e.marker, e.markerOwner); err != nil {
		return Started{}, err
	}

	if err := id.Validate(); err != nil {
		return Started{}, err
	}

	if !executable(e.cfg.Chrome) {
		return Started{}, ErrChromeAbsent
	}

	if id.Mode == ModeHeadful && !executable(e.cfg.Xvfb) {
		return Started{}, ErrStartFailed
	}

	fonts, err := FontDigest(e.cfg.FontDirs)
	if err != nil {
		e.cfg.Log.Warn("could not read the guest's fonts", "error", err)

		return Started{}, ErrInternal
	}

	if fonts != id.Fonts {
		return Started{}, &Error{Code: CodeIdentityMismatch, Field: "fonts"}
	}

	var add Addition

	if e.cfg.Hook != nil {
		if add, err = e.cfg.Hook.Launch(id); err != nil {
			return Started{}, ErrStartFailed
		}

		if err := checkAddition(add); err != nil {
			return Started{}, err
		}
	}

	if err := installPolicy(e.cfg.PolicyDir); err != nil {
		e.cfg.Log.Warn("could not install the browser policy", "error", err)

		return Started{}, ErrInternal
	}

	uid, gid, home, err := e.account()
	if err != nil {
		e.cfg.Log.Warn("could not find the browser account", "error", err)

		return Started{}, ErrStartFailed
	}

	e.dropKept()

	b, err := e.prepare(id, pack, uid, gid)
	if err != nil {
		return Started{}, err
	}

	b.scripts = add.DocumentScripts

	started, err := e.launch(ctx, b, add, uid, gid, home)
	if err != nil {
		e.teardown(b)

		return Started{}, err
	}

	e.mu.Lock()
	e.cur = b
	e.mu.Unlock()

	e.cfg.Log.Info("a browser started")

	return started, nil
}

// prepare makes the launch's directory and profile, restoring pack into the profile.
func (e *Engine) prepare(id Identity, pack io.Reader, uid, gid int) (*browser, error) {
	if err := os.MkdirAll(e.cfg.State, stateDirMode); err != nil {
		e.cfg.Log.Warn("could not make the browser state directory", "error", err)

		return nil, ErrInternal
	}

	e.launches++
	dir := filepath.Join(e.cfg.State, "launch-"+strconv.Itoa(e.launches))

	// A LEFTOVER OF AN EARLIER ENGINE is not this launch's: gone before it is made.
	_ = os.RemoveAll(dir)

	if err := os.Mkdir(dir, stateDirMode); err != nil {
		e.cfg.Log.Warn("could not make a launch directory", "error", err)

		return nil, ErrInternal
	}

	b := &browser{id: id, dir: dir, profile: filepath.Join(dir, "profile"), exited: make(chan struct{}),
		attached: map[string]string{}, waiting: map[string]chan string{}}

	if err := os.Mkdir(b.profile, profileDirMode); err != nil || os.Chown(b.profile, uid, gid) != nil {
		_ = os.RemoveAll(dir)

		return nil, ErrInternal
	}

	if pack != nil {
		root, err := os.OpenRoot(b.profile)
		if err != nil {
			_ = os.RemoveAll(dir)

			return nil, ErrInternal
		}

		err = Unpack(pack, root, uid, gid)
		_ = root.Close()

		if err != nil {
			_ = os.RemoveAll(dir)

			return nil, packErr(err)
		}
	}

	return b, nil
}

// launch starts the display and Chrome, prepares every page, and verifies the identity.
func (e *Engine) launch(ctx context.Context, b *browser, add Addition, uid, gid int, home string) (Started, error) {
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}

	display, xauth := "", ""

	if b.id.Mode == ModeHeadful {
		var err error
		if display, xauth, err = e.startDisplay(ctx, b, cred); err != nil {
			e.cfg.Log.Warn("could not start the virtual display", "error", err)

			return Started{}, ErrStartFailed
		}
	}

	if err := e.startChrome(ctx, b, add, cred, home, display, xauth); err != nil {
		e.cfg.Log.Warn("could not start the browser", "error", err)

		return Started{}, ErrStartFailed
	}

	loops, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b.cancel = cancel
	b.hub = newHub(b.cdp, e.cfg.Log)

	go b.hub.run(loops)
	go e.events(loops, b)

	var v version

	vctx, vcancel := context.WithTimeout(ctx, versionBound)
	defer vcancel()

	if err := b.cdp.Call(vctx, "", "Browser.getVersion", nil, &v); err != nil {
		e.cfg.Log.Warn("the browser did not answer", "error", err)

		return Started{}, ErrStartFailed
	}

	if err := e.readPortFile(vctx, b); err != nil {
		e.cfg.Log.Warn("the browser did not say where DevTools is", "error", err)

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

	return Started{Product: v.Product}, nil
}

// startDisplay starts Xvfb as the account on a display it chooses, admitting only the
// holder of the cookie, and answers its DISPLAY and the cookie's file.
func (e *Engine) startDisplay(ctx context.Context, b *browser, cred *syscall.Credential) (string, string, error) {
	cookie, err := xauthority()
	if err != nil {
		return "", "", err
	}

	xauth := filepath.Join(b.dir, "Xauthority")

	//nolint:gosec // G703: the launch's own directory, which the engine made under its state root
	if err := os.WriteFile(xauth, cookie, xauthorityMode); err != nil {
		return "", "", err
	}

	//nolint:gosec // G703: the file just written there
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
	cmd := exec.CommandContext(context.WithoutCancel(ctx), e.cfg.Xvfb, "-displayfd", "3", "-auth", xauth, "-nolisten", "tcp",
		"-screen", "0", strconv.Itoa(size.Width)+"x"+strconv.Itoa(size.Height)+"x24")
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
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

// startChrome starts Chrome as the account with its CDP pipe on fds 3 and 4.
func (e *Engine) startChrome(ctx context.Context, b *browser, add Addition, cred *syscall.Credential, home, display,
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
	cmd.Env = append(b.id.chromeEnv(home, display, xauth), add.Env...)
	cmd.Dir = home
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

// events handles the browser's events until its connection ends.
func (e *Engine) events(ctx context.Context, b *browser) {
	for ev := range b.cdp.Events() {
		switch ev.Method {
		case "Target.attachedToTarget":
			var p struct {
				SessionID  string     `json:"sessionId"`
				TargetInfo targetInfo `json:"targetInfo"`
				Waiting    bool       `json:"waitingForDebugger"`
			}

			if json.Unmarshal(ev.Params, &p) != nil || p.SessionID == "" {
				continue
			}

			go e.setupPage(ctx, b, p.SessionID, p.TargetInfo, p.Waiting)
		case "Target.detachedFromTarget":
			var p struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil {
				b.hub.removePage(p.SessionID, p.TargetID)
			}
		case "Target.targetDestroyed":
			var p struct {
				TargetID string `json:"targetId"`
			}

			if json.Unmarshal(ev.Params, &p) == nil {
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

// targetInfo is the parts of a TargetInfo the engine reads.
type targetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Title    string `json:"title"`
}

// setupPage gives an attached page what every page gets before it runs: its page
// events, which a screencast needs, the hook's scripts and a compact device's
// emulation; then lets it run, whatever of that failed, since a page held for ever is
// no better.
func (e *Engine) setupPage(ctx context.Context, b *browser, session string, info targetInfo, waiting bool) {
	ctx, cancel := context.WithTimeout(ctx, setupBound)
	defer cancel()

	steps := []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
	}

	for _, s := range b.scripts {
		steps = append(steps, struct {
			method string
			params any
		}{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": s, "runImmediately": true}})
	}

	if em := b.id.emulated(); em != nil {
		steps = append(steps,
			struct {
				method string
				params any
			}{"Emulation.setDeviceMetricsOverride", map[string]any{"width": em.viewport.Width,
				"height": em.viewport.Height, "deviceScaleFactor": em.scale, "mobile": false,
				"screenWidth": em.screen.Width, "screenHeight": em.screen.Height}},
			struct {
				method string
				params any
			}{"Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": em.touch}},
		)
	}

	failed := false

	for _, s := range steps {
		if err := b.cdp.Call(ctx, session, s.method, s.params, nil); err != nil {
			failed = true
		}
	}

	if waiting {
		_ = b.cdp.Call(ctx, session, "Runtime.runIfWaitingForDebugger", nil, nil) //nolint:errcheck // a page already gone
	}

	if failed {
		e.cfg.Log.Info("a page was not wholly prepared")
	}

	b.attachMu.Lock()
	b.attached[info.TargetID] = session

	if ch, ok := b.waiting[info.TargetID]; ok {
		ch <- session
		delete(b.waiting, info.TargetID)
	}
	b.attachMu.Unlock()

	b.hub.addPage(session, info.TargetID, info.URL, info.Title)
}

// sessionFor waits for target's session, once its page is prepared.
func (b *browser) sessionFor(ctx context.Context, target string) (string, error) {
	b.attachMu.Lock()

	if s, ok := b.attached[target]; ok {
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
		return "", ctx.Err()
	}
}

// verify opens the engine's own page on the guest's loopback and reads the identity
// back from it, answering the first field that differs.
func (e *Engine) verify(ctx context.Context, b *browser, v version) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, verifyBound)
	defer cancel()

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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

	return b.id.mismatch(v, o), nil
}

// Stop ends the browser and, if save, packs its profile.
func (e *Engine) Stop(ctx context.Context, save bool) (*Saved, error) {
	if !e.op.TryLock() {
		return nil, ErrBusy
	}
	defer e.op.Unlock()

	return e.stopLocked(ctx, save)
}

// stopLocked is Stop under op.
func (e *Engine) stopLocked(ctx context.Context, save bool) (*Saved, error) {
	e.mu.Lock()
	b := e.cur
	e.cur = nil
	e.mu.Unlock()

	if b == nil {
		if !save {
			return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
		}

		if e.kept == "" {
			return nil, ErrNotRunning
		}

		return e.openKept()
	}

	clean := e.end(ctx, b)

	defer e.teardown(b)

	if !save {
		e.cfg.Log.Info("a browser stopped")

		return nil, nil //nolint:nilnil // a stop without a save answers no pack and no refusal
	}

	if !clean {
		e.cfg.Log.Info("a browser stopped uncleanly, so its profile is not saved")

		return nil, ErrUncleanExit
	}

	if e.exitedBy != nil {
		e.exitedBy(b.profile)
	}

	if err := e.save(b); err != nil {
		e.cfg.Log.Warn("a profile could not be packed", "error", err)

		code, _ := refusal(err)
		if code == CodeInternal {
			return nil, ErrInternal
		}

		return nil, err
	}

	e.cfg.Log.Info("a browser stopped and its profile was packed")

	return e.openKept()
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

// teardown ends what a launch left and removes its directory.
func (e *Engine) teardown(b *browser) {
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

	if b.xvfb != nil {
		exited := child(b.xvfb)
		killGroup(b.xvfb, syscall.SIGTERM)

		within(exited, xvfbExitBound)
		killGroup(b.xvfb, syscall.SIGKILL)
		_ = b.xvfb.Wait() //nolint:errcheck // reaped, whatever its status
	}

	//nolint:gosec // G703: the launch's own directory, which the engine made under its state root
	if err := os.RemoveAll(b.dir); err != nil {
		e.cfg.Log.Warn("a launch directory was not removed", "error", err)
	}
}

// save packs b's profile into the kept pack.
func (e *Engine) save(b *browser) error {
	path := filepath.Join(e.cfg.State, savedPackName)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, savedPackMode)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(b.profile)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)

		return err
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

	if err == nil && info.Size() > MaxPack {
		err = ErrPackTooLarge
	}

	if err != nil {
		_ = os.Remove(path)

		return err
	}

	e.kept, e.keptSize = path, info.Size()

	return nil
}

// openKept is the kept pack, to be answered.
func (e *Engine) openKept() (*Saved, error) {
	f, err := os.OpenFile(e.kept, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		e.kept = ""

		return nil, ErrInternal
	}

	return &Saved{Size: e.keptSize, Body: f}, nil
}

// dropKept forgets the kept pack: a new launch is starting.
func (e *Engine) dropKept() {
	if e.kept != "" {
		_ = os.Remove(e.kept)
	}

	e.kept = ""
	e.keptSize = 0

	// AN EARLIER ENGINE'S is not answered either.
	_ = os.Remove(filepath.Join(e.cfg.State, savedPackName))
}

// Shutdown ends any browser without saving, for the engine's own stop, waiting for a
// start or stop under way to finish first.
func (e *Engine) Shutdown(ctx context.Context) {
	e.op.Lock()
	defer e.op.Unlock()

	_, _ = e.stopLocked(ctx, false) //nolint:errcheck // a stop without a save refuses nothing
}

// devtools is where the running browser's DevTools endpoint is.
func (e *Engine) devtools() (int, string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cur == nil {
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

	if e.cur == nil {
		return nil
	}

	return e.cur.hub
}

// Listeners are the four ports' listeners.
type Listeners struct {
	Control, CDP, View, Input net.Listener
}

// ServeOn serves the engine on ls until ctx ends or one of them fails, then ends any
// browser without saving.
func ServeOn(ctx context.Context, e *Engine, ls Listeners) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 4)

	var wg sync.WaitGroup

	run := func(f func() error) {
		wg.Go(func() {
			err := f()
			if err != nil {
				cancel()
			}

			errs <- err
		})
	}

	log := e.cfg.Log

	run(func() error { return ServeControl(ctx, ls.Control, e, log) })
	run(func() error { return serveCDP(ctx, ls.CDP, e.devtools, log) })
	run(func() error { return serveLive(ctx, ls.View, e.liveHub, false, log) })
	run(func() error { return serveLive(ctx, ls.Input, e.liveHub, true, log) })

	wg.Wait()
	close(errs)
	e.Shutdown(context.WithoutCancel(ctx))

	var first error

	for err := range errs {
		if err != nil && first == nil {
			first = err
		}
	}

	if first != nil {
		return fmt.Errorf("guestbrowser: a listener failed: %w", first)
	}

	return nil
}

// Serve listens on the four vsock ports and serves the engine on them until ctx ends.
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
