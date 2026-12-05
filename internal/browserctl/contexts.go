package browserctl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// newID is a fresh id of 32 lowercase hexadecimal digits, as the ledger's are.
func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("browserctl: draw an id: %w", err)
	}

	return hex.EncodeToString(b), nil
}

// AN APPLICATION'S BROWSER CONTEXTS ON THE CONTROLLER (#1023). A session of a context
// starts from its READY version, pushed to its node before its start; a persisting
// session's release saves its profile before its compute is stopped, and the version is
// READY only once its object was read back and verified. A save is bounded: past its
// bound, or once its node proves it kept nothing new, the version fails, the session is
// released without it, and its compute is stopped all the same, so a save never holds a
// session's capacity. What carries a profile to and from a store, sealed, is the
// assembly's (Profiles): this package holds no key and no store.

// ErrAnotherStore is a Profiles answer that a version is kept in a store this control plane
// is not configured with: none of it is read or removed here, and no asking again changes
// that until the configuration names its store again.
var ErrAnotherStore = errors.New("browserctl: the version is kept in another store")

// ErrNotThePack is a Profiles answer that the object at a version's key is proved not its
// pack: it does not authenticate under the version's data key, or opens to another pack.
// No asking again changes it, so the save fails; the object is left for the sweep, which
// alone removes what the ledger settled.
var ErrNotThePack = errors.New("browserctl: the object at the version's key is not its pack")

// ErrContextsNotConfigured is a session of a context asked of a control plane whose
// server.browsers.contexts is absent.
var ErrContextsNotConfigured = errors.New("browserctl: this control plane keeps no browser contexts " +
	"(server.browsers.contexts is not configured)")

// Profiles carries a context's profiles between the store and a session's node, sealed
// on the plane: the assembly's, which holds the sealing keys and the store.
type Profiles interface {
	// DataKey answers the id of a standing context's data key, made when it has none; a
	// deleted context is alloc.ErrBrowserContextNotFound.
	DataKey(ctx context.Context, contextID string) (string, error)
	// ObjectKey is where a context's version is kept, in the store Store names.
	ObjectKey(contextID, versionID string) (string, error)
	Store() string
	// Push opens the READY version v and writes it over a profile stream to the node that
	// runs session s, answering the pack once the node verified it.
	Push(ctx context.Context, node string, s browser.Session, v browser.Version) (nodeapi.BrowserProfile, error)
	// Pull reads s's saved pack from node, seals it into v's object, reads the object back
	// and verifies it is the pack v recorded, and answers the object's size.
	Pull(ctx context.Context, node string, s browser.Session, v browser.Version) (int64, error)
	// Remove proves a version's object gone, removing it when it is there.
	Remove(ctx context.Context, objectKey string) error
}

// WithProfiles is what carries a context's profiles, which only the controller pushes and
// saves; without it, a session of a context is still recorded (the edge's requests hold no
// profiles) and a controller's save fails at once.
func WithProfiles(p Profiles) Option { return func(o *options) { o.profiles = p } }

// ContextIdentity is the identity a context records as its choices: raw's chosen fields,
// as one JSON object, with the defaults a session's own identity is given filled; nil is
// DefaultIdentity's. A field no browser can be given is refused as alloc.ErrBrowserRefused,
// naming it.
func ContextIdentity(raw []byte) (string, error) { return askedIdentity(raw) }

// startAttempts bounds how often a start reads its context again after it moved.
const startAttempts = 4

// contextStart records a session of a context: on its pinned golden, sending its pinned
// identity whole, while that golden is published; otherwise on the newest it can be
// placed on, learning the guest's own fields, never on a golden published before its pin.
func (r *Requests) contextStart(ctx context.Context, req StartRequest, idle, lifetime, startWithin time.Duration,
) (browser.Session, error) {
	// CONTEXTS KEPT IS THE CONFIGURATION'S WORD: the edge's requests carry no profiles,
	// which only the controller that saves and pushes them holds.
	if r.cfg.Contexts == nil {
		return browser.Session{}, ErrContextsNotConfigured
	}

	// A CONTEXT'S SESSION TAKES ITS CONTEXT'S IDENTITY: one asked beside it is not what
	// the context pins.
	if req.Identity != nil {
		return browser.Session{}, fmt.Errorf("%w: a session of a context runs with its context's identity",
			alloc.ErrBrowserRefused)
	}

	var last error

	for range startAttempts {
		view, err := r.alloc.BrowserContextOf(ctx, req.ApplicationID, req.ContextID)
		if err != nil {
			return browser.Session{}, err
		}

		// A WRITER REFUSES A SECOND BEFORE ANY GOLDEN IS CHOSEN, locked while it runs and
		// naming its save's wait while that is in flight, so a golden gone meanwhile does not
		// hide why; the transaction that records a session decides again.
		if req.Persist {
			if err := r.alloc.ContextWriterAdmits(ctx, req.ApplicationID, req.ContextID,
				r.cfg.Contexts.SaveTimeoutDuration()); err != nil {
				return browser.Session{}, err
			}
		}

		// A CONTEXT MOVED, OR A GOLDEN RETIRED, SINCE IT WAS READ: chosen again, from what
		// stands now, its pin's rules applied again.
		s, err := r.contextStartOnce(ctx, req, view.Context, idle, lifetime, startWithin, r.createSession)
		if !errors.Is(err, alloc.ErrFenced) && !errors.Is(err, alloc.ErrGoldenRetired) {
			return s, err
		}

		last = err
	}

	// GOLDENS RETIRED UNDER EVERY ATTEMPT left no room: the capacity's answer, asked again.
	if errors.Is(last, alloc.ErrGoldenRetired) {
		return browser.Session{}, last
	}

	return browser.Session{}, fmt.Errorf("browserctl: context %s moved each time its session was recorded",
		req.ContextID)
}

// createSession records a session as an application's request asks it.
func (r *Requests) createSession(ctx context.Context, req alloc.BrowserSessionRequest) (browser.Session, error) {
	s, _, err := r.alloc.CreateBrowserSession(ctx, req)

	return s, err
}

// contextStartOnce chooses a context's session (its golden and the identity it asks) from
// what stands now and records it through create: an application's request, or a
// keep-alive's firing (#1032), which choose alike.
func (r *Requests) contextStartOnce(ctx context.Context, req StartRequest, c browser.Context, idle, lifetime,
	startWithin time.Duration, create func(context.Context, alloc.BrowserSessionRequest) (browser.Session, error),
) (browser.Session, error) {
	goldens, err := r.browserGoldens(ctx)
	if err != nil {
		return browser.Session{}, err
	}

	base := alloc.BrowserSessionRequest{
		ApplicationID: req.ApplicationID, KeyID: req.KeyID, ContextID: c.ID, ContextEpoch: c.Epoch,
		Persist: req.Persist, SaveTimeout: r.cfg.Contexts.SaveTimeoutDuration(), Interactive: req.Interactive,
		IdleTimeout: idle, Lifetime: lifetime, StartWithin: startWithin,
	}

	// ON ITS PIN WHILE ITS GOLDEN IS PUBLISHED, WHOLE AND LEARNING NOTHING.
	if c.Pinned != "" && slices.Contains(goldens, c.PinnedGoldenID) {
		base.GoldenID, base.Asked, base.Learn = c.PinnedGoldenID, c.Pinned, false

		s, err := create(ctx, base)
		if err == nil {
			r.wake()
		}

		return s, err
	}

	if c.Pinned != "" {
		if goldens, err = r.notBefore(ctx, goldens, c.PinnedGoldenID); err != nil {
			return browser.Session{}, err
		}
	}

	asked, err := contextChoices(c)
	if err != nil {
		return browser.Session{}, err
	}

	base.Asked, base.Learn = asked, true

	var tried []error

	for _, golden := range goldens {
		base.GoldenID = golden

		s, err := create(ctx, base)
		if err == nil {
			r.wake()

			return s, nil
		}

		// AN ANSWER THAT IS NOT CAPACITY'S IS ITS OWN, never joined to an earlier golden's: a
		// retirement before it would make it look worth asking again, after a write whose
		// commit could not be told.
		if !errors.Is(err, alloc.ErrNoCapacity) {
			return browser.Session{}, err
		}

		tried = append(tried, err)
	}

	if len(tried) == 0 {
		return browser.Session{}, ErrNoGolden
	}

	return browser.Session{}, errors.Join(tried...)
}

// contextChoices is the identity a session off its context's pin asks, learning: the
// pinned identity's chosen fields, or the context's own while it has no pin.
func contextChoices(c browser.Context) (string, error) {
	if c.Pinned == "" {
		// AS A SESSION'S OWN IS ASKED: its choices, the defaults filled. One the ledger holds
		// that a browser cannot take is no fault of the request's.
		asked, err := askedIdentity([]byte(c.Chosen))
		if err != nil {
			// ITS REASON KEPT AS WORDS, never as the refusal it was of a request.
			return "", fmt.Errorf("browserctl: context %s's recorded identity is not one a browser can be given: %s",
				c.ID, err.Error())
		}

		return asked, nil
	}

	id, err := guestbrowser.DecodeIdentity([]byte(c.Pinned))
	if err != nil {
		return "", fmt.Errorf("browserctl: context %s's pinned identity: %w", c.ID, err)
	}

	encoded, err := json.Marshal(id.Chosen())
	if err != nil {
		return "", fmt.Errorf("browserctl: encode context %s's identity: %w", c.ID, err)
	}

	return string(encoded), nil
}

// notBefore is goldens, newest first, without any published before pinned: Chrome
// cannot open a profile a newer build wrote, so a context never moves to an older
// golden. A pinned golden the ledger no longer holds leaves them all.
func (r *Requests) notBefore(ctx context.Context, goldens []string, pinned string) ([]string, error) {
	pin, err := r.alloc.Golden(ctx, pinned)

	switch {
	case errors.Is(err, alloc.ErrGoldenNotFound):
		return goldens, nil
	case err != nil:
		return nil, err
	case pin.State == workspace.GoldenPublished:
		// ITS PIN STANDS WHILE ITS GOLDEN IS PUBLISHED, and this configuration offers it no
		// more: no session of it starts here until one of the two changes.
		return nil, fmt.Errorf("%w: its context's golden is published and not offered here", ErrNoGolden)
	}

	var out []string

	for _, id := range goldens {
		g, err := r.alloc.Golden(ctx, id)
		if err != nil {
			return nil, err
		}

		if strings.Compare(g.PublishedAt, pin.PublishedAt) >= 0 {
			out = append(out, id)
		}
	}

	return out, nil
}

// launchWire is the oldest wire any session's launch goes to: a process that refuses it what a
// workspace is (VersionBrowserPublic, #1469), which also carries contexts (VersionBrowserContexts),
// so a context's first start, which restores no profile and whose release still saves one, goes
// only where it can be saved.
const launchWire = max(nodeapi.VersionBrowserPublic, nodeapi.VersionBrowserContexts)

// launchWireOf is the oldest wire session s's launch goes to: launchWire, and for a
// keep-alive's session (#1032) only a process that probes.
func launchWireOf(s browser.Session) int {
	if s.KeepAliveRun != "" {
		return max(launchWire, nodeapi.VersionBrowserProbe)
	}

	return launchWire
}

// profileOf is the profile a session's start restores, pushed to its node first: none for
// a session that starts fresh.
func (c *Controller) profileOf(ctx context.Context, s browser.Session, cmp workspace.Compute,
) (*nodeapi.BrowserProfile, error) {
	if s.FromVersion == "" {
		var none *nodeapi.BrowserProfile

		return none, nil
	}

	return c.pushProfile(ctx, s, cmp)
}

// pushProfile writes the READY version a session of a context starts from to its node,
// and answers the pack the node verified and holds; nil for a session that starts fresh.
func (c *Controller) pushProfile(ctx context.Context, s browser.Session, cmp workspace.Compute,
) (*nodeapi.BrowserProfile, error) {
	if c.profiles == nil {
		return nil, ErrContextsNotConfigured
	}

	v, err := c.alloc.BrowserContextVersion(ctx, s.FromVersion)
	if err != nil {
		return nil, err
	}

	// A PUSH IS HELD TO ITS SESSION'S START, whose deadline releases it.
	within := transferTimeout
	if !s.StartBy.IsZero() {
		within = min(within, max(s.StartBy.Sub(c.now()), 0))
	}

	pushCtx, cancel := context.WithTimeout(ctx, within)
	defer cancel()

	p, err := c.profiles.Push(pushCtx, cmp.Node, s, v)

	switch {
	case errors.Is(err, ErrAnotherStore):
		// ITS VERSION IS IN ANOTHER STORE: this control plane can never restore it.
		if rerr := c.alloc.RequestBrowserRelease(ctx, s.ID, browser.ReleaseContextUnavailable,
			controllerName); rerr != nil {
			return nil, errors.Join(err, rerr)
		}

		return nil, fmt.Errorf("session %s starts from version %s: %w", s.ID, v.ID, err)
	case errors.Is(err, alloc.ErrNoDataKey), errors.Is(err, alloc.ErrBrowserContextNotFound):
		// ITS CONTEXT WAS DELETED BEFORE ITS START: no asking again restores it, so its start
		// is released as one that can never succeed.
		if rerr := c.alloc.RequestBrowserRelease(ctx, s.ID, browser.ReleaseContextDeleted, controllerName); rerr != nil {
			return nil, errors.Join(err, rerr)
		}

		return nil, fmt.Errorf("context %s was deleted before session %s started: %w", s.ContextID, s.ID, err)
	case err != nil:
		return nil, fmt.Errorf("push context %s's version %s to %s: %w", s.ContextID, v.ID, cmp.Node, err)
	}

	return &p, nil
}

// transferTimeout bounds one push of a profile.
const transferTimeout = 10 * time.Minute

// saveBound is when a persisting session's save must be kept by: save_timeout from when
// its release was asked, read from the ledger, so every pass, and every controller, holds
// it to the same instant.
func (c *Controller) saveBound(s browser.Session) time.Time {
	requested := s.RequestedAt
	if requested.IsZero() {
		requested = s.StartedAt
	}

	return requested.Add(c.saveTimeout())
}

// saved carries a persisting session's save one step, and answers whether it is settled:
// its version READY or failed, or no save begun that ever can be, after which its compute
// is stopped. A session that never ran has nothing to save. NOTHING HERE OUTLIVES THE
// SAVE'S BOUND: past it the save fails, and each node command and transfer is held to
// it, so a save never holds the session's capacity past save_timeout.
func (c *Controller) saved(ctx context.Context, s browser.Session, cmp workspace.Compute) (bool, error) {
	if !s.Persist || s.StartedAt.IsZero() || cmp.Phase != workspace.PhaseRunning {
		return true, nil
	}

	bound := c.saveBound(s)

	v, err := c.alloc.BrowserContextVersionOfSession(ctx, s.ID)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		// A KEEP-ALIVE SAVES ONLY A PROVED SIGN-IN (#1032): a profile its probe found signed
		// out, or could not tell, would replace the READY version its end user signed in to.
		if s.KeepAliveRun != "" {
			saves, err := c.keepAliveSaves(ctx, s)
			if err != nil {
				return false, err
			}

			if !saves {
				return true, c.alloc.DeclineKeepAliveSave(ctx, s.ID)
			}
		}

		var why string

		if v, why, err = c.beginSave(ctx, s, bound); why != "" {
			return true, c.alloc.ReleasedWithoutSave(ctx, s.ID, why)
		}

		if err != nil {
			return false, err
		}
	case err != nil:
		return false, err
	}

	if v.State != browser.VersionSaving {
		return true, nil
	}

	// A SAVE PAST ITS BOUND IS FAILED, and the session released without it.
	if !c.now().Before(v.SaveBy) {
		return true, c.failSave(ctx, s, v, "its save was not kept within server.browsers.contexts.save_timeout")
	}

	if c.profiles == nil {
		return true, c.failSave(ctx, s, v, "this control plane keeps no browser contexts now")
	}

	// THE BOUND AS TIME LEFT BY THIS CONTROLLER'S CLOCK, which a deadline on another
	// would misread.
	bounded, cancel := context.WithTimeout(ctx, v.SaveBy.Sub(c.now()))
	defer cancel()

	if v.PlainDigest == "" {
		kept, err := c.askSave(bounded, s, cmp, v)
		if err != nil || !kept {
			return !kept && err == nil, err
		}

		if v, err = c.alloc.BrowserContextVersion(ctx, v.ID); err != nil {
			return false, err
		}
	}

	size, err := c.profiles.Pull(bounded, cmp.Node, s, v)

	switch {
	case errors.Is(err, alloc.ErrNoDataKey), errors.Is(err, alloc.ErrBrowserContextNotFound):
		// ITS CONTEXT WAS DELETED: its data key is gone, which no asking again changes.
		return true, c.failSave(ctx, s, v, "its context was deleted while it was saved")
	case errors.Is(err, ErrNotThePack):
		return true, c.failSave(ctx, s, v, "the store holds another object at its key")
	case err != nil:
		return false, fmt.Errorf("keep session %s's save: %w", s.ID, err)
	}

	// THE COMMIT TOO IS HELD TO THE BOUND: a transaction still open at it is ended, and the
	// next pass finds the bound passed.
	err = c.alloc.MarkContextVersionReady(bounded, v.ID, size, v.DataKeyID)
	if errors.Is(err, alloc.ErrContextVersionRefused) {
		c.log.Info("a browser context's save was refused", "session", s.ID, "version", v.ID, "error", err)

		return true, nil
	}

	if err == nil {
		c.log.Info("a browser context's save is ready", "session", s.ID, "context", s.ContextID, "version", v.ID,
			"bytes", size)
	}

	return err == nil, err
}

// beginSave records a persisting session's save, bounded by bound: its version, its object
// and the data key it is sealed under. It answers why no save can begin, when none ever
// can (contexts no longer kept, its context deleted, its bound passed before a data key
// could be had), which releases the session without one.
func (c *Controller) beginSave(ctx context.Context, s browser.Session, bound time.Time) (browser.Version, string,
	error,
) {
	if c.profiles == nil {
		return browser.Version{}, "this control plane keeps no browser contexts now", nil
	}

	if !c.now().Before(bound) {
		return browser.Version{}, "its save could not begin within server.browsers.contexts.save_timeout", nil
	}

	keyCtx, cancel := context.WithTimeout(ctx, bound.Sub(c.now()))
	defer cancel()

	dataKey, err := c.profiles.DataKey(keyCtx, s.ContextID)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		return browser.Version{}, "its context was deleted", nil
	case err != nil:
		return browser.Version{}, "", err
	}

	versionID, err := newID()
	if err != nil {
		return browser.Version{}, "", err
	}

	objectKey, err := c.profiles.ObjectKey(s.ContextID, versionID)
	if err != nil {
		return browser.Version{}, "", err
	}

	v, err := c.alloc.BeginContextSave(ctx, alloc.ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: objectKey, Store: c.profiles.Store(), DataKeyID: dataKey, SaveBy: bound})
	if errors.Is(err, alloc.ErrBrowserContextNotFound) {
		return browser.Version{}, "its context was deleted", nil
	}

	return v, "", err
}

// saveTimeout is the save timeout in force.
func (r *Requests) saveTimeout() time.Duration {
	if r.cfg == nil {
		return config.DefaultBrowserSaveTimeout
	}

	return r.cfg.Contexts.SaveTimeoutDuration()
}

// saveWithin is the time left to bound in milliseconds, at least one: a save sent with no
// time left is answered at once by its node, never held unbounded.
func saveWithin(bound, now time.Time) int64 {
	return max(bound.Sub(now).Milliseconds(), 1)
}

// askSave asks the session's node to stop its browser with its profile saved, naming the
// launch its start recorded, and records the pack it kept; it answers false when the node
// proved nothing new was kept, which fails the version. An answer that says both, or
// neither, is no answer.
func (c *Controller) askSave(ctx context.Context, s browser.Session, cmp workspace.Compute, v browser.Version,
) (bool, error) {
	res, _, err := c.computes.Ask(ctx, cmp.Node, nodeapi.CommandBrowserSave,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider,
			Browser: &nodeapi.BrowserStart{Session: s.ID, Launch: s.Launch, SaveWithin: saveWithin(v.SaveBy, c.now())}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserContexts,
			SaveBy: v.SaveBy})
	if err != nil || !res.OK {
		return false, workspacectl.ResultErr(res, err)
	}

	saved := res.Workspace.Saved

	switch {
	case saved == nil || saved.NothingKept == (saved.Profile != nil):
		return false, fmt.Errorf("the save of session %s answered neither a profile nor that nothing was kept, "+
			"or both", s.ID)
	case saved.NothingKept:
		return false, c.failSave(ctx, s, v, "its browser kept nothing new")
	case !nodeapi.ValidProfile(*saved.Profile):
		return false, fmt.Errorf("the save of session %s answered a profile that is not one", s.ID)
	}

	if err := c.alloc.RecordContextSaved(ctx, v.ID, saved.Profile.Size, saved.Profile.Digest); err != nil {
		return false, err
	}

	return true, nil
}

// failSave fails a version with why, which its session records too.
func (c *Controller) failSave(ctx context.Context, s browser.Session, v browser.Version, why string) error {
	c.log.Warn("a browser context's save failed; its session is released without it", "session", s.ID,
		"context", s.ContextID, "version", v.ID, "why", why)

	return c.alloc.FailContextVersion(ctx, v.ID, why)
}

// sweepEvery is how often a pass removes the objects nothing needs, and blobsAPass how
// many at most.
const (
	sweepEvery = time.Minute
	blobsAPass = 64
	// removeTimeout bounds one object's delete in a sweep.
	removeTimeout = time.Minute
)

// sweep removes the objects of versions nothing needs, each recorded gone only on its
// store's proof, then forgets the rows of what is gone.
func (c *Controller) sweep(ctx context.Context) error {
	// ONLY THIS STORE'S OBJECTS ARE LISTED: one kept in another is never proved gone through
	// this one, and its row stays until a control plane configured with that store removes it.
	blobs, err := c.alloc.ContextBlobsToRemove(ctx, c.profiles.Store(), blobsAPass)
	if err != nil {
		return err
	}

	var errs []error

	for _, b := range blobs {
		// EACH DELETE BOUNDED, so a store that never answers holds no sweep, and every later
		// one, for good.
		removeCtx, cancel := context.WithTimeout(ctx, removeTimeout)
		err := c.profiles.Remove(removeCtx, b.ObjectKey)

		cancel()

		if err != nil {
			errs = append(errs, fmt.Errorf("remove version %s's object: %w", b.VersionID, err))

			continue
		}

		if err := c.alloc.MarkContextBlobGone(ctx, b.VersionID); err != nil {
			errs = append(errs, err)
		}
	}

	if _, err := c.alloc.ForgetGoneContexts(ctx, blobsAPass); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}
