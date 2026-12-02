package app

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/contextstore"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/sealing"
)

// A BROWSER CONTEXT'S PROFILES ON THE CONTROL PLANE (#1023): a saved pack read from its
// session's node is sealed here, under its context's own data key, as it arrives, kept
// in the context store, and read back and opened before its version is READY; a READY
// version is opened here as it is written to the node a session starts on. The plane
// holds the keys and the store's credential; a node holds neither, and a store holds
// nothing it could open.

// ProfileStreams opens a profile stream to a node: the plane's relay.
type ProfileStreams interface {
	OpenNodeStream(ctx context.Context, nodeName string, open nodeapi.StreamOpen) (io.ReadWriteCloser, error)
}

// browserProfiles is browserctl.Profiles over the sealing ring, the context store and the
// plane's relay.
type browserProfiles struct {
	a          *alloc.Allocator
	ring       func(ctx context.Context) sealing.Ring
	store      contextstore.Store
	streams    ProfileStreams
	deployment string
	// spool is where a sealed pack is staged before it is put, under the identity
	// directory: ciphertext alone, removed once put.
	spool string
}

var _ browserctl.Profiles = (*browserProfiles)(nil)

// browserContextsSpool is the spool's name under the identity directory.
const browserContextsSpool = "browser-contexts-spool"

// NewContextStore is the store server.browsers.contexts names.
func NewContextStore(block *config.BrowserContextsConfig) (contextstore.Store, error) {
	if s3 := block.ContextStoreS3(); s3 != nil {
		return contextstore.NewS3(*s3, awscreds.Default())
	}

	return contextstore.NewDirectory(block.Store.Directory)
}

// newBrowserProfiles carries contexts' profiles for this control plane, nil when
// server.browsers.contexts is absent.
func newBrowserProfiles(cfg *config.Config, a *alloc.Allocator, streams ProfileStreams, deployment string,
	store contextstore.Store,
) (*browserProfiles, error) {
	if cfg.Server == nil || cfg.Server.Browsers == nil || cfg.Server.Browsers.Contexts == nil {
		return nil, nil
	}

	if store == nil {
		var err error
		if store, err = NewContextStore(cfg.Server.Browsers.Contexts); err != nil {
			return nil, fmt.Errorf("server.browsers.contexts.store: %w", err)
		}
	}

	return &browserProfiles{
		a: a, store: store, streams: streams, deployment: deployment,
		spool: filepath.Join(cfg.Server.IdentityDir, browserContextsSpool),
		ring:  func(ctx context.Context) sealing.Ring { return SealingRing(ctx, cfg, deployment, a) },
	}, nil
}

// ObjectKey is where a context's version is kept.
func (p *browserProfiles) ObjectKey(contextID, versionID string) (string, error) {
	return contextstore.Key(p.deployment, contextID, versionID)
}

// contextKeyAttempts bounds how often a context's data key is prepared again after a
// rotation replaced the key it was wrapped under.
const contextKeyAttempts = 3

// DataKey is a standing context's data key, made and wrapped under the current key when it
// has none: wrapped before the ledger's transaction, and recorded only while the context
// stands, so a deleted context never has one again.
func (p *browserProfiles) DataKey(ctx context.Context, contextID string) (string, error) {
	domain := string(sealing.DomainBrowserContexts)

	for range contextKeyAttempts {
		dk, err := p.a.ExistingDataKey(ctx, domain, contextID)
		if err == nil || !errors.Is(err, alloc.ErrNoDataKey) {
			return dk.ID, err
		}

		keyID, err := p.a.CurrentSealingKey(ctx)
		if err != nil {
			return "", err
		}

		id, err := sealing.NewID()
		if err != nil {
			return "", err
		}

		prepared := alloc.DataKey{ID: id, Domain: domain, Owner: contextID, KeyID: keyID}

		if prepared.Wrapped, err = p.ring(ctx).WrapNewDataKey(ctx, dataKeyPlace(prepared)); err != nil {
			return "", fmt.Errorf("make browser context %s's data key: %w", contextID, err)
		}

		dk, err = p.a.RecordBrowserContextDataKey(ctx, contextID, prepared)
		if !errors.Is(err, alloc.ErrSealingKeyMoved) {
			return dk.ID, err
		}
	}

	return "", fmt.Errorf("browser context %s's data key: the current key changed under %d attempts: %w", contextID,
		contextKeyAttempts, alloc.ErrSealingKeyMoved)
}

// versionKey is the data key a version is sealed under: its context's, which must still
// be the one it names. Opening never makes one.
func (p *browserProfiles) versionKey(ctx context.Context, v browser.Version) (alloc.DataKey, error) {
	dk, err := p.a.ExistingDataKey(ctx, string(sealing.DomainBrowserContexts), v.ContextID)
	if err != nil {
		return alloc.DataKey{}, err
	}

	if dk.ID != v.DataKeyID {
		return alloc.DataKey{}, fmt.Errorf("browser context %s's data key is not the one version %s names", v.ContextID,
			v.ID)
	}

	return dk, nil
}

// versionPlace is where a version's sealed object belongs: its context's data key, bound
// to the version, so one version's object never opens as another's.
func versionPlace(dk alloc.DataKey, v browser.Version) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainBrowserContexts, Owner: v.ContextID, DataKeyID: dk.ID,
		Fields: []sealing.Field{{Name: "version", Value: v.ID}}}
}

// Pull reads session s's saved pack from node, seals it into a staged file as it
// arrives, puts it at v's object, and answers the object's size only once it was read
// back, opened and found to be the pack v recorded.
func (p *browserProfiles) Pull(ctx context.Context, node string, s browser.Session, v browser.Version) (int64,
	error,
) {
	if !nodeapi.ValidProfile(nodeapi.BrowserProfile{Size: v.PlainSize, Digest: v.PlainDigest}) {
		return 0, fmt.Errorf("version %s records no saved profile", v.ID)
	}

	dk, err := p.versionKey(ctx, v)
	if err != nil {
		return 0, err
	}

	staged, sealedDigest, sealedSize, err := p.sealFromNode(ctx, node, s, v, dk)
	if err != nil {
		return 0, err
	}

	defer func() {
		_ = staged.Close()
		_ = os.Remove(staged.Name())
	}()

	// A PUT ASKED AGAIN FINDS ITS OBJECT, which the read-back below judges.
	if err := p.store.Put(ctx, v.ObjectKey, staged, sealedSize, sealedDigest); err != nil &&
		!errors.Is(err, contextstore.ErrObjectExists) {
		return 0, fmt.Errorf("keep version %s: %w", v.ID, err)
	}

	size, err := p.verify(ctx, v, dk)
	if err != nil {
		// AN OBJECT THAT IS NOT THE PACK IS REMOVED, so the next asking puts it again.
		if rerr := p.store.Delete(ctx, v.ObjectKey); rerr != nil {
			err = errors.Join(err, rerr)
		}

		return 0, fmt.Errorf("verify version %s: %w", v.ID, err)
	}

	return size, nil
}

// sealFromNode reads s's saved pack from node and seals it into a staged file, answering
// the file, its SHA-256 and its size; a pack that is not the one v recorded is refused.
func (p *browserProfiles) sealFromNode(ctx context.Context, node string, s browser.Session, v browser.Version,
	dk alloc.DataKey,
) (*os.File, string, int64, error) {
	stream, err := p.streams.OpenNodeStream(ctx, node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamBrowserProfile, Compute: s.ComputeID, Session: s.ID,
		Profile: &nodeapi.ProfileTransfer{Direction: nodeapi.ProfileSave, Size: v.PlainSize, Digest: v.PlainDigest},
	})
	if err != nil {
		return nil, "", 0, fmt.Errorf("open session %s's saved profile on %s: %w", s.ID, node, err)
	}

	defer func() { _ = stream.Close() }()

	if err := (durablefile.Installer{}).MkdirAll(p.spool, 0o700); err != nil {
		return nil, "", 0, fmt.Errorf("make the contexts' spool: %w", err)
	}

	staged, err := os.CreateTemp(p.spool, "sealed-*")
	if err != nil {
		return nil, "", 0, fmt.Errorf("stage version %s: %w", v.ID, err)
	}

	fail := func(err error) (*os.File, string, int64, error) {
		_ = staged.Close()
		_ = os.Remove(staged.Name())

		return nil, "", 0, err
	}

	sealedHash := sha256.New()

	sealer, err := p.ring(ctx).SealStream(ctx, dataKeyPlace(dk), dk.Wrapped, versionPlace(dk, v),
		io.MultiWriter(staged, sealedHash))
	if err != nil {
		return fail(fmt.Errorf("seal version %s: %w", v.ID, err))
	}

	plainHash := sha256.New()

	n, err := io.Copy(io.MultiWriter(sealer, plainHash), io.LimitReader(stream, v.PlainSize+1))
	if err != nil {
		return fail(fmt.Errorf("read session %s's saved profile: %w", s.ID, err))
	}

	if n != v.PlainSize || hex.EncodeToString(plainHash.Sum(nil)) != v.PlainDigest {
		return fail(fmt.Errorf("session %s's saved profile is not the pack its save answered", s.ID))
	}

	if err := sealer.Close(); err != nil {
		return fail(fmt.Errorf("seal version %s: %w", v.ID, err))
	}

	info, err := staged.Stat()
	if err != nil {
		return fail(err)
	}

	if want := n + sealing.StreamOverhead(n); info.Size() != want {
		return fail(fmt.Errorf("version %s sealed to %d bytes, not %d", v.ID, info.Size(), want))
	}

	return staged, hex.EncodeToString(sealedHash.Sum(nil)), info.Size(), nil
}

// verify reads v's object back and opens it whole, and answers its size only when what it
// opens to is the pack v recorded.
func (p *browserProfiles) verify(ctx context.Context, v browser.Version, dk alloc.DataKey) (int64, error) {
	r, size, err := p.store.Get(ctx, v.ObjectKey)
	if err != nil {
		return 0, err
	}

	defer func() { _ = r.Close() }()

	opened, err := p.ring(ctx).OpenStream(ctx, dataKeyPlace(dk), dk.Wrapped, versionPlace(dk, v), r)
	if err != nil {
		return 0, err
	}

	h := sha256.New()

	n, err := io.Copy(h, io.LimitReader(opened, v.PlainSize+1))
	if err != nil {
		return 0, err
	}

	if n != v.PlainSize || hex.EncodeToString(h.Sum(nil)) != v.PlainDigest {
		return 0, errors.New("the object opens to another pack than the one saved")
	}

	return size, nil
}

// Push opens the READY version v and writes it to the node that runs session s, and
// answers the pack once the node verified and kept it.
func (p *browserProfiles) Push(ctx context.Context, node string, s browser.Session, v browser.Version) (
	nodeapi.BrowserProfile, error,
) {
	want := nodeapi.BrowserProfile{Size: v.PlainSize, Digest: v.PlainDigest}
	if !nodeapi.ValidProfile(want) || v.State == browser.VersionSaving || v.State == browser.VersionFailed {
		return nodeapi.BrowserProfile{}, fmt.Errorf("version %s is %s, with no profile to restore", v.ID, v.State)
	}

	dk, err := p.versionKey(ctx, v)
	if err != nil {
		return nodeapi.BrowserProfile{}, err
	}

	r, _, err := p.store.Get(ctx, v.ObjectKey)
	if err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("read version %s: %w", v.ID, err)
	}

	defer func() { _ = r.Close() }()

	opened, err := p.ring(ctx).OpenStream(ctx, dataKeyPlace(dk), dk.Wrapped, versionPlace(dk, v), r)
	if err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("open version %s: %w", v.ID, err)
	}

	stream, err := p.streams.OpenNodeStream(ctx, node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamBrowserProfile, Compute: s.ComputeID, Session: s.ID,
		Profile: &nodeapi.ProfileTransfer{Direction: nodeapi.ProfileLoad, Size: want.Size, Digest: want.Digest},
	})
	if err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("open session %s's profile on %s: %w", s.ID, node, err)
	}

	defer func() { _ = stream.Close() }()

	// WHOLE OR NOT AT ALL: the node holds what it is sent to its size and SHA-256, so a
	// version that stops authenticating part-way is never one it keeps.
	n, err := io.Copy(stream, io.LimitReader(opened, want.Size+1))
	if err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("write version %s to %s: %w", v.ID, node, err)
	}

	if n != want.Size {
		return nodeapi.BrowserProfile{}, fmt.Errorf("version %s opened to %d bytes, not %d", v.ID, n, want.Size)
	}

	closer, ok := stream.(interface{ CloseWrite() error })
	if !ok {
		return nodeapi.BrowserProfile{}, errors.New("a profile stream cannot say it has sent everything")
	}

	if err := closer.CloseWrite(); err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("end version %s's write to %s: %w", v.ID, node, err)
	}

	line, err := bufio.NewReader(io.LimitReader(stream, 64)).ReadString('\n')
	if err != nil {
		return nodeapi.BrowserProfile{}, fmt.Errorf("hear %s keep version %s: %w", node, v.ID, err)
	}

	if verdict := strings.TrimSuffix(line, "\n"); verdict != nodeapi.ProfileLoaded {
		// A CLOSED CODE OF BILLET'S OWN, never the guest's: quoted as that.
		return nodeapi.BrowserProfile{}, fmt.Errorf("%s did not keep version %s: %q", node, v.ID, verdict)
	}

	return want, nil
}

// Remove proves a version's object gone.
func (p *browserProfiles) Remove(ctx context.Context, objectKey string) error {
	return p.store.Delete(ctx, objectKey)
}
