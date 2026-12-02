package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspace"
)

// A BROWSER CONTEXT'S PROFILE ON A NODE (#1023): a persisting session's saved pack, and
// the pack a start restores, each in a spool file of the node's own, named for its
// compute and session, private to the node's account. The node holds no key and no
// store's credential: the plane reads a saved pack over a profile stream and seals it,
// and opens a pack and writes it to the node before the start that restores it. A spool
// goes with its compute: a destroy that proves the VMM gone removes both of its files.

// WithBrowserProfiles keeps browser contexts' profiles under dir, which the node creates
// private to itself. Without it the node saves and restores none.
func WithBrowserProfiles(dir string) Option {
	return func(r *Runner) { r.profiles = dir }
}

// The spool files of a compute's session: the pack its save kept, and the pack a start
// restores.
const (
	profileSaved  = ".save"
	profileLoaded = ".load"
)

// spoolDirOf is the directory a node name's spools are kept under: the hex of its name's
// SHA-256, from its exact bytes, so two names a case-folding filesystem would take for one,
// Worker and worker, never share a directory. A node logs it beside its name.
func spoolDirOf(node string) string {
	sum := sha256.Sum256([]byte(node))

	return "node-" + hex.EncodeToString(sum[:])
}

// errNoProfiles is a node keeping no browser profiles.
var errNoProfiles = errors.New("this node keeps no browser contexts' profiles (no profile directory)")

// profilePath is where compute's session's spool of suffix is.
func (r *Runner) profilePath(compute, session, suffix string) (string, error) {
	if r.profiles == "" {
		return "", errNoProfiles
	}

	if err := workspace.CheckID(compute); err != nil {
		return "", fmt.Errorf("the profile's compute: %w", err)
	}

	if err := workspace.CheckID(session); err != nil {
		return "", fmt.Errorf("the profile's session: %w", err)
	}

	return filepath.Join(r.profiles, compute+"-"+session+suffix), nil
}

// ensureProfiles makes the profile directory, private to this node's account.
func (r *Runner) ensureProfiles() error {
	if r.profiles == "" {
		return errNoProfiles
	}

	if err := (durablefile.Installer{}).MkdirAll(r.profiles, 0o700); err != nil {
		return fmt.Errorf("create the browser profiles' directory: %w", err)
	}

	// THE NAME BESIDE ITS SPOOLS, which a host renamed reads to say whose they are: installed
	// whole or not at all, once, and BEST EFFORT, since what it serves is a warning and never a
	// save or a push.
	if _, err := os.Lstat(filepath.Join(r.profiles, spoolNameFile)); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	_, err := (durablefile.Installer{}).InstallNew(r.profiles, spoolNameFile, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, r.node)

		return err
	})
	if err != nil && !errors.Is(err, fs.ErrExist) {
		r.log.Warn("could not record the node name beside its browser profiles", "error", err)
	}

	return nil
}

// browserSave stops a persisting session's browser with its profile saved, and keeps
// the pack in the compute's spool, answering its size and SHA-256. Asked again, it
// answers the pack it kept; a browser that kept nothing new is said so, which no asking
// again changes.
func (r *Runner) browserSave(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	if cmd.Browser == nil {
		return errors.New("a browser session's save names no session")
	}

	session := cmd.Browser.Session

	// HELD TO WHAT THE PLANE HAD LEFT OF ITS BOUND WHEN THIS PROCESS TOOK IT, from here on,
	// every lookup included: past it the plane has released the session without its save, and
	// a stop still waiting would hold this node's command loop for nothing.
	if cmd.Browser.SaveWithin < 0 {
		return errors.New("the save's bound passed while it waited to run")
	}

	if within := cmd.Browser.SaveWithin; within > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, time.Duration(within)*time.Millisecond)
		defer cancel()
	}

	path, err := r.profilePath(cmd.Compute, session, profileSaved)
	if err != nil {
		return err
	}

	// A PACK THIS NODE KEPT IS ANSWERED AGAIN, as it lies in its spool.
	if saved, err := profileOf(ctx, path); err == nil {
		out.Saved = &nodeapi.BrowserSaved{Profile: &saved}

		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the saved profile: %w", err)
	}

	host, err := capability[provider.BrowserHost](r.provider, "run a browser session")
	if err != nil {
		return err
	}

	_, found, err := r.provider.Find(ctx, name)

	switch {
	case err != nil:
		return fmt.Errorf("find %s: %w", name, err)
	case !found:
		// ITS VMM IS PROVED GONE, and its profile with it.
		out.Saved = &nodeapi.BrowserSaved{NothingKept: true}

		return nil
	}

	launch, err := r.launchOf(ctx, host, cmd.Compute, name, session, cmd.Browser.Launch)
	if err != nil {
		return err
	}

	if err := r.ensureProfiles(); err != nil {
		return err
	}

	saved, err := r.keepSave(ctx, host, name, session, launch, path)

	switch {
	case nothingKept(err):
		out.Saved = &nodeapi.BrowserSaved{NothingKept: true}

		return nil
	case err != nil:
		return fmt.Errorf("save the browser of session %s: %w", session, err)
	}

	out.Saved = &nodeapi.BrowserSaved{Profile: &saved}

	return nil
}

// launchOf is the launch a session's engine runs: the start this process answered, or the
// one the engine reports.
func (r *Runner) launchOf(ctx context.Context, host provider.BrowserHost, compute, name, session, recorded string,
) (string, error) {
	// THE LAUNCH ITS START RECORDED FIRST: a process that replaced the one that started it
	// asks the engine for that launch, whose pack a stop already made is kept for it.
	if recorded != "" {
		return recorded, nil
	}

	if known, ok := r.browsers.get(compute); ok {
		return known.launch, nil
	}

	report, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return "", fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	if report.Launch == "" {
		return "", fmt.Errorf("the session's browser engine is %s with no launch to save", report.State)
	}

	return report.Launch, nil
}

// keepSave asks the engine to stop launch with its profile saved, writing the pack to a
// staged file in the spool's directory as it arrives, and installs it at path only once
// it arrived whole.
func (r *Runner) keepSave(ctx context.Context, host provider.BrowserHost, name, session, launch, path string,
) (nodeapi.BrowserProfile, error) {
	var saved nodeapi.BrowserProfile

	_, err := (durablefile.Installer{}).InstallNew(filepath.Dir(path), filepath.Base(path), 0o600,
		func(w io.Writer) error {
			h := sha256.New()

			n, err := engineCall(ctx, host, name, session, func(conn net.Conn) (int64, error) {
				return guestbrowser.Stop(ctx, conn, launch, true, io.MultiWriter(w, h))
			})
			if err != nil {
				return err
			}

			saved = nodeapi.BrowserProfile{Size: n, Digest: hex.EncodeToString(h.Sum(nil))}

			return nil
		})

	// ANOTHER ASKING OF THE SAME SAVE KEPT IT FIRST: its pack is the answer.
	if errors.Is(err, fs.ErrExist) {
		return profileOf(ctx, path)
	}

	if err != nil {
		return nodeapi.BrowserProfile{}, err
	}

	if !nodeapi.ValidProfile(saved) {
		return nodeapi.BrowserProfile{}, fmt.Errorf("the saved profile of %d bytes is not one a context keeps",
			saved.Size)
	}

	return saved, nil
}

// nothingKept says a save's refusal is the engine's proof it kept nothing new: a browser
// that exited on its own, or a pack it could not make whole.
func nothingKept(err error) bool {
	for _, never := range []error{guestbrowser.ErrUncleanExit, guestbrowser.ErrPackInvalid, guestbrowser.ErrPackTooLarge} {
		if errors.Is(err, never) {
			return true
		}
	}

	return false
}

// profileOf is the size and SHA-256 of the pack at path, a regular file, read only until ctx
// ends.
func profileOf(ctx context.Context, path string) (nodeapi.BrowserProfile, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nodeapi.BrowserProfile{}, err
	}

	defer func() { _ = f.Close() }()

	return profileOfFile(ctx, f, info.Size(), filepath.Base(path))
}

// profileOfFile is the size and SHA-256 of the size bytes of f from its start. IT HEEDS ctx
// BETWEEN READS: a pack of 256 MiB hashed for a save with a moment left would otherwise hold
// the node's command loop, and the stop behind it, past the save's bound.
func profileOfFile(ctx context.Context, f *os.File, size int64, name string) (nodeapi.BrowserProfile, error) {
	if size <= 0 || size > nodeapi.MaxProfile {
		return nodeapi.BrowserProfile{}, fmt.Errorf("the profile at %s is %d bytes, which no pack is", name, size)
	}

	digest, err := hashOf(ctx, io.NewSectionReader(f, 0, size))
	if err != nil {
		return nodeapi.BrowserProfile{}, err
	}

	return nodeapi.BrowserProfile{Size: size, Digest: digest}, nil
}

// hashOf is the SHA-256 of what r holds, read only until ctx ends.
func hashOf(ctx context.Context, r io.Reader) (string, error) {
	h := sha256.New()
	heeding := readFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		return r.Read(p)
	})

	if _, err := io.Copy(h, heeding); err != nil {
		return "", err
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// readFunc is a reader of one function.
type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// loadedProfile opens the verified pack a start restores: the compute's session's load
// spool, which must be the pack the start names. Absent or another pack is
// errProfileAbsent, which the plane answers by pushing it again. THE DESCRIPTOR VERIFIED IS
// THE ONE RESTORED FROM: a push that replaces the spool meanwhile changes neither.
func (r *Runner) loadedProfile(ctx context.Context, compute, session string, want nodeapi.BrowserProfile,
) (*os.File, error) {
	path, err := r.profilePath(compute, session, profileLoaded)
	if err != nil {
		return nil, err
	}

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errProfileAbsent
	case err != nil:
		return nil, fmt.Errorf("open the profile to restore: %w", err)
	}

	got, err := profileOfFile(ctx, f, info.Size(), filepath.Base(path))

	switch {
	case err != nil:
		_ = f.Close()

		return nil, fmt.Errorf("read the profile to restore: %w", err)
	case got != want:
		_ = f.Close()

		return nil, errProfileAbsent
	}

	return f, nil
}

// errProfileAbsent is a start whose profile this node holds no verified pack of.
var errProfileAbsent = errors.New("this node holds no verified pack of the profile the start restores")

// spoolName is a spool's own name, <compute>-<session>.save or .load, and nothing else.
var spoolName = regexp.MustCompile(`^([0-9a-f]{32})-[0-9a-f]{32}\.(save|load)$`)

// forgetProfiles removes a compute's spool files, of every session, once its VMM is
// proved gone or never started. A file that cannot be removed is logged and left for the
// next sweep.
func (r *Runner) forgetProfiles(compute string) {
	if r.profiles == "" || workspace.CheckID(compute) != nil {
		return
	}

	entries, err := os.ReadDir(r.profiles)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not read the browser profiles' directory", "error", err)
		}

		return
	}

	for _, e := range entries {
		if m := spoolName.FindStringSubmatch(e.Name()); len(m) != 3 || m[1] != compute {
			continue
		}

		if err := os.Remove(filepath.Join(r.profiles, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not remove a browser session's profile", "compute", compute, "error", err)
		}
	}
}

// sweepProfiles removes every spool file whose compute the ledger no longer charges to
// this node as a browser session, and on this process's first sweep, before it has taken
// any command, every staged file an earlier process left; a staged file of this process's
// own may be a save or a push still being written, and is never touched. Nothing but a
// spool's or a staged file's name is removed, and a ledger that cannot say removes
// nothing.
func (r *Runner) sweepProfiles(ctx context.Context) {
	if r.profiles == "" {
		return
	}

	// LISTED BEFORE THE LEDGER IS ASKED: a spool written after the listing is not judged here,
	// and one listed belongs to a compute the ledger already charged when it was written, so a
	// push for a session placed meanwhile is never taken for one no session holds.
	entries, err := os.ReadDir(r.profiles)
	if err != nil {
		return
	}

	computes, err := r.workspaceComputesOrUnknown(ctx)
	if err != nil {
		return
	}

	for _, e := range entries {
		m := spoolName.FindStringSubmatch(e.Name())

		switch {
		case len(m) == 3 && computes[m[1]] == workspace.KindBrowserSession:
			continue
		case len(m) != 3 && (!durablefile.IsStagingName(e.Name()) || !r.earlier(e)):
			// A STAGED WRITE OF THIS PROCESS'S may be in flight; an earlier one's never finishes,
			// and goes at any sweep, so one whose removal failed is tried again.
			continue
		}

		if err := os.Remove(filepath.Join(r.profiles, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not remove a browser profile no session holds", "file", e.Name(), "error", err)
		}
	}
}

// earlier says e was last written before this process's runner was made; one that cannot
// be read is not said to be. IT READS THE WALL CLOCK: a clock stepped back after the start
// can make this process's own staged write look earlier, and that write then fails and is
// asked again; one stepped forward leaves an earlier process's file for a later sweep (#1193).
func (r *Runner) earlier(e fs.DirEntry) bool {
	info, err := e.Info()

	return err == nil && info.ModTime().Before(r.born)
}

// noteOtherNamesSpools says, once a process a directory, which spool directories beside this
// name's hold spools another node name wrote, by the name its marker records: a host renamed
// leaves its old name's, an end user's profile among them perhaps, which no sweep of this
// name may judge (#1206). It reads and removes nothing, so it runs whatever the plane answers.
func (r *Runner) noteOtherNamesSpools() {
	if r.profiles == "" {
		return
	}

	root := filepath.Dir(r.profiles)

	siblings, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not read the browser profiles' directory to find other node names' spools",
				"directory", root, "error", err)
		}

		return
	}

	for _, s := range siblings {
		if !s.IsDir() || s.Name() == filepath.Base(r.profiles) {
			continue
		}

		dir := filepath.Join(root, s.Name())

		held, err := os.ReadDir(dir)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			r.log.Warn("could not read another node name's browser profiles", "directory", dir, "error", err)

			continue
		}

		// SPOOLS ALONE ARE SAID: a profile, or one an earlier process was staging.
		spools := 0

		for _, e := range held {
			if e.Type().IsRegular() && (spoolName.MatchString(e.Name()) || durablefile.IsStagingName(e.Name())) {
				spools++
			}
		}

		if spools == 0 {
			continue
		}

		// A NAME THAT COULD NOT BE READ HIDES NOTHING: the spools are said all the same, and
		// the name is asked again at every sweep.
		name, err := nameOfSpools(dir)
		if err != nil {
			name = "(could not be read: " + err.Error() + ")"
		}

		// ONCE A PROCESS A DIRECTORY AND A NAME, swapped in one step: a marker mended since,
		// or read at last, is said once more by its name, and two sweeps at once say it once.
		if said, ok := r.notedSpools.Swap(dir, name); ok && said == name {
			continue
		}

		r.log.Warn("browser profiles another node name wrote are kept on this host, and no sweep of this "+
			"name removes them; remove them once that name's sessions are proved ended (#1206)", "node_name",
			name, "directory", dir, "files", spools)
	}
}

// nameOfSpools is the node name recorded in spool directory dir, or "(unrecorded)" when no
// marker is there, it is no regular file, or it holds no node name whose directory dir is.
// NOTHING BUT A REGULAR FILE IS OPENED, no link followed and no device or FIFO touched, and no
// more is read than a name holds: what is logged is a node name and never another file's.
func nameOfSpools(dir string) (string, error) {
	marker := filepath.Join(dir, spoolNameFile)

	info, err := os.Lstat(marker)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "(unrecorded)", nil
	case err != nil:
		return "", err
	case !info.Mode().IsRegular():
		return "(unrecorded)", nil
	}

	f, _, err := regularfile.Open(marker, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "(unrecorded)", nil
	case err != nil:
		return "", err
	}

	defer func() { _ = f.Close() }()

	name, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return "", err
	}

	// A NODE NAME AND THIS DIRECTORY'S, or none: no other bytes are said.
	if config.ValidateNodeName("node.name", string(name)) != nil || spoolDirOf(string(name)) != filepath.Base(dir) {
		return "(unrecorded)", nil
	}

	return string(name), nil
}

// spoolNameFile is the file in a node name's spool directory that holds the name, so a
// directory named by its digest can be told for whose it is.
const spoolNameFile = ".node-name"

// openBrowserProfile serves a profile stream (#1023): a session's saved pack to the plane,
// or a pack a start restores from it, only for a compute the ledger charges here as a
// browser session. It never reaches the guest.
func (r *Runner) openBrowserProfile(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	if _, err := instanceOf(open.Compute); err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	if workspace.CheckID(open.Session) != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no session")
	}

	p := open.Profile
	if p == nil || !nodeapi.ValidProfile(nodeapi.BrowserProfile{Size: p.Size, Digest: p.Digest}) ||
		(p.Direction != nodeapi.ProfileSave && p.Direction != nodeapi.ProfileLoad) {
		return nil, refuse(nodeapi.StreamNotPermitted, "the open names no profile this node carries")
	}

	computes, err := r.workspaceComputesOrUnknown(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a profile stream names a browser session here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which browser sessions it runs")
	}

	if computes[open.Compute] != workspace.KindBrowserSession {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such browser session")
	}

	if p.Direction == nodeapi.ProfileSave {
		return r.servedProfile(open.Compute, open.Session, nodeapi.BrowserProfile{Size: p.Size, Digest: p.Digest})
	}

	return r.receivedProfile(open.Compute, open.Session, nodeapi.BrowserProfile{Size: p.Size, Digest: p.Digest})
}

// servedProfile is a saved pack, read as the plane reads it, only when it is the pack the
// open names.
func (r *Runner) servedProfile(compute, session string, want nodeapi.BrowserProfile) (io.ReadWriteCloser, error) {
	path, err := r.profilePath(compute, session, profileSaved)
	if err != nil {
		return nil, refuse(nodeapi.StreamUnavailable, "this node keeps no browser profiles")
	}

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, refuse(nodeapi.StreamNotFound, "this node holds no saved profile of that session")
	case err != nil:
		r.log.Warn("could not open a saved browser profile", "compute", compute, "error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not read the saved profile")
	case info.Size() != want.Size:
		_ = f.Close()

		return nil, refuse(nodeapi.StreamNotFound, "this node's saved profile is not the one the open names")
	}

	return &servedPack{f: f, r: io.LimitReader(f, want.Size)}, nil
}

// servedPack is a saved pack read by the plane; what the plane sends is refused.
type servedPack struct {
	f *os.File
	r io.Reader
}

func (s *servedPack) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *servedPack) Write([]byte) (int, error) {
	return 0, errors.New("a saved profile's stream carries nothing to the node")
}

func (s *servedPack) CloseWrite() error { return nil }

func (s *servedPack) Close() error { return s.f.Close() }

// receivedProfile spools a pack the plane writes, bounded by the size the open names,
// and once the plane ends its half answers one line: ProfileLoaded once the pack is
// verified and installed as the session's load spool, or a refusal.
func (r *Runner) receivedProfile(compute, session string, want nodeapi.BrowserProfile) (io.ReadWriteCloser, error) {
	path, err := r.profilePath(compute, session, profileLoaded)
	if err != nil {
		return nil, refuse(nodeapi.StreamUnavailable, "this node keeps no browser profiles")
	}

	if err := r.ensureProfiles(); err != nil {
		r.log.Warn("could not make the browser profiles' directory", "error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not keep the profile")
	}

	dataR, dataW := io.Pipe()
	answerR, answerW := io.Pipe()

	p := &receivedPack{data: dataW, answer: answerR}

	// THE ONE DURABLE INSTALL, fed as the plane writes: the pack is installed as the
	// session's load spool only once it ended whole, and its verdict is the stream's one
	// answer line.
	go func() {
		_, err := (durablefile.Installer{}).Install(filepath.Dir(path), filepath.Base(path), 0o600,
			func(w io.Writer) error { return copyVerified(w, dataR, want) })
		_ = dataR.CloseWithError(errors.New("the profile was not taken"))

		verdict := nodeapi.ProfileLoaded

		switch {
		case errors.Is(err, errProfileNotWhole):
			verdict = nodeapi.StreamNotPermitted
		case err != nil:
			verdict = nodeapi.StreamUnavailable
		}

		// A VERDICT THAT CANNOT BE WRITTEN ENDS THE ANSWER, which the plane reads as no verdict.
		if _, werr := io.WriteString(answerW, verdict+"\n"); werr != nil {
			_ = answerW.CloseWithError(werr)

			return
		}

		_ = answerW.Close()
	}()

	return p, nil
}

// errProfileNotWhole is a pushed pack that is not the size and SHA-256 its open named.
var errProfileNotWhole = errors.New("the profile is not the pack its open named")

// copyVerified copies a pushed pack to w, at most its size and a byte more, and refuses
// one that is not exactly the pack want names.
func copyVerified(w io.Writer, r io.Reader, want nodeapi.BrowserProfile) error {
	h := sha256.New()

	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, want.Size+1))
	if err != nil {
		return err
	}

	if n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.Digest {
		return errProfileNotWhole
	}

	return nil
}

// receivedPack feeds what the plane writes to the profile's install, and answers the
// install's verdict once the plane ends its half.
type receivedPack struct {
	data   *io.PipeWriter
	answer *io.PipeReader
	once   sync.Once
}

func (p *receivedPack) Write(b []byte) (int, error) { return p.data.Write(b) }

func (p *receivedPack) Read(b []byte) (int, error) { return p.answer.Read(b) }

// CloseWrite is the plane's end of the pack, after which the install judges it whole or
// not and the verdict is read.
func (p *receivedPack) CloseWrite() error {
	p.once.Do(func() { _ = p.data.Close() })

	return nil
}

// Close ends the stream; a pack the plane never ended is never installed.
func (p *receivedPack) Close() error {
	p.once.Do(func() { _ = p.data.CloseWithError(errors.New("the profile stream ended before the profile")) })

	return p.answer.Close()
}
