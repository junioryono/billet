package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node/reapi"
	storecontract "github.com/junioryono/billet/internal/store"
)

// A content-addressed cache volume serves the Go build cache and the Bazel and
// Buck2 remote caches: a site-store clone the node mounts on the host, holding
// objects named by their SHA-256 (`cas/`) and action results named by the
// action's digest (`ac/`). The guest never mounts it; it reads and writes over
// the cache listener, so every byte in it was written by the node.
const (
	casPathPrefix  = "/v1/cas/"
	casRequestLife = 10 * time.Minute
	// casResultLimit bounds one action result, which is a small record (a Go
	// output reference, a Bazel ActionResult).
	casResultLimit = 1 << 20
	// casFullFraction is how full a volume may get before writes stop being
	// cached: a job whose cache is full still builds, and publishes nothing new.
	casFullFraction = 0.9
	// casConcurrency bounds one session's concurrent cache transfers, which a
	// build issues many of at once.
	casConcurrency = 16
	// casPolicyAge is how long a kill switch's answer stands for a session's
	// transfers, which are too many to ask the control plane about each.
	casPolicyAge = 30 * time.Second
	// casReleaseWait bounds how long the cache loop waits for a closed
	// session's transfers to end before it tries again on a later pass.
	casReleaseWait = 5 * time.Second
	// casAttachBackoff is how long a kind whose attach failed is refused without
	// trying again. A build asks for objects by the thousand, and an attach takes
	// the site's one cache index lock: retried per request, a single failure
	// became a stream of lock attempts that starved every other session's cache
	// work, the Docker image store a guest's runner waits on among it (#320).
	casAttachBackoff = 5 * time.Minute
)

// casFillDefault is the fill at which a new CacheService stops caching: always
// casFullFraction. A variable only so this package's tests run whatever the fill
// of the disk under them (main_test.go), and that file checks it is still the
// constant before it changes it.
var casFillDefault = casFullFraction

// errCASObjectLarge is an object past the bound it was stored under.
var errCASObjectLarge = errors.New("the object is larger than it may be")

// errCASBackoff is a transfer refused because its kind's attach failed within
// casAttachBackoff; the failure itself was logged when it happened.
var errCASBackoff = errors.New("the cache could not be attached recently, so it is not tried again yet")

// errCASNotMounted is a transfer refused because the session's volume of its kind
// is recorded and was never mounted, or was taken away. The failure that left it
// so was logged when it happened; a build asks by the thousand, and logging each
// refusal wrote 39,191 lines for one session in half an hour on 2026-10-03.
var errCASNotMounted = errors.New("the cache volume is not mounted")

// casKinds are the caches served from a content-addressed volume.
var casKinds = map[config.CacheKind]bool{config.CacheGo: true, config.CacheBazel: true}

// hostVolume is a clone the node mounts to serve one guest's content-addressed
// cache. Durable with the session, so a restart can finish what it began.
type hostVolume struct {
	Kind    config.CacheKind     `json:"kind"`
	Volume  storecontract.Volume `json:"volume"`
	Mounted bool                 `json:"mounted,omitempty"`
	// lost says this process could not mount again a volume a previous one
	// recorded as mounted (RestoreMounts), so its path is not the volume and
	// nothing is served from it. Never recorded: the next process tries again.
	lost bool
	// Dirty says something was written, so there is something to publish.
	Dirty   bool            `json:"dirty,omitempty"`
	Intent  *publishIntent  `json:"intent,omitempty"`
	Journal *publishJournal `json:"journal,omitempty"`
	// Merge is the clone of the newest generation a merge publication is
	// filling, recorded before it is mounted so a crash cannot lose it.
	Merge *storecontract.Volume `json:"merge,omitempty"`
	// Supersedes is the full generation this job found and started empty in
	// place of. Its volume replaces that generation and no other: anything
	// published since, another fresh start's included, is merged into.
	Supersedes string `json:"supersedes,omitempty"`
	// Objects says this volume is a directory on the node's own disk over a store
	// that keeps entries as objects (casblobs.go). Volume then names only the key.
	Objects bool `json:"objects,omitempty"`
	// index and reads are what the store held and what this session read of it.
	index blobIndex
	reads blobUses
	// written bounds what one job adds to a store with no volume to fill, and allowance
	// is held while a stored object is installed and counted. Nothing is waited for
	// under it, so it comes after every other lock here.
	written   atomic.Int64
	allowance sync.Mutex

	// io is held for reading by every transfer and for writing by whatever
	// unmounts the volume, so no transfer runs on a volume being taken away.
	// THE ORDER IS session.mu, THEN io: a transfer holding io never waits for
	// session.mu, which is why a write is marked Dirty when it is admitted.
	io sync.RWMutex
	// allowedAt is when the kill switch last allowed this cache, under
	// session.mu; a transfer asks again once it is older than casPolicyAge.
	allowedAt time.Time
	// used and hit say a transfer was admitted and an object was found, for
	// what the session reports the cache did; atomics, for the lock order.
	used atomic.Bool
	hit  atomic.Bool
}

func (s *CacheService) casMountPath(session *cacheSession, kind config.CacheKind) string {
	return filepath.Join(s.rootState, "cas-volumes", session.pathID, string(kind))
}

// sessionPathID is a name for a session's mount points that reveals nothing of
// its bearer.
func sessionPathID(token string) string {
	sum := sha256.Sum256([]byte("billet cache session path\x00" + token))

	return hex.EncodeToString(sum[:16])
}

// casVolume is the session's mounted volume of one kind, attaching it on first
// use. Called with session.mu held.
func (s *CacheService) casVolume(
	ctx context.Context, session *cacheSession, kind config.CacheKind,
) (*hostVolume, error) {
	if hv := session.hosts[kind]; hv != nil {
		if !hv.Mounted || hv.lost {
			return nil, errCASNotMounted
		}

		return hv, nil
	}
	setting := sessionSetting(session, kind)
	if !setting.Enabled {
		return nil, errCacheOff
	}
	answer, answered := s.sessionServingPolicyAt(ctx, session, kind)
	if err := casPolicyErr(answer); err != nil {
		return nil, err
	}

	if retryAt, failed := session.casRetryAt[kind]; failed && s.now().Before(retryAt) {
		return nil, errCASBackoff
	}

	backOff := func() {
		if session.casRetryAt == nil {
			session.casRetryAt = make(map[config.CacheKind]time.Time)
		}

		session.casRetryAt[kind] = s.now().Add(casAttachBackoff)
	}

	ceiling := volumeCeiling(setting)
	key := s.cacheKeyFor(session, kind, "", "")
	if s.blobStore() != nil {
		hv, err := s.attachBlobVolume(session, kind, key, answered)
		if err != nil {
			backOff()
		}

		return hv, err
	}
	volume, cold, err := s.acquireVolume(ctx, session, cacheWorkLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			return s.cloneOrCreate(acquireCtx, session.instance, key, ceiling, ceiling)
		})
	// Nothing was asked, so there is nothing to back off from when the store comes back.
	if errors.Is(err, errStoreOpen) {
		return nil, err
	}
	if err != nil {
		backOff()

		return nil, err
	}

	// DURABLE BEFORE IT IS MOUNTED, so a crash between the two leaves a record
	// restart cleanup can find.
	hv := &hostVolume{Kind: kind, Volume: volume, allowedAt: allowedAt(s.now(), answered)}
	session.hosts[kind] = hv
	if err := s.persistSession(session); err != nil {
		delete(session.hosts, kind)
		backOff()

		return nil, errors.Join(err, s.store.Discard(ctx, volume))
	}

	mount := s.actionIO.MountWritable
	if cold {
		mount = s.actionIO.MountNew
	}
	if err := mount(ctx, volume.Device, s.casMountPath(session, kind)); err != nil {
		mountErr := fmt.Errorf("mount the %s cache: %w", kind, err)
		if cold {
			return nil, mountErr
		}

		// A DAMAGED GENERATION STARTS OVER, as a full one does, and only on the
		// store's proof about the generation itself: a mount that failed for any
		// other reason, the job's copy of a sound generation among them, or a
		// check that could not tell, leaves the generation to the next job.
		// Before this, one damaged Go generation refused every job's clone and
		// every merge into it from 2026-10-05 to 2026-10-13, and nothing
		// replaced it.
		damaged, checkErr := s.generationDamaged(ctx, key, volume.Generation)
		if !damaged {
			return nil, errors.Join(mountErr, checkErr)
		}
		s.log.Warn("a published cache generation is damaged; this job starts it over in its place",
			"instance", session.instance, "kind", kind, "generation", volume.Generation, "error", err)
		if err := s.startFresh(ctx, session, hv, key, ceiling); err != nil {
			return nil, err
		}

		return hv, nil
	}
	hv.Mounted = true
	if err := s.persistSession(session); err != nil {
		return nil, err
	}

	// A FULL CACHE STARTS OVER. Merge publication only ever adds, so a
	// generation past its fill line would refuse every write and every merge
	// from then on; a job that finds one starts empty, and publishes an empty
	// start with what it wrote in place of the full generation.
	if full, err := s.casFull(s.casMountPath(session, kind)); err == nil && full && !cold {
		if err := s.startFresh(ctx, session, hv, key, ceiling); err != nil {
			return nil, err
		}
	}

	return hv, nil
}

// generationDamaged asks the site's store whether a published generation's own
// filesystem is damaged: true is proof, and false with an error could-not-tell,
// which is all a store that cannot check answers.
func (s *CacheService) generationDamaged(ctx context.Context, key, generation string) (bool, error) {
	checker, ok := s.store.(storecontract.GenerationChecker)
	if !ok {
		return false, errors.New("the site's store cannot check a generation's filesystem")
	}

	return checker.GenerationDamaged(ctx, key, generation)
}

// startFresh replaces a mounted clone of a full generation with a new empty
// volume, recorded before each step so a crash leaves nothing unaccounted for.
func (s *CacheService) startFresh(
	ctx context.Context, session *cacheSession, hv *hostVolume, key string, ceiling int64,
) error {
	path := s.casMountPath(session, hv.Kind)
	if err := s.actionIO.Unmount(ctx, path); err != nil {
		return fmt.Errorf("unmount the full %s cache: %w", hv.Kind, err)
	}
	hv.Mounted = false
	if err := s.persistSession(session); err != nil {
		return err
	}
	if err := s.store.Discard(ctx, hv.Volume); err != nil {
		return fmt.Errorf("discard the full %s cache: %w", hv.Kind, err)
	}
	fresh, _, err := s.acquireVolume(ctx, session, cacheWorkLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			created, err := s.handOver(session.instance, "a fresh volume", func() (storecontract.Volume, error) {
				return s.store.Create(acquireCtx, key, ceiling)
			})

			return created, false, err
		})
	if err != nil {
		return err
	}
	hv.Supersedes, hv.Volume = hv.Volume.Generation, fresh
	if err := s.persistSession(session); err != nil {
		return errors.Join(err, s.store.Discard(ctx, fresh))
	}
	if err := s.actionIO.MountNew(ctx, fresh.Device, path); err != nil {
		return fmt.Errorf("mount the fresh %s cache: %w", hv.Kind, err)
	}
	hv.Mounted = true

	return s.persistSession(session)
}

var errCacheOff = errors.New("this cache is off for this job")

// errWriterHeld is a publication that found its key's writer held by another,
// before it changed anything, and so may try again.
var errWriterHeld = errors.New("another publication of this cache holds its writer")

// errCachePolicyUnknown is a kill switch that could not be read: the cache is
// not used, and what it did is unavailable, not disabled.
var errCachePolicyUnknown = errors.New("the cache kill switch could not be read")

// casPolicyErr is the error a content-addressed cache answers for a kill
// switch's answer, nil when it allows the cache.
func casPolicyErr(answer policyAnswer) error {
	switch answer {
	case policyAllowed:
		return nil
	case policyRefused:
		return errCacheOff
	default:
		return errCachePolicyUnknown
	}
}

// serveCAS answers one content-addressed cache request:
// `GET|HEAD|PUT /v1/cas/{kind}/{ac|cas}/{sha256}`.
//
// A cas object is refused unless its bytes hash to its name, so nothing a
// guest sends can sit under a digest it does not have. An ac record is the
// guest's claim about an action, trusted exactly as far as the job is: it lands
// in the job's own clone and is published only where the job's writes are.
func (s *CacheService) serveCAS(
	ctx context.Context, w http.ResponseWriter, r *http.Request, session *cacheSession,
) {
	kind, table, digest, ok := parseCASPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)

		return
	}
	ctx, cancel, err := extendTransfer(ctx, w)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}
	defer cancel()

	handle, err := s.openCASHandle(ctx, session, kind, r.Method == http.MethodPut)
	switch {
	case errors.Is(err, reapi.ErrBusy):
		http.Error(w, err.Error(), http.StatusTooManyRequests)

		return
	case errors.Is(err, reapi.ErrEnded):
		http.Error(w, err.Error(), http.StatusGone)

		return
	case errors.Is(err, reapi.ErrOff):
		http.Error(w, err.Error(), http.StatusForbidden)

		return
	case err != nil:
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	defer handle.Close()

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		file, err := handle.Open(reapi.Table(table), digest)
		if err != nil {
			http.NotFound(w, r)

			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, file)
	case http.MethodPut:
		if err := handle.Put(ctx, reapi.Table(table), digest, r.Body); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, reapi.ErrFull) {
				status = http.StatusInsufficientStorage
			}
			http.Error(w, err.Error(), status)

			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// extendTransfer lets one cache transfer outlive the listener's read timeout,
// which is sized for the small requests the rest of the API makes. A writer
// that cannot move its deadlines (a test's recorder) keeps them, bounded by the
// context all the same; any other refusal is a connection already gone.
func extendTransfer(ctx context.Context, w http.ResponseWriter) (context.Context, context.CancelFunc, error) {
	return extendTransferFor(ctx, w, casRequestLife)
}

// extendTransferFor is extendTransfer for a transfer that may last life.
func extendTransferFor(
	ctx context.Context, w http.ResponseWriter, life time.Duration,
) (context.Context, context.CancelFunc, error) {
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(life)
	for _, extend := range []func(time.Time) error{controller.SetReadDeadline, controller.SetWriteDeadline} {
		if err := extend(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil, nil, fmt.Errorf("extend the transfer's deadline: %w", err)
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)

	return ctx, cancel, nil
}

// casHandle is one admitted transfer's hold on a session's mounted volume: a
// slot of the session's transfer bound, and the volume's io lock for reading,
// so the volume is not unmounted under it. It is what both the HTTP routes and
// the Remote Execution API read and write through.
type casHandle struct {
	s       *CacheService
	session *cacheSession
	hv      *hostVolume
	root    string
	limit   int64
	release func()
	// ctx is the transfer's: reapi.Volume's Open takes none, and on a store of
	// objects an Open can be a request.
	ctx context.Context //nolint:containedctx // A handle lives for one call.
}

var _ reapi.Volume = (*casHandle)(nil)

// openCASHandle admits a transfer and attaches the session's volume of kind on
// first use. The refusals are reapi's, so each protocol can say them its way.
//
// A WRITE IS RECORDED BEFORE IT IS ADMITTED, durably and under the session's
// lock, so a restart between the write and the job's completion still knows
// the volume holds something to publish; a transfer never takes that lock once
// it holds the volume.
func (s *CacheService) openCASHandle(
	ctx context.Context, session *cacheSession, kind config.CacheKind, write bool,
) (*casHandle, error) {
	select {
	case session.casAdmit <- struct{}{}:
	default:
		return nil, reapi.ErrBusy
	}
	admitted := func() { <-session.casAdmit }

	if err := lockCacheSession(ctx, session); err != nil {
		admitted()

		return nil, err
	}
	if session.closed {
		session.mu.Unlock()
		admitted()

		return nil, reapi.ErrEnded
	}
	enabled := sessionSetting(session, kind).Enabled
	// A STORE THAT HAS STOPPED ANSWERING IS NOT READ EITHER, whether or not this
	// session has its volume yet: a read of a volume whose OSDs are gone waits in the
	// kernel, so nothing here could end it, and the guest's helper reads this as a miss.
	// On probation one still to get its volume goes on, to casVolume's own admission,
	// as one that has it would decide nothing by reading it.
	refused := s.breaker.isOpen()
	if session.hosts[kind] != nil {
		refused = !s.breaker.allow()
	}
	if enabled && refused {
		noteBuildCache(session, kind, alloc.BuildCacheBypassed)
		session.mu.Unlock()
		admitted()

		return nil, errStoreOpen
	}
	hv, err := s.casVolume(ctx, session, kind)
	if err == nil && s.now().Sub(hv.allowedAt) >= casPolicyAge {
		// THE KILL SWITCH IS ASKED AGAIN WHILE THE VOLUME IS IN USE, not only
		// when it is attached, so disabling a cache stops a running job's use of
		// it within casPolicyAge.
		answer, answered := s.sessionServingPolicyAt(ctx, session, kind)
		if err = casPolicyErr(answer); err == nil {
			hv.allowedAt = allowedAt(s.now(), answered)
		}
	}
	if err == nil && write && !hv.Dirty {
		hv.Dirty = true
		if persistErr := s.persistSession(session); persistErr != nil {
			hv.Dirty = false
			err = persistErr
		}
	}
	switch {
	case errors.Is(err, errCacheOff) && enabled:
		noteBuildCache(session, kind, alloc.BuildCacheDisabled)
	case errors.Is(err, errStoreOpen):
		noteBuildCache(session, kind, alloc.BuildCacheBypassed)
	case err != nil && !errors.Is(err, errCacheOff):
		noteBuildCache(session, kind, alloc.BuildCacheUnavailable)
	}
	session.mu.Unlock()
	// AN UNREADABLE SWITCH IS REFUSED AS AN OFF ONE IS, so the guest's helper
	// stops asking rather than paying the switch's wait on every miss; only what
	// is recorded differs.
	if errors.Is(err, errCacheOff) || errors.Is(err, errCachePolicyUnknown) {
		admitted()

		return nil, reapi.ErrOff
	}
	if err != nil {
		admitted()
		if !errors.Is(err, errCASBackoff) && !errors.Is(err, errCASNotMounted) {
			s.log.Warn("a content-addressed cache is unavailable; the build continues uncached",
				"instance", session.instance, "kind", kind, "error", err)
		}

		return nil, err
	}

	hv.io.RLock()
	if !hv.Mounted || hv.lost {
		hv.io.RUnlock()
		admitted()

		return nil, reapi.ErrEnded
	}
	hv.used.Store(true)

	return &casHandle{
		s: s, session: session, hv: hv, root: s.casMountPath(session, kind),
		limit: volumeCeiling(sessionSetting(session, kind)), ctx: ctx,
		release: func() {
			hv.io.RUnlock()
			admitted()
		},
	}, nil
}

func (h *casHandle) path(table reapi.Table, digest string) (string, error) {
	if (table != reapi.TableAC && table != reapi.TableCAS) || !validDigest(digest) {
		return "", fs.ErrNotExist
	}

	return filepath.Join(h.root, string(table), digest[:2], digest), nil
}

// Open returns a stored object, opened without following a link and only if it
// is a regular file, though nothing but the node writes the volume.
func (h *casHandle) Open(table reapi.Table, digest string) (*os.File, error) {
	path, err := h.path(table, digest)
	if err != nil {
		return nil, err
	}
	// THE OPEN AND ITS FIRST BYTE ARE WHAT THE BREAKER HEARS OF A READ, which it counts
	// as a timeout from casReadLimit on if the kernel is still waiting on the store.
	// What is not there is the store answering.
	done := h.s.breaker.watch(storeCall{op: "a content-addressed read", who: h.session.instance}, casReadLimit)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if h.hv.Objects {
			done(nil)

			return h.openBlob(table, digest)
		}
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) {
			err = nil
		}
		done(err)

		return nil, fs.ErrNotExist
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		done(err)
		_ = file.Close()

		return nil, fs.ErrNotExist
	}
	var first [1]byte
	if _, err := file.ReadAt(first[:], 0); err != nil && !errors.Is(err, io.EOF) {
		done(err)
		_ = file.Close()

		return nil, fs.ErrNotExist
	}
	done(nil)
	h.hv.hit.Store(true)

	return file, nil
}

// Put stores an object and marks the volume written.
func (h *casHandle) Put(ctx context.Context, table reapi.Table, digest string, body io.Reader) error {
	path, err := h.path(table, digest)
	if err != nil {
		return reapi.ErrMismatch
	}
	limit := int64(casResultLimit)
	if table == reapi.TableCAS {
		limit = h.limit
	}
	if !h.hv.Objects {
		return h.s.storeCASObject(ctx, body, path, string(table), digest, limit, h.root)
	}

	return h.putWithinAllowance(ctx, table, digest, path, limit, body)
}

// putWithinAllowance stores what a job wrote on a store of objects, whose directory is
// on the node's own disk with nothing else to bound it, so the tier's size is the whole
// of what the job may add. An object is read to one side, bounded by what is left when it
// starts, then installed and counted together, so writes side by side cannot install past
// the size, and a writer of one digest cannot take out what another was told it stored.
func (h *casHandle) putWithinAllowance(
	ctx context.Context, table reapi.Table, digest, path string, limit int64, body io.Reader,
) error {
	left := h.limit - h.hv.written.Load() + regularSize(path)
	if left <= 0 {
		return reapi.ErrFull
	}
	token, err := randomCacheToken()
	if err != nil {
		return err
	}
	// A DOTTED NAME IS NOTHING A READ, A LISTING OR AN UPLOAD WILL TAKE FOR AN ENTRY.
	held := filepath.Join(filepath.Dir(path), ".held-"+token)
	defer os.Remove(held)
	err = h.s.storeCASObject(ctx, body, held, string(table), digest, min(limit, left), h.root)
	if errors.Is(err, errCASObjectLarge) && left < limit {
		return reapi.ErrFull
	}
	if err != nil {
		return err
	}
	size := regularSize(held)

	h.hv.allowance.Lock()
	defer h.hv.allowance.Unlock()
	replacing := regularSize(path)
	if h.hv.written.Load()+size-replacing > h.limit {
		return reapi.ErrFull
	}
	if err := os.Rename(held, path); err != nil {
		return fmt.Errorf("install the stored object: %w", err)
	}
	h.hv.written.Add(size - replacing)

	return nil
}

// regularSize is how large a file is, or nothing if it is not there to count.
func regularSize(path string) int64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}

	return info.Size()
}

// Size is how large a stored object is, which on a store of objects is known without
// the request an Open can be. Reading it counts as a use, as an Open does: a build that
// asks and finds it there goes on to depend on it.
func (h *casHandle) Size(table reapi.Table, digest string) (int64, error) {
	path, err := h.path(table, digest)
	if err != nil {
		return 0, err
	}
	if h.hv.Objects {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return h.blobSize(table, digest)
		}
		h.hv.hit.Store(true)

		return info.Size(), nil
	}
	file, err := h.Open(table, digest)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("read a stored object's size: %w", err)
	}

	return info.Size(), nil
}

func (h *casHandle) Close() { h.release() }

func parseCASPath(path string) (config.CacheKind, string, string, bool) {
	rest, ok := strings.CutPrefix(path, casPathPrefix)
	if !ok {
		return "", "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !casKinds[config.CacheKind(parts[0])] ||
		(parts[1] != "ac" && parts[1] != "cas") || !validDigest(parts[2]) {
		return "", "", "", false
	}

	return config.CacheKind(parts[0]), parts[1], parts[2], true
}

func validDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)

	return err == nil && strings.ToLower(value) == value
}

// storeCASObject writes one object through a temporary file and a rename, so a
// reader sees a whole object or none, and refuses content that does not hash
// to its name.
func (s *CacheService) storeCASObject(
	ctx context.Context, body io.Reader, path, table, digest string, limit int64, root string,
) error {
	if full, err := s.casFull(root); err != nil || full {
		return reapi.ErrFull
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("prepare the cache directory: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".put-")
	if err != nil {
		return fmt.Errorf("stage the object: %w", err)
	}
	defer os.Remove(temporary.Name())

	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(temporary, hash),
		io.LimitReader(stopWith(ctx, body), limit+1))
	closeErr := temporary.Close()
	switch {
	case copyErr != nil:
		return fmt.Errorf("read the object: %w", copyErr)
	case closeErr != nil:
		return fmt.Errorf("stage the object: %w", closeErr)
	case written > limit:
		return fmt.Errorf("%w: %d bytes", errCASObjectLarge, limit)
	case table == "cas" && hex.EncodeToString(hash.Sum(nil)) != digest:
		return reapi.ErrMismatch
	}

	return os.Rename(temporary.Name(), path)
}

// casFull reports whether a volume has passed the fraction it may fill.
func (s *CacheService) casFull(root string) (bool, error) { return filledAbove(root, s.casFill) }

// filledAbove reports whether root's filesystem is more than fraction full.
func filledAbove(root string, fraction float64) (bool, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(root, &stat); err != nil {
		return false, err
	}
	total := float64(stat.Blocks)
	if total == 0 {
		return false, nil
	}

	return (total-float64(stat.Bavail))/total > fraction, nil
}

// readerFunc is a Read method.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// stopWith is r, stopping a copy when ctx ends.
func stopWith(ctx context.Context, r io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		return r.Read(p)
	})
}

// releaseCASVolume unmounts a closed session's volume and publishes it when
// the job's completion authorised it, merging into the newest generation so a
// concurrent job's additions survive. Called with session.mu held, from
// cleanupSession; done means the volume needs nothing more.
func (s *CacheService) releaseCASVolume(
	ctx context.Context, session *cacheSession, hv *hostVolume,
) (bool, error) {
	if hv.Objects {
		return s.releaseBlobVolume(ctx, session, hv)
	}
	// A TRANSFER STILL RUNNING HOLDS io, and the cache loop serves every
	// session, so it waits a little and comes back rather than wait out a
	// transfer's whole deadline.
	if !lockWithin(ctx, &hv.io, casReleaseWait) {
		return false, errors.New("a transfer is still using the volume")
	}
	defer hv.io.Unlock()

	// UNMOUNTED WHATEVER THE RECORD SAYS. Mounted false is what the node believes,
	// not what the kernel holds: a mount whose command was killed can have finished
	// mounting, and the discard after it then cannot unmap a device still mounted
	// here, so it retried every half minute for hours (2026-11-06). Unmount asks the
	// kernel, and leaves alone what is not mounted.
	//
	// A PUBLICATION ASKS FIRST WHETHER ITS WRITES LANDED, since the unmount writes
	// back without asking, and lost writes abandon it in its journal BEFORE the
	// unmount, because the kernel says it once (writeslost.go): an unmount that then
	// failed would leave the next pass told the volume is fine. Nothing is mounted to
	// ask once an earlier pass unmounted it, and that pass asked.
	if hv.Intent != nil && hv.Dirty && (hv.Journal == nil || hv.Journal.Phase == "") {
		err := s.actionIO.SyncWrites(ctx, s.casMountPath(session, hv.Kind))
		switch {
		case writesLost(err):
			if hv.Journal == nil {
				hv.Journal = &publishJournal{}
			}
			hv.Journal.Phase, hv.Journal.Reason = phaseAbandoned, err.Error()
			s.log.Warn("writes to a content-addressed cache are not proved to have reached its volume; "+
				"it is discarded, never published", "instance", session.instance, "kind", hv.Kind, "error", err)
			if err := s.persistSession(session); err != nil {
				return false, err
			}
		case err != nil:
			return false, fmt.Errorf("write the %s cache back: %w", hv.Kind, err)
		}
	}
	if err := s.actionIO.Unmount(ctx, s.casMountPath(session, hv.Kind)); err != nil {
		return false, fmt.Errorf("unmount the %s cache: %w", hv.Kind, err)
	}
	if hv.Mounted {
		hv.Mounted = false
		if err := s.persistSession(session); err != nil {
			return false, err
		}
	}

	if hv.Intent == nil || !hv.Dirty {
		return s.discardCASVolumes(ctx, session, hv, true)
	}

	journal := hv.Journal
	if journal == nil {
		journal = &publishJournal{}
		hv.Journal = journal
	}
	// ITS CANDIDATE GOES WITH IT, unless a publication of it is unsettled: after the
	// abandonment is recorded, and again by a pass that finds it recorded and the name
	// still there.
	giveBack := func() {
		if err := s.discardCandidate(ctx, hv.Volume.Key, &journal.CandidateName, journal.Unsettled,
			func() error { return s.persistSession(session) }); err != nil {
			s.log.Warn("could not give back the candidate of an abandoned cache publication; the store's "+
				"eviction takes it once this session has ended", "instance", session.instance, "kind", hv.Kind,
				"error", err)
		}
	}
	abandon := func(reason string) (bool, error) {
		journal.Phase, journal.Reason = phaseAbandoned, reason
		s.log.Info("a cache publication was abandoned; the writes are discarded",
			"instance", session.instance, "kind", hv.Kind, "reason", reason)
		if err := s.persistSession(session); err != nil {
			return false, err
		}

		giveBack()

		return s.discardCASVolumes(ctx, session, hv, true)
	}
	switch journal.Phase {
	case phasePublished:
		// A SNAPSHOT TOOK THE SESSION'S OWN CLONE, or a merge left it to discard.
		if journal.Consumed {
			return s.discardCASVolumes(ctx, session, hv, false)
		}

		return s.discardCASVolumes(ctx, session, hv, true)
	case phaseAbandoned:
		giveBack()

		return s.discardCASVolumes(ctx, session, hv, true)
	case "":
	default:
		return abandon("a crash interrupted the merge, so its state cannot be told")
	}

	deadline := hv.Intent.At.Add(publishWindow)
	if !s.now().Before(deadline) {
		return abandon("the publication did not complete within its window")
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if !s.sessionKindAllowed(ctx, session, hv.Kind) {
		return abandon("the cache is disabled for this repository")
	}
	// A STORE THAT HAS STOPPED ANSWERING IS ASKED AGAIN NEXT PASS, inside the window. On
	// probation it may be the only thing that could settle it.
	if !s.breaker.admit() {
		return false, nil
	}

	journal.Phase = phaseSnapshotting
	if err := s.persistSession(session); err != nil {
		return false, err
	}
	merged, consumed, err := s.mergeCASVolume(ctx, session, hv)
	// ANOTHER JOB'S PUBLICATION OF THE SAME KEY HOLDS ITS WRITER, which on a busy
	// tier is most jobs': a run's test, build and lint jobs end together. Nothing
	// was done yet, so the publication waits for a later pass inside its window
	// instead of being abandoned; abandoned, a third of one deployment's Go
	// publications were lost to the one before them (#689).
	if errors.Is(err, errWriterHeld) {
		journal.Phase = ""

		return false, s.persistSession(session)
	}
	// NOR IS A DEVICE THAT COULD NOT BE PROVED A REASON TO LOSE WHAT THE VOLUME
	// HOLDS: nothing was done to it, and the store's next answer may be better.
	if errors.Is(err, storecontract.ErrDeviceUnknown) {
		journal.Phase = ""
		s.log.Warn("could not yet publish a content-addressed cache a job wrote; will retry",
			"instance", session.instance, "kind", hv.Kind, "error", err)

		return false, s.persistSession(session)
	}
	if err != nil {
		return abandon("the merge failed: " + err.Error())
	}
	journal.Phase, journal.Consumed = phasePublished, consumed
	s.log.Info("published a content-addressed cache a job wrote", "instance", session.instance,
		"kind", hv.Kind, "generation", merged)
	if err := s.persistSession(session); err != nil {
		return false, err
	}
	if consumed {
		return true, nil
	}

	return s.discardCASVolumes(ctx, session, hv, true)
}

// discardCASVolumes lets go of everything a host volume holds: the merge's
// mount points, the merge clone, and the session's own clone unless a snapshot
// took it (own false). Done only when every step succeeded, so a failed one
// keeps the record for the next pass.
func (s *CacheService) discardCASVolumes(
	ctx context.Context, session *cacheSession, hv *hostVolume, own bool,
) (bool, error) {
	base := s.casMountPath(session, hv.Kind)
	err := errors.Join(s.actionIO.Unmount(ctx, base+".source"), s.actionIO.Unmount(ctx, base+".merge"))
	if err == nil && hv.Merge != nil {
		err = s.store.Discard(ctx, *hv.Merge)
	}
	if err == nil && own {
		err = s.store.Discard(ctx, hv.Volume)
	}

	return err == nil, err
}

// lockWithin takes l for writing, giving up after wait or when ctx ends.
func lockWithin(ctx context.Context, l *sync.RWMutex, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if l.TryLock() {
			return true
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// mergeCASVolume publishes a session's objects into the newest generation of
// its key, under the key's writer.
//
// WHEN NOTHING HAS BEEN PUBLISHED SINCE THE SESSION CLONED, the session's own
// volume is the newest state and is snapshotted as it is. Otherwise the newest
// generation is cloned, the session's objects it lacks are copied in (an
// object's name is its content, so one already there is the same object; an
// action result already there is kept, because either is a valid answer), and
// that clone is published. Disjoint writes of concurrent jobs therefore both
// survive, which a whole-volume last-write-wins would lose.
//
// consumed says the session's own clone became the published generation, so
// there is nothing of it left to discard. Every failure leaves what it made to
// the caller's discard: the merge clone is recorded before it is mounted.
func (s *CacheService) mergeCASVolume(
	ctx context.Context, session *cacheSession, hv *hostVolume,
) (string, bool, error) {
	key := hv.Volume.Key
	lease, fence, err := s.store.AcquireWriter(ctx, key, session.instance+"/"+string(hv.Kind),
		cacheWriterTTL)
	s.countedPublication(session.instance, "a cache writer", err)
	if held, ok := errors.AsType[*storecontract.WriterHeldError](err); ok {
		return "", false, fmt.Errorf("acquire writer: %w: %w", errWriterHeld, held)
	}
	if err != nil {
		return "", false, fmt.Errorf("acquire writer: %w", err)
	}
	release := func(err error) error { return errors.Join(err, s.releaseWriter(ctx, lease, fence)) }
	// THE KILL SWITCH IS ASKED AGAIN IMMEDIATELY BEFORE THE POINTER MOVES, after
	// the writer's wait and the copy, which can both be long.
	publish := func(current string, candidate storecontract.Candidate) error {
		if !s.sessionKindAllowed(ctx, session, hv.Kind) {
			return release(errors.New("the cache was disabled before its publication"))
		}
		// UNSETTLED BEFORE THE CALL, so a crash in it leaves a candidate no abandonment
		// gives back, and settled by an answer that says it did not land.
		was, err := unsettle(&hv.Journal.Unsettled, func() error { return s.persistSession(session) })
		if err != nil {
			return release(err)
		}
		err = s.store.PublishCAS(ctx, key, current, candidate, lease, fence)
		settle(&hv.Journal.Unsettled, was, err)
		s.countedPublish(session.instance, err)
		if err != nil {
			return release(fmt.Errorf("publish: %w", err))
		}

		return nil
	}

	// snapshot is one step of the publication, counted as every other is.
	snapshot := func(volume storecontract.Volume) (storecontract.Candidate, error) {
		candidate, err := s.snapshotNamed(ctx, volume, &hv.Journal.CandidateName, &hv.Journal.Unsettled,
			func() error { return s.persistSession(session) })
		s.countedPublication(session.instance, "a cache snapshot", err)

		return candidate, err
	}

	current, currentErr := s.store.Current(ctx, key)
	s.countedPublication(session.instance, "a cache lookup", currentErr)
	if currentErr != nil && !errors.Is(currentErr, storecontract.ErrMiss) {
		return "", false, release(currentErr)
	}
	if current == hv.Volume.Generation || (hv.Supersedes != "" && current == hv.Supersedes) {
		candidate, err := snapshot(hv.Volume)
		if err != nil {
			return "", false, release(fmt.Errorf("snapshot: %w", err))
		}
		if err := publish(current, candidate); err != nil {
			return "", false, err
		}

		return candidate.Generation, true, nil
	}

	// BEFORE THE CLONE, so a device that cannot be proved yet leaves nothing behind
	// for the retry to replace.
	device, err := s.provenDevice(ctx, hv.Volume)
	if err != nil {
		return "", false, release(err)
	}
	// A CLONE HANDED OVER IS THE STORE DOING WHAT A JOB NEEDS, as a job's own is.
	latest, err := s.handOver(session.instance, "a clone to merge into", func() (storecontract.Volume, error) {
		return s.store.Clone(ctx, key, current)
	})
	if err != nil {
		return "", false, release(fmt.Errorf("clone the newest generation: %w", err))
	}
	hv.Merge = &latest
	if err := s.persistSession(session); err != nil {
		return "", false, release(errors.Join(err, s.store.Discard(ctx, latest)))
	}
	source := s.casMountPath(session, hv.Kind) + ".source"
	target := s.casMountPath(session, hv.Kind) + ".merge"
	if err := s.actionIO.MountReadOnly(ctx, device, source); err != nil {
		return "", false, release(err)
	}
	if err := s.actionIO.MountWritable(ctx, latest.Device, target); err != nil {
		damaged, checkErr := s.generationDamaged(ctx, key, current)
		if !damaged {
			return "", false, release(errors.Join(err, checkErr))
		}

		// THE NEWEST GENERATION IS DAMAGED, so nothing can be merged into it:
		// the session's own volume is published in its place, as a fresh start's
		// is in place of a full one.
		s.log.Warn("the newest generation of a cache is damaged; this job's volume is published in its place",
			"instance", session.instance, "kind", hv.Kind, "generation", current, "error", err)
		if err := s.actionIO.Unmount(ctx, source); err != nil {
			return "", false, release(err)
		}
		if err := s.store.Discard(ctx, latest); err != nil {
			return "", false, release(err)
		}
		hv.Merge = nil
		if err := s.persistSession(session); err != nil {
			return "", false, release(err)
		}
		candidate, err := snapshot(hv.Volume)
		if err != nil {
			return "", false, release(fmt.Errorf("snapshot: %w", err))
		}
		if err := publish(current, candidate); err != nil {
			return "", false, err
		}

		return candidate.Generation, true, nil
	}
	if err := copyMissingObjects(ctx, source, target); err != nil {
		return "", false, release(err)
	}
	// WHAT THE COPY WROTE IS ASKED FOR BEFORE THE UNMOUNT, which writes back without
	// asking (writeslost.go); any answer but nil ends the publication, as every
	// failure of the merge does.
	if err := s.actionIO.SyncWrites(ctx, target); err != nil {
		return "", false, release(fmt.Errorf("write the merge back: %w", err))
	}
	if err := errors.Join(s.actionIO.Unmount(ctx, source), s.actionIO.Unmount(ctx, target)); err != nil {
		return "", false, release(err)
	}
	candidate, err := snapshot(latest)
	if err != nil {
		// %v: THE CLONE IS RECORDED AND MERGED INTO, so this ends the publication
		// whatever the reason, and is not asked again from the top.
		return "", false, release(fmt.Errorf("snapshot: %v", err)) //nolint:errorlint // see above
	}
	if err := publish(current, candidate); err != nil {
		return "", false, err
	}
	// THE MERGE CLONE BECAME THE GENERATION; the session's own clone is what is
	// left to discard.
	hv.Merge = nil

	return candidate.Generation, false, nil
}

// copyMissingObjects copies every object and action result in source that
// target lacks. Only regular files under the two tables are copied.
func copyMissingObjects(ctx context.Context, source, target string) error {
	for _, table := range []string{"ac", "cas"} {
		root := filepath.Join(source, table)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && path == root {
					return fs.SkipDir
				}

				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !entry.Type().IsRegular() || strings.HasPrefix(entry.Name(), ".") {
				return nil
			}
			relative, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			destination := filepath.Join(target, relative)
			if _, err := os.Lstat(destination); err == nil {
				return nil
			}

			return copyFile(path, destination)
		})
		if err != nil && !errors.Is(err, fs.SkipDir) {
			return fmt.Errorf("merge %s: %w", table, err)
		}
	}

	return nil
}

func copyFile(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	temporary, err := os.CreateTemp(filepath.Dir(to), ".merge-")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, copyErr := io.Copy(temporary, in)
	if err := errors.Join(copyErr, temporary.Close()); err != nil {
		return err
	}

	return os.Rename(temporary.Name(), to)
}

// remoteAPISession carries an authenticated session from the listener to the
// Remote Execution API's handlers, which gRPC runs on the request's context.
type remoteAPISession struct{}

func (s *CacheService) serveRemoteAPI(
	ctx context.Context, w http.ResponseWriter, r *http.Request, session *cacheSession,
) {
	ctx, cancel, err := extendTransfer(ctx, w)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}
	defer cancel()
	s.remoteAPI.ServeHTTP(w, r.WithContext(context.WithValue(ctx, remoteAPISession{}, session)))
}

// openRemoteAPIVolume is the Bazel volume of the call's session: the Remote
// Execution API serves the bazel cache only, whichever client speaks it.
func (s *CacheService) openRemoteAPIVolume(ctx context.Context, write bool) (reapi.Volume, error) {
	session, ok := ctx.Value(remoteAPISession{}).(*cacheSession)
	if !ok || session == nil {
		return nil, reapi.ErrEnded
	}
	handle, err := s.openCASHandle(ctx, session, config.CacheBazel, write)
	if err != nil {
		return nil, err
	}

	return handle, nil
}
