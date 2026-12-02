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
	// ObjectKey is where a context's version is kept.
	ObjectKey(contextID, versionID string) (string, error)
	// Push opens the READY version v and writes it over a profile stream to the node that
	// runs session s, answering the pack once the node verified it.
	Push(ctx context.Context, node string, s browser.Session, v browser.Version) (nodeapi.BrowserProfile, error)
	// Pull reads s's saved pack from node, seals it into v's object, reads the object back
	// and verifies it is the pack v recorded, and answers the object's size.
	Pull(ctx context.Context, node string, s browser.Session, v browser.Version) (int64, error)
	// Remove proves a version's object gone, removing it when it is there.
	Remove(ctx context.Context, objectKey string) error
}

// WithProfiles is what carries a context's profiles; without it, a session of a context
// is refused and a save fails at once.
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
	if r.cfg.Contexts == nil || r.profiles == nil {
		return browser.Session{}, ErrContextsNotConfigured
	}

	// A CONTEXT'S SESSION TAKES ITS CONTEXT'S IDENTITY: one asked beside it is not what
	// the context pins.
	if req.Identity != nil {
		return browser.Session{}, fmt.Errorf("%w: a session of a context runs with its context's identity",
			alloc.ErrBrowserRefused)
	}

	for range startAttempts {
		view, err := r.alloc.BrowserContext(ctx, req.ContextID)
		if err != nil {
			return browser.Session{}, err
		}

		if view.Context.ApplicationID != req.ApplicationID {
			return browser.Session{}, alloc.ErrBrowserContextNotFound
		}

		s, err := r.contextStartOnce(ctx, req, view.Context, idle, lifetime, startWithin)
		if !errors.Is(err, alloc.ErrFenced) {
			return s, err
		}
	}

	return browser.Session{}, fmt.Errorf("browserctl: context %s moved each time its session was recorded",
		req.ContextID)
}

func (r *Requests) contextStartOnce(ctx context.Context, req StartRequest, c browser.Context, idle, lifetime,
	startWithin time.Duration,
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

		s, _, err := r.alloc.CreateBrowserSession(ctx, base)
		if err == nil {
			r.wake()
		}

		return s, err
	}

	asked, err := contextChoices(c)
	if err != nil {
		return browser.Session{}, err
	}

	if c.Pinned != "" {
		if goldens, err = r.notBefore(ctx, goldens, c.PinnedGoldenID); err != nil {
			return browser.Session{}, err
		}
	}

	base.Asked, base.Learn = asked, true

	var tried []error

	for _, golden := range goldens {
		base.GoldenID = golden

		s, _, err := r.alloc.CreateBrowserSession(ctx, base)
		if err == nil {
			r.wake()

			return s, nil
		}

		if !errors.Is(err, alloc.ErrNoCapacity) {
			return browser.Session{}, errors.Join(append(tried, err)...)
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
		// AS A SESSION'S OWN IS ASKED: its choices, the defaults filled.
		return askedIdentity([]byte(c.Chosen))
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

// pushProfile writes the READY version a session of a context starts from to its node,
// and answers the pack the node verified and holds; nil for a session that starts fresh.
func (c *Controller) pushProfile(ctx context.Context, s browser.Session, cmp workspace.Compute,
) (*nodeapi.BrowserProfile, error) {
	if s.FromVersion == "" {
		return nil, nil
	}

	if c.profiles == nil {
		return nil, ErrContextsNotConfigured
	}

	v, err := c.alloc.BrowserContextVersion(ctx, s.FromVersion)
	if err != nil {
		return nil, err
	}

	pushCtx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()

	p, err := c.profiles.Push(pushCtx, cmp.Node, s, v)
	if err != nil {
		return nil, fmt.Errorf("push context %s's version %s to %s: %w", s.ContextID, v.ID, cmp.Node, err)
	}

	return &p, nil
}

// transferTimeout bounds one push or pull of a profile.
const transferTimeout = 10 * time.Minute

// saved carries a persisting session's save one step, and answers whether it is settled:
// its version READY or failed, after which its compute is stopped. A session that never
// ran has nothing to save.
func (c *Controller) saved(ctx context.Context, s browser.Session, cmp workspace.Compute) (bool, error) {
	if !s.Persist || s.StartedAt.IsZero() || cmp.Phase != workspace.PhaseRunning {
		return true, nil
	}

	v, err := c.alloc.BrowserContextVersionOfSession(ctx, s.ID)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		if v, err = c.beginSave(ctx, s); err != nil || v.ID == "" {
			return v.ID == "" && err == nil, err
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

	if v.PlainDigest == "" {
		kept, err := c.askSave(ctx, s, cmp, v)
		if err != nil || !kept {
			return !kept && err == nil, err
		}

		if v, err = c.alloc.BrowserContextVersion(ctx, v.ID); err != nil {
			return false, err
		}
	}

	size, err := c.profiles.Pull(ctx, cmp.Node, s, v)
	if err != nil {
		return false, fmt.Errorf("keep session %s's save: %w", s.ID, err)
	}

	err = c.alloc.MarkContextVersionReady(ctx, v.ID, size, v.DataKeyID)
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

// beginSave records a persisting session's save: its version, its object and the data key
// it is sealed under, bounded from when its release was asked. A context deleted
// meanwhile has nothing to save into, and answers no version.
func (c *Controller) beginSave(ctx context.Context, s browser.Session) (browser.Version, error) {
	if c.profiles == nil {
		return browser.Version{}, nil
	}

	dataKey, err := c.profiles.DataKey(ctx, s.ContextID)
	if errors.Is(err, alloc.ErrBrowserContextNotFound) {
		return browser.Version{}, nil
	}

	if err != nil {
		return browser.Version{}, err
	}

	versionID, err := newID()
	if err != nil {
		return browser.Version{}, err
	}

	objectKey, err := c.profiles.ObjectKey(s.ContextID, versionID)
	if err != nil {
		return browser.Version{}, err
	}

	requested := s.RequestedAt
	if requested.IsZero() {
		requested = c.now()
	}

	v, err := c.alloc.BeginContextSave(ctx, alloc.ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: objectKey, DataKeyID: dataKey,
		SaveBy: requested.Add(c.Requests.saveTimeout())})
	if errors.Is(err, alloc.ErrBrowserContextNotFound) {
		return browser.Version{}, nil
	}

	return v, err
}

// saveTimeout is the save timeout in force.
func (r *Requests) saveTimeout() time.Duration {
	if r.cfg == nil {
		return 0
	}

	return r.cfg.Contexts.SaveTimeoutDuration()
}

// askSave asks the session's node to stop its browser with its profile saved, and records
// the pack it kept; it answers false when the node proved nothing new was kept, which
// fails the version.
func (c *Controller) askSave(ctx context.Context, s browser.Session, cmp workspace.Compute, v browser.Version,
) (bool, error) {
	res, _, err := c.computes.Ask(ctx, cmp.Node, nodeapi.CommandBrowserSave,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Browser: &nodeapi.BrowserStart{Session: s.ID}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserContexts})
	if err != nil || !res.OK || res.Workspace.Saved == nil {
		if err == nil && res.OK {
			return false, fmt.Errorf("the save of session %s answered and said nothing of its profile", s.ID)
		}

		return false, workspacectl.ResultErr(res, err)
	}

	saved := res.Workspace.Saved
	if saved.NothingKept {
		return false, c.failSave(ctx, s, v, "its browser kept nothing new")
	}

	if saved.Profile == nil || !nodeapi.ValidProfile(*saved.Profile) {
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
)

// sweep removes the objects of versions nothing needs, each recorded gone only on its
// store's proof, then forgets the rows of what is gone.
func (c *Controller) sweep(ctx context.Context) error {
	blobs, err := c.alloc.ContextBlobsToRemove(ctx, blobsAPass)
	if err != nil {
		return err
	}

	var errs []error

	for _, b := range blobs {
		if err := c.profiles.Remove(ctx, b.ObjectKey); err != nil {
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
