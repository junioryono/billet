package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/node/reapi"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

const (
	cacheRequestLimit  = 8 << 10
	cacheKeyLimit      = 512
	cacheHandlerLimit  = 12*time.Minute + 45*time.Second
	cacheCleanupMargin = 30 * time.Second
	cacheWorkLimit     = cacheHandlerLimit - cacheCleanupMargin
	// cacheDiscardLimit bounds a guest's discard, whose callers (the sticky-disk
	// action and docker-cache.sh) each wait 120 s for its answer, and
	// cacheDiscardDetachLimit its detach within that, which writes the volume back
	// first: 40 s is 5 GB at a gp3's baseline 125 MB/s.
	cacheDiscardLimit       = 100 * time.Second
	cacheDiscardDetachLimit = 40 * time.Second
	// cacheRenewWithin is how much life an active cache lease may have left before
	// the node renews it. The node renews leases seven hours ahead every five
	// minutes, so this renews each about once an hour and leaves six hours of
	// margin against eviction.
	cacheRenewWithin = 6 * time.Hour
	// dockerStoreAttachLimit bounds acquiring a guest's Docker image store: the
	// clone or the fresh volume. An image built before #320's fix fetched a
	// five-minute metadata token at boot and reads its registration after this
	// answer, so the acquisition stays well inside that token; newer images fetch
	// six hours.
	dockerStoreAttachLimit = 3 * time.Minute
	// dockerStoreRequestLimit bounds the steps toward the answer that take a
	// context, from the request's arrival: the session lock, the kill switch, the
	// acquisition and the attach. The session's writes and the report to the
	// control plane are outside it. The guest starts its runner only after this answer and waits a
	// little longer than this for it (docker-cache.sh), so a store that is slow
	// costs a cold job rather than a runner GitHub lists offline (#320). The
	// minute beyond the acquisition is EC2's attach, which waits for AWS to report
	// it attached; an attach that fails, this bound included, leaves its volume in
	// the session's custody rather than racing it with a detach.
	dockerStoreRequestLimit = 4 * time.Minute
	cacheWriterTTL          = 15 * time.Minute
	cacheVolumeLimit        = int64(100 << 30)
	dockerSettleWait        = 2 * time.Minute
	dockerStoreKey          = "docker-images/"
	publicationCAS          = "cas"
	publicationLWW          = "last-write-wins"

	// A last-write-wins writer waiting on a live holder polls on this schedule,
	// never past the holder's expiry. Measured before it existed: 100ms flat
	// against S3 was ~20 requests a second for a six-minute wait.
	cacheWriterWaitFloor = 500 * time.Millisecond
	cacheWriterWaitCap   = 30 * time.Second

	// cacheReportLimit bounds telling the control plane what the cache did, the
	// way actionsPolicyLimit bounds asking it about the kill switch: both run
	// inside a guest's cache request, and a plane that is slow must cost the job
	// a diagnostic rather than its cache.
	cacheReportLimit = 2 * time.Second
)

// CacheService lets one authenticated microVM replace its reserved drive slots.
type CacheService struct {
	endpoint  string
	namespace string
	rootState string
	stateDir  string
	// syncDir makes a session's installed record durable; a seam so a test can
	// fail the write after its rename, where the record has already changed.
	syncDir  func(string) error
	store    storecontract.Store
	attacher provider.VolumeAttacher
	log      *slog.Logger
	wait     func(ctx context.Context, d time.Duration) error
	now      func() time.Time

	mu         sync.Mutex
	byToken    map[string]*cacheSession
	byInstance map[string]string
	actions    *actionsProxy
	// npm is the npm registry cache, made with the first session that enables it.
	npm        *npmCache
	actionIO   actionsVolumeManager
	actionRule ActionsPolicy
	policy     CachePolicy
	// policyMemo is the kill switch's last "allowed" per cache and repository,
	// which a job's cache is served by while the control plane cannot be asked.
	policyMemo policyMemory
	authority  CacheAuthorityReader
	observer   CacheObserver
	// remoteAPI serves Bazel's and Buck2's gRPC remote caches.
	remoteAPI http.Handler
	// git serves github.com fetches from mirrors on the node.
	git *gitProxy
	// casFill is casFillDefault, a field so a test is not decided by the fill
	// of the disk it runs on.
	casFill float64
	// casCacheFill is the package's constant, a field for the same reason.
	casCacheFill float64
	// casPolicyEvery is how often an upload asks the kill switch, and closedSessionRetry
	// how often a pass tries again what it has not finished, fields so a test does not
	// wait on them.
	casPolicyEvery     time.Duration
	closedSessionRetry time.Duration
	// npmSettleWait is defaultNpmSettleWait, a field so a test can reach its
	// bound without waiting it out.
	npmSettleWait time.Duration
	// answerCloseWait is defaultAnswerCloseWait, a field for the same reason.
	answerCloseWait time.Duration
	// closed wakes whatever runs RetryClosed when a session is closed with its
	// volumes still to discard.
	closed chan struct{}
	// guestMonitoring serves the guest agent's routes and tells each guest to
	// start it; guestDecode bounds the batches the node decodes at once.
	guestMonitoring bool
	guestDecode     chan struct{}
	logDecode       chan struct{}
	// jobLogs keeps the step logs of a job whose tier asks, nil where this node keeps
	// none.
	jobLogs *JobLogStore
	// breaker decides whether a job's cache asks the store, nil for a store nobody
	// guards, and storeDeadline is how long a job waits for it; storeChanged wakes
	// the report of what the breaker did, and storeResend says it again unchanged.
	breaker       *storeBreaker
	storeDeadline time.Duration
	storeChanged  chan struct{}
	storeResend   atomic.Bool
}

type cacheSession struct {
	mu          sync.Mutex
	admit       chan struct{}
	token       string
	instance    string
	trust       provider.TrustClass
	owner       string
	repository  string
	workflowRef string
	intercept   bool
	// cache is the tier's cache configuration the session was scoped with, or
	// nil for the legacy behaviour.
	cache    *config.CacheSpec
	leaseID  string
	epoch    int64
	observed cacheObserved
	// actionsAuthority is the proven authority of a default-branch session's
	// job, kept once the control plane has proved it. Guarded by authorityMu,
	// never by mu, because it is asked for inside handlers that take mu.
	authorityMu      sync.Mutex
	actionsAuthority *dispatch.CacheAuthority
	// unprovenUntil is when an unproven answer stops standing, under
	// authorityMu, so a job that cannot be proved asks at most that often.
	unprovenUntil time.Time
	// bindingWaited is whether a call has already waited out the plane's
	// binding of the job, under authorityMu, so it is waited for only once.
	bindingWaited bool
	// runHint is the run the job's own Actions token names, read from its first
	// cache call that carried one and never trusted: it only tells the control
	// plane where to look (#948). Under authorityMu.
	runHint int64
	// writeWaited is whether a save holding only a provisional authority has
	// already waited for one that can grant a write, under authorityMu, so it is
	// waited for only once.
	writeWaited bool
	// hosts are the content-addressed cache volumes the node mounted for this
	// session, and casAdmit bounds their concurrent transfers.
	hosts    map[config.CacheKind]*hostVolume
	casAdmit chan struct{}
	// casRetryAt is when a kind whose attach failed may be attached again, under
	// mu; see casAttachBackoff.
	casRetryAt map[config.CacheKind]time.Time
	// pathID names the session's host mount points. It is not the bearer, which
	// must never reach a mount table or a mount's argv; a session recorded by an
	// older binary keeps its token here, so what it mounted is still found.
	pathID string
	// gitAllowedAt is when the kill switch last allowed the git cache, under mu.
	gitAllowedAt time.Time
	// gitAdmit bounds the session's git requests and gitFetch its mirror
	// fetches, one at a time; gitPending counts refreshes whose outcome is not
	// yet noted, under mu.
	gitAdmit   chan struct{}
	gitFetch   chan struct{}
	gitPending int
	// npmAsked says a request the npm store may answer arrived, under mu. What
	// it got is noted when it is answered, a tarball fill's only once its body
	// is in, and a request cut short notes nothing: either way the cache was
	// asked, so it is never "unused". npmInflight counts requests from the
	// guest reaching the cache until what each got is known; atomic, so a
	// teardown can wait on it without the session's lock.
	npmAsked    bool
	npmInflight atomic.Int32
	// settled says settlement has run, under mu: an npm verdict it held back
	// for a request in flight is reported when the last one ends.
	settled bool
	// npmFinal says the teardown's wait for npm requests is over, under mu:
	// settlement holds nothing back any more, and a request still in flight
	// leaves what was noted, or could-not-tell.
	npmFinal bool
	// building is what each build cache did so far, under mu; reported when the
	// session ends.
	building map[config.CacheKind]alloc.BuildCache
	// inflight counts CacheService calls between dispatch and their recorded
	// outcome, so settlement does not write `unused` over a call still being
	// answered.
	inflight int
	closed   bool
	// actionsFailed says a call or a blob leg billet owned failed locally, set
	// without the session lock so a busy lock cannot lose it; absorbActionsFailure
	// moves it into observed.
	actionsFailed atomic.Bool
	// closing mirrors closed without the session lock, which RetryClosed holds
	// for the whole of a discard. Closing an already closed session must not
	// wait on storage.
	closing atomic.Bool
	// finished says the session has left the service's indexes and its record
	// is gone; an outcome recorded after that is reported but no longer written,
	// or the record would come back as an orphan.
	finished bool
	// recovered says this process loaded the session from disk rather than
	// creating it, so it did not witness the session's whole life and cannot
	// say what the guest never asked for.
	recovered bool
	// guest is what the session's guest agent reported, in memory only: a
	// restart loses it, and recovered says so.
	guest    guestChannel
	slots    [provider.MaxVolumes]*cacheAttachment
	actions  map[string]*actionsArchive
	receipts map[string]*actionsReceipt
	// late is every volume the store came back with after the job had stopped waiting,
	// durable until it is discarded, and acquiring counts the calls still out; both
	// under mu, and a session with either cannot finish.
	late      []storecontract.Volume
	acquiring int
	// candidates are the candidates this session holds for its cleanup to give back
	// (#1523): an inline commit's, named here before it is made and forgotten once its
	// publication lands, and every candidate a publication gave up or an attempt made
	// before the one retried; under mu.
	candidates []*heldCandidate
}

// CacheCredentials identifies one managed guest's cache session.
type CacheCredentials struct {
	Token        string
	ActionsProxy string
	// NpmProxy is the same tunnel as ActionsProxy, named when the tier has the npm
	// cache, so the guest remaps the registry only when its node serves it.
	NpmProxy string
	// ActionsCAPEM is the interception authority, given when either is named.
	ActionsCAPEM string
}

// CacheSessionScope is the static authority configured for one runner pool.
type CacheSessionScope struct {
	Trust       provider.TrustClass
	Intercept   bool
	Owner       string
	Repository  string
	WorkflowRef string
	// LeaseID and Epoch name the lease the guest runs under, so an observation
	// can be attributed after the runner has forgotten the instance. Recorded
	// on the durable session; they authorise nothing, and the runner's own
	// mapping is preferred while it exists because a re-adoption moves the
	// epoch.
	LeaseID string
	Epoch   int64
	// Cache is the tier's effective cache configuration from the control plane,
	// or nil for the legacy behaviour an older control plane implies.
	Cache *config.CacheSpec
}

// CachePolicy reads the control plane's kill switch for one cache.
type CachePolicy interface {
	CacheAllowed(ctx context.Context, kind config.CacheKind, owner, repository string) (bool, error)
}

// ActionsPolicy reads the control plane's current interception kill switch.
type ActionsPolicy interface {
	ActionsCacheAllowed(ctx context.Context, owner, repository string) (bool, error)
}

// CacheObserver is told what the cache did for one guest, so the lease's
// history can carry it. The runner implements it.
//
// THE LEASE TRAVELS WITH THE CALL, from the session's durable record, so a
// process that never launched the guest can still attribute what it saw. The
// runner prefers its own mapping while it holds one, because that carries the
// epoch in force now.
type CacheObserver interface {
	ObserveCache(ctx context.Context, instance, leaseID string, epoch int64,
		obs alloc.CacheObservation) error
}

// cacheObserved is what one session has seen the cache do, and whether the
// control plane has been told.
//
// DURABLE WITH THE SESSION, because the report is best effort at the moment of
// observation and is resent when the compute ends; a restart in between must
// not forget what the guest saw. The first observation of each half is kept,
// except that the Actions half's `unavailable` replaces whatever came before it,
// which is the same rule the ledger applies, so the two cannot disagree.
type cacheObserved struct {
	ImageCache      string `json:"image_cache,omitempty"`
	CacheGeneration string `json:"cache_generation,omitempty"`
	ActionsCache    string `json:"actions_cache,omitempty"`
	StickyCache     string `json:"sticky_cache,omitempty"`
	GitCache        string `json:"git_cache,omitempty"`
	BazelCache      string `json:"bazel_cache,omitempty"`
	GoCache         string `json:"go_cache,omitempty"`
	NpmCache        string `json:"npm_cache,omitempty"`
	// Reported says everything above has reached the control plane.
	Reported bool `json:"reported,omitempty"`
	// ActionsPending says the first CacheService call was dispatched and its
	// outcome not yet recorded. DURABLE, so a crash inside that call leaves the
	// Actions half unknown after a restart rather than settled as unused: the
	// guest made a call, and what it got could not be told.
	ActionsPending bool `json:"actions_pending,omitempty"`
}

func (o cacheObserved) observation() alloc.CacheObservation {
	return alloc.CacheObservation{
		ImageCache:      alloc.ImageCache(o.ImageCache),
		CacheGeneration: o.CacheGeneration,
		ActionsCache:    alloc.ActionsCache(o.ActionsCache),
		BuildCaches: alloc.BuildCaches{
			Sticky: alloc.BuildCache(o.StickyCache), Git: alloc.BuildCache(o.GitCache),
			Bazel: alloc.BuildCache(o.BazelCache), Go: alloc.BuildCache(o.GoCache),
			Npm: alloc.BuildCache(o.NpmCache),
		},
	}
}

type cacheAttachment struct {
	Volume      storecontract.Volume `json:"volume"`
	Publication string               `json:"publication,omitempty"`
	Docker      bool                 `json:"docker,omitempty"`
	// Unmounted says this Docker image store was never durably handed to the
	// guest: its attach has not succeeded, failed, or could not be recorded, so
	// the guest went cold without it. Nothing settles, publishes or lets the
	// guest discard it, and the session's cleanup discards it once the compute
	// is gone.
	Unmounted bool `json:"unmounted,omitempty"`
	Settling  bool `json:"settling,omitempty"`
	Ready     bool `json:"ready,omitempty"`
	// Deferred says the guest committed a default-branch sticky disk, which
	// publishes only once the job's completion authorises it.
	Deferred bool `json:"deferred,omitempty"`
	// Intent is the completion's authority to publish, and Journal how far the
	// publication the cache loop runs has got.
	Intent  *publishIntent  `json:"intent,omitempty"`
	Journal *publishJournal `json:"journal,omitempty"`
	// WritesLost says a detach or a snapshot reported that writes to this volume
	// never reached its storage, which the kernel says once: nothing publishes it,
	// and the session's cleanup discards it (writeslost.go).
	WritesLost bool `json:"writes_lost,omitempty"`
	// Discarded says the guest asked for it to be discarded, recorded before its
	// detach: nothing publishes it after that, whatever becomes of the detach, which
	// can fail having heard of lost writes it keeps for a detach that never comes.
	Discarded bool `json:"discarded,omitempty"`
}

// refused says nothing may publish the attachment: its writes were lost, or the
// guest discarded it.
func (a *cacheAttachment) refused() bool { return a.WritesLost || a.Discarded }

// NewCacheService constructs a node-local cache endpoint.
func NewCacheService(
	endpoint string,
	namespace string,
	stateDir string,
	storage storecontract.Store,
	attacher provider.VolumeAttacher,
	log *slog.Logger,
) (*CacheService, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("node: cache endpoint %q must be an http(s) origin", endpoint)
	}

	if storage == nil || attacher == nil {
		return nil, errors.New("node: a cache service needs storage and a volume attacher")
	}
	if strings.TrimSpace(namespace) == "" || strings.ContainsRune(namespace, 0) {
		return nil, errors.New("node: a cache service needs a non-empty deployment namespace")
	}
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("node: a cache service needs the node state directory")
	}

	if log == nil {
		log = slog.Default()
	}

	service := &CacheService{
		endpoint: endpoint, namespace: namespace, store: storage, attacher: attacher, log: log,
		rootState:  stateDir,
		stateDir:   filepath.Join(stateDir, cacheSessionDirectory),
		syncDir:    syncDirectory,
		byToken:    make(map[string]*cacheSession),
		byInstance: make(map[string]string),
		actionIO:   hostActionsVolumeManager{},
		wait:       sleepFor,
		now:        time.Now,
		closed:     make(chan struct{}, 1),

		guestDecode: make(chan struct{}, guestDecodeSlots),
		logDecode:   make(chan struct{}, jobLogDecodeSlots),
	}
	service.remoteAPI = reapi.New(service.openRemoteAPIVolume)
	service.git = newGitProxy(filepath.Join(stateDir, gitMirrorsDirectory))
	service.casFill = casFillDefault
	service.casCacheFill = casCacheFill
	service.casPolicyEvery = casPolicyAge
	service.closedSessionRetry = time.Minute
	service.npmSettleWait = defaultNpmSettleWait
	service.answerCloseWait = defaultAnswerCloseWait
	if err := service.loadSessions(); err != nil {
		return nil, err
	}
	for _, session := range service.byToken {
		if session.intercept {
			if _, err := service.ensureActionsProxy(); err != nil {
				return nil, err
			}
		}
		if session.npmEnabled() {
			if err := service.ensureNpmCache(); err != nil {
				return nil, err
			}
		}
	}

	return service, nil
}

func (s *CacheService) qualifiedKey(key string) string { return s.namespace + "/" + key }

// Endpoint is the origin placed in a microVM's metadata.
func (s *CacheService) Endpoint() string { return s.endpoint }

// SetActionsPolicy installs the control-plane policy reader before the listener starts.
func (s *CacheService) SetActionsPolicy(policy ActionsPolicy) { s.actionRule = policy }

// SetCachePolicy installs the kill switch every cache kind is asked before a
// local operation and again before a deferred publication.
func (s *CacheService) SetCachePolicy(policy CachePolicy) { s.policy = policy }

// SetCacheObserver installs where observations are reported, before the
// listener starts. Without one they are kept on the session and reported to
// nobody.
func (s *CacheService) SetCacheObserver(observer CacheObserver) { s.observer = observer }

// observe records what the cache did for a session and tells the control
// plane. Called with session.mu held.
//
// THE FIRST OBSERVATION OF EACH HALF IS KEPT, and the generation moves with
// the image-cache token. A half already observed is left alone, so a repeat
// costs nothing and a later, different observation cannot replace what the
// guest first saw.
func (s *CacheService) observe(ctx context.Context, session *cacheSession, obs alloc.CacheObservation) {
	changed := absorbActionsFailure(session)

	if obs.ImageCache != "" && session.observed.ImageCache == "" {
		session.observed.ImageCache = string(obs.ImageCache)
		session.observed.CacheGeneration = obs.CacheGeneration
		changed = true
	}

	// A local failure has already replaced the Actions half above, whatever came
	// before it: observeActions marks it on the session (#694).
	if obs.ActionsCache != "" && session.observed.ActionsCache == "" {
		session.observed.ActionsCache = string(obs.ActionsCache)
		session.observed.ActionsPending = false
		changed = true
	}

	for _, field := range []struct {
		observed *string
		outcome  alloc.BuildCache
	}{
		{&session.observed.StickyCache, obs.Sticky}, {&session.observed.GitCache, obs.Git},
		{&session.observed.BazelCache, obs.Bazel}, {&session.observed.GoCache, obs.Go},
		{&session.observed.NpmCache, obs.Npm},
	} {
		if field.outcome != "" && *field.observed == "" {
			*field.observed = string(field.outcome)
			changed = true
		}
	}

	// NOTHING NEW IS STILL A RESEND of what the plane has not acknowledged:
	// settlement recomputes every build cache's verdict, so an observation
	// whose report failed reaches here unchanged on every later attempt.
	if !changed {
		s.report(ctx, session)

		return
	}

	session.observed.Reported = false

	// A SESSION ALREADY FINISHED HAS NO RECORD TO WRITE. Its file is gone and
	// it has left the indexes, so a write here would leave an orphan that loads
	// on the next start as a session for compute that does not exist. The
	// outcome is still reported, with the lease the session carries, and lost
	// only if that report fails.
	if session.finished {
		s.report(ctx, session)

		return
	}

	// DURABLE BEFORE IT IS SENT, so a report the plane never answered is resent
	// by whichever process ends the compute. A record that could not be written
	// is not reported either: an observation that exists only in memory would be
	// told to the plane once and, after a restart, never again, and the plane
	// would hold a fact this host cannot account for.
	if err := s.persistSession(session); err != nil {
		s.log.Warn("could not make a cache observation durable; it is kept in memory and "+
			"reported when the session next persists", "instance", session.instance, "error", err)

		return
	}

	s.report(ctx, session)
}

// report tells the control plane what the session has observed, bounded, and
// records that it landed. Called with session.mu held.
//
// BEST EFFORT HERE, AUTHORITATIVE AT THE END. A failure leaves Reported false,
// and settleObservation resends when the compute ends; what a plane blip costs
// is nothing, and what a wedged teardown costs is the resend. The caller's
// context is detached because it is a guest's request, and a guest that went
// away is no reason to lose what it saw.
func (s *CacheService) report(ctx context.Context, session *cacheSession) {
	if s.observer == nil || session.observed.Reported {
		return
	}

	obs := session.observed.observation()
	if obs == (alloc.CacheObservation{}) {
		return
	}

	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheReportLimit)
	defer cancel()

	if err := s.observer.ObserveCache(reportCtx, session.instance, session.leaseID,
		session.epoch, obs); err != nil {
		s.log.Warn("could not record what the cache did for a job; it is kept here and resent "+
			"when the compute ends", "instance", session.instance, "error", err)

		return
	}

	session.observed.Reported = true
	if session.finished {
		return
	}
	if err := s.persistSession(session); err != nil {
		s.log.Warn("could not record that a cache observation was reported; it may be resent",
			"instance", session.instance, "error", err)
	}
}

// settleObservation fills in whatever the session ended without observing and
// makes sure the control plane has been told. Called with session.mu held.
//
// WHAT IS WRITTEN IS STILL AN OBSERVATION: the session closed and the guest
// never asked for an image store, or never made a CacheService request. Only
// the process that created the session can say that; one that loaded it from
// disk did not see the guest's whole life, and a request the crashed process
// was answering, or had not yet recorded, is exactly what it would miss, so a
// recovered session leaves an unobserved half unknown. A session with no
// interception says "off" whoever settles it, because that token comes from
// how the session was scoped rather than from a request: a guest with no proxy
// can never make one.
func (s *CacheService) settleObservation(ctx context.Context, session *cacheSession) {
	session.settled = true
	var obs alloc.CacheObservation

	if session.observed.ImageCache == "" && !session.recovered {
		obs.ImageCache = alloc.ImageCacheUnused
	}

	// A CALL STILL BEING ANSWERED IS NOT "UNUSED". Its outcome is recorded
	// when the handler returns, under this same lock, and reported then with
	// the lease the session carries. A call a crash interrupted is not "unused"
	// either: the durable pending mark says the guest asked, and what it got
	// stays unknown, and a recovered session is treated so whether or not the
	// mark's write got to disk before the crash.
	if session.observed.ActionsCache == "" && session.inflight == 0 &&
		!session.observed.ActionsPending {
		switch {
		case !session.intercept:
			obs.ActionsCache = alloc.ActionsCacheOff
		case !session.recovered:
			obs.ActionsCache = alloc.ActionsCacheUnused
		}
	}

	obs.BuildCaches = settledBuildCaches(session)

	if obs != (alloc.CacheObservation{}) || session.actionsFailed.Load() {
		s.observe(ctx, session, obs)

		return
	}

	s.report(ctx, session)
}

// absorbActionsFailure records a local Actions failure observeActions could not
// write under the lock, and says whether the record changed. Called with
// session.mu held.
func absorbActionsFailure(session *cacheSession) bool {
	if !session.actionsFailed.Load() ||
		session.observed.ActionsCache == string(alloc.ActionsCacheUnavailable) {
		return false
	}
	session.observed.ActionsCache = string(alloc.ActionsCacheUnavailable)
	session.observed.ActionsPending = false
	session.observed.Reported = false

	return true
}

// buildCacheRank orders what a build cache did by how much it says: a cache
// that served one request warm was warm for the job, whatever else it did.
var buildCacheRank = map[alloc.BuildCache]int{
	alloc.BuildCacheWarm: 5, alloc.BuildCacheCold: 4, alloc.BuildCacheDisabled: 3,
	alloc.BuildCacheUnavailable: 2, alloc.BuildCacheBypassed: 1,
}

// noteBuildCache records what a build cache did for the session, keeping the
// most telling outcome so far. Called with session.mu held.
func noteBuildCache(session *cacheSession, kind config.CacheKind, outcome alloc.BuildCache) {
	if session.building == nil {
		session.building = make(map[config.CacheKind]alloc.BuildCache)
	}
	if buildCacheRank[outcome] > buildCacheRank[session.building[kind]] {
		session.building[kind] = outcome
	}
}

// npmVerdict is what the npm cache did for a session that saw the whole job
// and has no request in flight: what was noted, else unused for a tier that
// enables it and was never asked, else could-not-tell. Called with session.mu
// held.
func npmVerdict(session *cacheSession) alloc.BuildCache {
	if noted := session.building[config.CacheNpm]; noted != "" {
		return noted
	}
	if !session.npmAsked && sessionSetting(session, config.CacheNpm).Enabled {
		return alloc.BuildCacheUnused
	}

	return ""
}

// noteRefused records what a cache the kill switch kept from the session's job
// did: disabled when the switch refused it, unavailable when it could not be
// read. Called with session.mu held.
func noteRefused(session *cacheSession, kind config.CacheKind, answer policyAnswer) {
	outcome := alloc.BuildCacheUnavailable
	if answer == policyRefused {
		outcome = alloc.BuildCacheDisabled
	}
	noteBuildCache(session, kind, outcome)
}

// settledBuildCaches is what each build cache did over the session, reported
// once, when it ends. Called with session.mu held.
//
// A CACHE THE TIER ENABLES AND NOTHING NOTED IS "unused" only for the process
// that saw the whole session; one that recovered it from disk says nothing.
func settledBuildCaches(session *cacheSession) alloc.BuildCaches {
	for kind, hv := range session.hosts {
		switch {
		case hv.hit.Load():
			noteBuildCache(session, kind, alloc.BuildCacheWarm)
		case hv.used.Load():
			noteBuildCache(session, kind, alloc.BuildCacheCold)
		}
	}
	outcome := func(kind config.CacheKind) alloc.BuildCache {
		noted := session.building[kind]
		// A RECOVERED SESSION SAW ONLY PART OF THE JOB, so what it noted stands
		// only when nothing the part it missed did could outrank it.
		if session.recovered {
			if noted == alloc.BuildCacheWarm {
				return noted
			}

			return ""
		}
		// A REQUEST STILL IN FLIGHT MAY OUTRANK WHAT IS NOTED, and the first
		// observation is the one kept, so an npm verdict short of warm waits for
		// the last of them, which reports it (npmCache.end).
		if kind == config.CacheNpm {
			if session.npmInflight.Load() > 0 && noted != alloc.BuildCacheWarm {
				if !session.npmFinal {
					return ""
				}

				return noted
			}

			return npmVerdict(session)
		}
		if noted != "" {
			return noted
		}
		// A REFRESH STILL IN FLIGHT IS NOT "UNUSED": its outcome is noted when it
		// returns, after this report.
		if kind == config.CacheGit && session.gitPending > 0 {
			return ""
		}
		if sessionSetting(session, kind).Enabled {
			return alloc.BuildCacheUnused
		}

		return ""
	}

	return alloc.BuildCaches{
		Sticky: outcome(config.CacheSticky), Git: outcome(config.CacheGit),
		Bazel: outcome(config.CacheBazel), Go: outcome(config.CacheGo),
		Npm: outcome(config.CacheNpm),
	}
}

// beginActionsCall marks a CacheService call as in flight, and endActionsCall
// clears it once its outcome has been recorded. Between the two, settlement
// leaves the Actions half alone.
//
// THE FIRST CALL IS ALSO MARKED DURABLY, before it is dispatched, so a crash
// inside it does not let the next process settle the half as unused. The mark
// is cleared by the outcome's own write.
func (s *CacheService) beginActionsCall(session *cacheSession) {
	session.mu.Lock()
	defer session.mu.Unlock()

	session.inflight++

	if session.observed.ActionsCache != "" || session.observed.ActionsPending || session.finished {
		return
	}

	session.observed.ActionsPending = true
	if err := s.persistSession(session); err != nil {
		s.log.Warn("could not record that an Actions cache call is in flight; a crash inside it "+
			"would settle the job's cache outcome as unused", "instance", session.instance,
			"error", err)
	}
}

func (s *CacheService) endActionsCall(session *cacheSession) {
	session.mu.Lock()
	session.inflight--
	session.mu.Unlock()
}

// SettleObservation settles what the cache did for one instance while the
// caller still holds its lease.
//
// CALLED BY THE RUNNER BEFORE IT FORGETS A REQUEST, because the report needs
// the lease the instance belongs to and Cleanup runs after that mapping is
// gone. Cleanup settles too, for the paths where the mapping survives it.
func (s *CacheService) SettleObservation(ctx context.Context, instance string) {
	s.mu.Lock()
	token, ok := s.byInstance[instance]
	if !ok {
		s.mu.Unlock()

		return
	}

	session := s.byToken[token]
	s.mu.Unlock()

	// DETACHED FROM THE TEARDOWN'S CONTEXT, and bounded. A destroy arrives on a
	// context that may already be cancelled, and a settlement that gave up on
	// the lock wait would let the runner forget the lease before the last
	// report was attempted. The bound keeps a wedged session from holding the
	// teardown.
	// AN NPM REQUEST STILL IN FLIGHT ENDS FIRST, on a bound of its own and
	// without the session's lock: its compute is gone, so its connection is, and
	// the verdict it holds back reaches the plane while the lease can still take
	// it. One still in flight at the bound holds nothing back.
	awaitNpm(session, s.npmSettleWait)

	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheReportLimit)
	defer cancel()

	if err := lockCacheSession(settleCtx, session); err != nil {
		s.log.Warn("could not settle what the cache did for a job before its compute was "+
			"forgotten; the session's cleanup will try once more",
			"instance", instance, "error", err)

		return
	}
	defer session.mu.Unlock()

	session.npmFinal = true
	s.settleObservation(settleCtx, session)
}

// defaultNpmSettleWait bounds how long a teardown's settlement waits for npm
// requests in flight.
const defaultNpmSettleWait = 5 * time.Second

// awaitNpm waits until the session has no npm request in flight, for at most
// wait. It never takes session.mu, which a stalled storage operation can hold.
func awaitNpm(session *cacheSession, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for session.npmInflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

// Prepare creates one unguessable session credential before compute starts.
func (s *CacheService) Prepare(instance string, trust provider.TrustClass) (CacheCredentials, error) {
	return s.PrepareScoped(instance, CacheSessionScope{Trust: trust})
}

// PrepareScoped creates a session bound to the pool's configured cache scope.
func (s *CacheService) PrepareScoped(
	instance string,
	scope CacheSessionScope,
) (CacheCredentials, error) {
	if strings.TrimSpace(instance) == "" {
		return CacheCredentials{}, errors.New("node: a cache session needs an instance")
	}

	if scope.Trust != provider.TrustTrusted && scope.Trust != provider.TrustUntrusted {
		return CacheCredentials{}, errors.New("node: cannot give cache access to work with unknown trust")
	}
	if scope.Intercept && !defaultBranchScope(scope.Cache) {
		if err := validateActionsScope(scope); err != nil {
			return CacheCredentials{}, err
		}
	}
	if err := validateSessionLease(instance, scope.LeaseID, scope.Epoch); err != nil {
		return CacheCredentials{}, err
	}
	if err := validateSessionCache(scope.Cache); err != nil {
		return CacheCredentials{}, err
	}
	var spec *config.CacheSpec
	if scope.Cache != nil {
		clone := *scope.Cache
		spec = &clone
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.byInstance[instance]; exists {
		return CacheCredentials{}, fmt.Errorf("node: cache session for %s already exists", instance)
	}

	for {
		token, err := randomCacheToken()
		if err != nil {
			return CacheCredentials{}, err
		}
		if s.tokenExists(token) {
			continue
		}

		session := &cacheSession{
			token: token, instance: instance, trust: scope.Trust,
			owner: scope.Owner, repository: scope.Repository, workflowRef: scope.WorkflowRef,
			intercept: scope.Intercept, cache: spec,
			leaseID: scope.LeaseID, epoch: scope.Epoch,
			admit:    make(chan struct{}, 1),
			actions:  make(map[string]*actionsArchive),
			receipts: make(map[string]*actionsReceipt),
			hosts:    make(map[config.CacheKind]*hostVolume),
			casAdmit: make(chan struct{}, casConcurrency),
			gitAdmit: make(chan struct{}, gitSessionWork),
			gitFetch: make(chan struct{}, 1),
			pathID:   sessionPathID(token),
		}
		credentials := CacheCredentials{Token: token}
		if npm := session.npmEnabled(); scope.Intercept || npm {
			proxy, err := s.ensureActionsProxy()
			if err != nil {
				return CacheCredentials{}, err
			}
			tunnel, err := proxyURL(s.endpoint, token)
			if err != nil {
				return CacheCredentials{}, err
			}
			if scope.Intercept {
				credentials.ActionsProxy = tunnel
			}
			if npm {
				if err := s.ensureNpmCache(); err != nil {
					return CacheCredentials{}, err
				}
				credentials.NpmProxy = tunnel
			}
			credentials.ActionsCAPEM = string(proxy.ca.CertPEM())
		}
		if err := s.persistSession(session); err != nil {
			return CacheCredentials{}, err
		}

		s.byToken[token] = session
		s.byInstance[instance] = token

		return credentials, nil
	}
}

func randomCacheToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("node: mint a cache session capability: %w", err)
	}

	return hex.EncodeToString(raw[:]), nil
}

// tokenExists is called while s.mu is held.
func (s *CacheService) tokenExists(token string) bool {
	return s.byToken[token] != nil
}

// finishSession removes a fully discarded session while session.mu is held.
func (s *CacheService) finishSession(session *cacheSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	token, ok := s.byInstance[session.instance]
	if !ok || token != session.token || s.byToken[token] != session {
		return nil
	}

	if err := s.removeSession(session); err != nil {
		return err
	}
	delete(s.byInstance, session.instance)
	delete(s.byToken, token)
	session.finished = true

	return nil
}

// Cleanup discards every volume after its compute is proved gone.
func (s *CacheService) Cleanup(ctx context.Context, instance string) error {
	session := s.sessionOf(instance)
	if session == nil {
		return nil
	}

	return s.cleanupSession(ctx, session, true, true)
}

// Close ends an instance's session after its compute is proved gone and leaves
// its volumes to RetryClosed.
//
// A DISCARD IS STORAGE, NOT COMPUTE, and does not belong on the path that proved
// the compute gone: a storage cluster that refuses or ignores `rbd rm` must cost
// nothing but the discard itself. The closed record is durable before this
// returns, so nothing is lost by discarding later, and a session already closed
// is not waited for, because RetryClosed may hold it for as long as storage takes.
func (s *CacheService) Close(ctx context.Context, instance string) error {
	session := s.sessionOf(instance)
	if session == nil || session.closing.Load() {
		return nil
	}

	return s.cleanupSession(ctx, session, true, false)
}

// ClosedSessions is signalled whenever a session is closed with volumes still to
// discard; whatever runs RetryClosed wakes on it.
func (s *CacheService) ClosedSessions() <-chan struct{} { return s.closed }

func (s *CacheService) sessionOf(instance string) *cacheSession {
	s.mu.Lock()
	defer s.mu.Unlock()

	token, ok := s.byInstance[instance]
	if !ok {
		return nil
	}

	return s.byToken[token]
}

func (s *CacheService) signalClosed() {
	select {
	case s.closed <- struct{}{}:
	default:
	}
}

// RetryClosed releases cache volumes whose earlier cleanup was interrupted.
func (s *CacheService) RetryClosed(ctx context.Context) error {
	if s.blobStore() != nil {
		return s.retryClosedSideBySide(ctx)
	}

	s.mu.Lock()
	sessions := make([]*cacheSession, 0, len(s.byToken))
	for _, session := range s.byToken {
		sessions = append(sessions, session)
	}
	s.mu.Unlock()

	var failures []error
	for _, session := range sessions {
		if err := s.cleanupSession(ctx, session, false, true); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

// ReconcileInventory closes cache sessions whose compute is absent from a
// successful provider inventory, leaving their volumes to RetryClosed. Only a
// successful list is evidence: an empty inventory is meaningful, while a list
// error must leave every session fenced.
func (s *CacheService) ReconcileInventory(ctx context.Context, instances []*provider.Instance) error {
	present := make(map[string]bool, len(instances))
	for _, instance := range instances {
		present[instance.Name] = true
	}

	s.mu.Lock()
	missing := make([]*cacheSession, 0)
	for _, session := range s.byToken {
		if !present[session.instance] && !session.closing.Load() {
			missing = append(missing, session)
		}
	}
	s.mu.Unlock()

	var failures []error
	for _, session := range missing {
		if err := s.cleanupSession(ctx, session, true, false); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

// RenewActive keeps every mounted generation out of eviction. A job may outlive
// the store's initial lease, so the node refreshes these for as long as it owns
// the corresponding compute session.
func (s *CacheService) RenewActive(ctx context.Context, until time.Time) error {
	s.mu.Lock()
	sessions := make([]*cacheSession, 0, len(s.byToken))
	for _, session := range s.byToken {
		sessions = append(sessions, session)
	}
	s.mu.Unlock()

	var failures []error
	for _, session := range sessions {
		if err := lockCacheSession(ctx, session); err != nil {
			failures = append(failures, err)

			continue
		}

		renewed := false
		// ONLY A LEASE THAT IS DUE. Each renewal takes the site's one cache index
		// lock, and renewing every volume to seven hours ahead every five minutes
		// was a lock acquisition per volume per pass that a guest's Docker image
		// store queued behind (#320); a lease is renewed once it has less than
		// cacheRenewWithin left, about once an hour. One whose expiry the node never
		// recorded is due.
		renew := func(volume *storecontract.Volume, what string) {
			if !volume.Lease.Expires.IsZero() && volume.Lease.Expires.Sub(s.now()) > cacheRenewWithin {
				return
			}
			if err := s.store.RenewActive(ctx, *volume, until); err != nil {
				failures = append(failures, fmt.Errorf("%s %s: %w", session.instance, what, err))

				return
			}
			volume.Lease.Expires = until
			renewed = true
		}

		// A CLOSED SESSION'S PENDING PUBLICATIONS ARE RENEWED TOO, so the parent
		// generation of a clone waiting to be published cannot be evicted under it.
		for slot, attachment := range session.slots {
			if attachment == nil || attachment.Volume.Lease.ID == "" ||
				(session.closed && !pendingPublication(attachment)) {
				continue
			}
			renew(&attachment.Volume, fmt.Sprintf("slot %d", slot))
		}
		for kind, hv := range session.hosts {
			if hv.Volume.Lease.ID == "" || (session.closed && hv.Intent == nil) {
				continue
			}
			renew(&hv.Volume, fmt.Sprintf("%s cache", kind))
		}
		if !session.closed {
			for id, archive := range session.actions {
				if archive.Volume.Lease.ID == "" {
					continue
				}
				renew(&archive.Volume, "Actions cache "+id)
			}
		}

		// THE NEW EXPIRY IS DURABLE, so a restart does not renew everything again
		// at once; one that cannot be written leaves the old expiry, which only
		// renews sooner.
		if renewed {
			if err := s.persistSession(session); err != nil {
				failures = append(failures, fmt.Errorf("%s: record renewed cache leases: %w",
					session.instance, err))
			}
		}
		session.mu.Unlock()
	}

	return errors.Join(failures...)
}

// cleanupSession closes a session when closeSession is set (otherwise it acts
// only on one already closed), then discards its volumes when discard is set.
func (s *CacheService) cleanupSession(
	ctx context.Context,
	session *cacheSession,
	closeSession, discard bool,
) error {
	if err := lockCacheSession(ctx, session); err != nil {
		return err
	}
	defer session.mu.Unlock()

	s.mu.Lock()
	owned := s.byToken[session.token] == session && s.byInstance[session.instance] == session.token
	s.mu.Unlock()
	if !owned || (!closeSession && !session.closed) {
		return nil
	}

	session.closed = true
	session.closing.Store(true)
	if err := s.persistSession(session); err != nil {
		return fmt.Errorf("node: record closed cache session for %s: %w", session.instance, err)
	}

	// THE SESSION IS OVER, so what it never observed is now known, and a report
	// the plane never answered gets its last chance from this process.
	s.settleObservation(ctx, session)

	if !discard {
		s.signalClosed()

		return nil
	}

	var failures []error
	for slot, attachment := range session.slots {
		if attachment == nil {
			continue
		}

		// PUBLISHED BEFORE IT IS DISCARDED, when the job's completion authorised
		// it: the compute is gone by now, so nothing can still be writing the
		// clone. A publication that is not finished keeps its slot for the next
		// pass; one that is finished leaves nothing to discard if Snapshot took
		// the clone.
		if attachment.Intent != nil {
			done, err := s.publishDeferred(ctx, session, slot, attachment)
			if err != nil {
				s.log.Warn("could not yet publish a cache a completed job wrote; will retry",
					"instance", session.instance, "slot", slot, "error", err)
			}
			if !done {
				failures = append(failures, fmt.Errorf("slot %d: publication pending", slot))

				continue
			}
			if attachment.Journal != nil && attachment.Journal.Consumed {
				session.slots[slot] = nil
				if err := s.persistSession(session); err != nil {
					return fmt.Errorf("node: record published cache volume of %s slot %d: %w",
						session.instance, slot, err)
				}

				continue
			}
		}

		if err := s.store.Discard(ctx, attachment.Volume); err != nil {
			failures = append(failures, fmt.Errorf("slot %d: %w", slot, err))

			continue
		}

		session.slots[slot] = nil
		if err := s.persistSession(session); err != nil {
			return fmt.Errorf("node: record discarded cache volume of %s slot %d: %w",
				session.instance, slot, err)
		}
	}
	// A VOLUME NOT DONE KEEPS THE SESSION OPEN, with or without an error: one
	// waiting its turn to publish answers not done and no error, and a session
	// finished around it would forget the volume and never publish it.
	pending := false
	for kind, hv := range session.hosts {
		done, err := s.releaseCASVolume(ctx, session, hv)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s cache: %w", kind, err))
		}
		if !done {
			pending = true

			continue
		}
		delete(session.hosts, kind)
		if err := s.persistSession(session); err != nil {
			return fmt.Errorf("node: record released %s cache of %s: %w", kind, session.instance, err)
		}
	}
	for id, archive := range session.actions {
		if err := archive.lockExclusive(ctx); err != nil {
			failures = append(failures, fmt.Errorf("actions cache %s wait for archive: %w", id, err))

			break
		}
		// A finalization takes its archive out of the session, so one still here
		// was reserved and never finalized: the job's save published nothing.
		if archive.Mode == actionsModeUpload {
			s.log.Warn("an Actions cache save was reserved and never finalized; nothing was published",
				"instance", session.instance, "key", archive.CacheKey, "version", archive.Version)
		}
		if archive.Upload != "" {
			s.releaseStagedBlocks(ctx, session, archive.Upload)
		}
		if archive.objectBacked() {
			archive.mu.Unlock()
			delete(session.actions, id)
			if err := s.persistSession(session); err != nil {
				return fmt.Errorf("node: record released Actions cache of %s: %w", session.instance, err)
			}

			continue
		}
		if !archive.Unmounted {
			if err := s.actionIO.Unmount(ctx, s.actionsMountPath(session, archive)); err != nil {
				failures = append(failures, fmt.Errorf("actions cache %s unmount: %w", id, err))
				archive.mu.Unlock()

				continue
			}
		}
		// A CANDIDATE ITS FINALIZATION NAMED AND NEVER MADE A RECEIPT'S, a crash between
		// the two having left it (#1523), is held on the session, which gives it back
		// once every writer is released.
		if archive.CandidateName != "" {
			session.candidates = append(session.candidates,
				&heldCandidate{Key: archive.StoreKey, Name: archive.CandidateName})
			archive.CandidateName = ""

			if err := s.persistSession(session); err != nil {
				archive.mu.Unlock()

				return fmt.Errorf("node: record the candidate of Actions cache %s of %s: %w", id,
					session.instance, err)
			}
		}
		if err := s.store.Discard(ctx, archive.Volume); err != nil {
			failures = append(failures, fmt.Errorf("actions cache %s discard: %w", id, err))
			archive.mu.Unlock()

			continue
		}
		archive.mu.Unlock()
		delete(session.actions, id)
		if err := s.persistSession(session); err != nil {
			return fmt.Errorf("node: record discarded Actions cache of %s: %w",
				session.instance, err)
		}
	}
	// A FINALIZATION THAT NEVER COMPLETED LEFT ITS BLOCKS, its archive having become
	// this receipt.
	// AND A VOLUME'S LEFT ITS WRITER, which nothing else gives back: a
	// publication the kill switch refused, or one that failed and was never
	// retried, would hold the key from every other job until its lease ran out.
	// Best effort, under one bound for all of them that this pass's own
	// cancellation ends, because the session's lock is held: one the store does
	// not answer ends with its lease.
	releaseCtx, endReleases := context.WithTimeout(ctx, cacheCleanupMargin)
	defer endReleases()
	for _, receipt := range session.receipts {
		if receipt.Upload != "" && !receipt.Complete {
			s.releaseStagedBlocks(ctx, session, receipt.Upload)
		}
		if receipt.Upload == "" && !receipt.Complete && receipt.Lease.ID != "" && releaseCtx.Err() == nil {
			if err := s.store.ReleaseWriter(releaseCtx, receipt.Lease, receipt.Fence); err != nil {
				s.log.Warn("could not give back an unpublished Actions cache entry's writer; it ends with its lease",
					"instance", session.instance, "key", receipt.StoreKey, "error", err)
			}
		}
	}
	endReleases()

	// AND THE CANDIDATES NO PUBLICATION MADE CURRENT (#1523), after every writer is given
	// back and under a bound of their own, so a wait for the store's cache lock delays no
	// key's next writer: a receipt's, and those inline commits named and never settled.
	// One that landed is kept by the store's record of it, one whose publication is
	// unsettled is the store's eviction's once this session has ended, and one that cannot
	// be given back now is said.
	discardCtx, endDiscards := context.WithTimeout(ctx, cacheCleanupMargin)
	defer endDiscards()
	// ONLY WHAT THE RECORD SAYS TOO: a hold or an abandonment whose own write failed is
	// in memory alone, and a restart would publish from the record a candidate given
	// back. This write proves the record says what memory does, or nothing is given back,
	// and the store's eviction takes what this session ends holding.
	givesBack := func(receipt *actionsReceipt) bool {
		return receipt.Upload == "" && !receipt.OK && !receipt.CandidateGone && receipt.Settles
	}
	if len(session.candidates) > 0 || slices.ContainsFunc(slices.Collect(maps.Values(session.receipts)), givesBack) {
		if err := s.persistSession(session); err != nil {
			s.log.Warn("could not record a cache session before giving back its candidates; none is "+
				"given back now", "instance", session.instance, "error", err)
			endDiscards()
		}
	}
	for _, receipt := range session.receipts {
		if !givesBack(receipt) || discardCtx.Err() != nil {
			continue
		}

		name := candidateNameOf(receipt.Candidate.Handle)
		if err := s.discardCandidate(discardCtx, receipt.StoreKey, &name, receipt.Unsettled, func() error {
			receipt.CandidateGone = true

			return s.persistSession(session)
		}); err != nil {
			s.log.Warn("could not give back an unpublished Actions cache entry's candidate; the store's "+
				"eviction takes it once this session has ended", "instance", session.instance,
				"key", receipt.StoreKey, "error", err)
		}
	}
	for _, held := range slices.Clone(session.candidates) {
		if discardCtx.Err() == nil {
			s.giveBack(discardCtx, session, held)
		}
	}

	late := slices.Clone(session.late)
	for i := range late {
		if err := s.store.Discard(ctx, late[i]); err != nil {
			failures = append(failures, fmt.Errorf("a volume that came back too late: %w", err))

			continue
		}
		session.forgetLateVolume(late[i])
		if err := s.persistSession(session); err != nil {
			return fmt.Errorf("node: record discarded late cache volume of %s: %w", session.instance, err)
		}
	}
	// A CALL STILL OUT MAY COME BACK WITH A VOLUME, and finishing would leave it with
	// no custody; it signals this pass again when it has come back.
	if session.acquiring > 0 {
		pending = true
	}

	if err := errors.Join(failures...); err != nil {
		return fmt.Errorf("node: discard cache volumes of %s: %w", session.instance, err)
	}
	if pending {
		return nil
	}
	// A FAILURE MARKED AFTER SETTLEMENT IS REPORTED BEFORE THE RECORD GOES: a
	// download read, or an observation that waited out this cleanup's hold, was
	// written by the discards above and would otherwise be deleted unreported.
	// Twice, because the report's own write of the record takes up a failure
	// marked while the plane was being told. Best effort: a plane that refuses
	// the report, as it does once the lease has ended, is not waited for.
	for range 2 {
		if !absorbActionsFailure(session) && session.observed.Reported {
			break
		}
		s.report(ctx, session)
	}
	if err := s.finishSession(session); err != nil {
		return fmt.Errorf("node: finish cache cleanup of %s: %w", session.instance, err)
	}

	return nil
}

// ServeHTTP serves the exact API understood by the sticky-disk action.
func (s *CacheService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		proxy := s.actionsProxy()
		if proxy == nil {
			http.Error(w, "actions interception is unavailable", http.StatusServiceUnavailable)

			return
		}
		proxy.serveConnect(w, r)

		return
	}
	// A GIT FETCH AUTHENTICATES BY BASIC CREDENTIALS, which is all git sends to
	// an origin it was rewritten to.
	if strings.HasPrefix(r.URL.Path, gitPathPrefix) {
		s.serveGit(r.Context(), w, r)

		return
	}
	// THE GUEST AGENT'S ROUTES ARE NOT ADMITTED ONE AT A TIME with the volume
	// API, whose Docker store attach holds the slot for minutes; they carry
	// limits of their own (guestreport.go).
	if strings.HasPrefix(r.URL.Path, guestPathPrefix) {
		s.serveGuest(w, r)

		return
	}
	session, ok := s.authenticate(r)
	if !ok {
		http.Error(w, "unauthorised cache session", http.StatusUnauthorized)

		return
	}
	// CONTENT-ADDRESSED TRANSFERS ARE MANY AND CONCURRENT, a build's worth at
	// once, so they have their own bound rather than the one-at-a-time
	// admission the volume API takes. A gRPC call is the Remote Execution API
	// over the same volume.
	if reapi.IsGRPC(r) {
		s.serveRemoteAPI(r.Context(), w, r, session)

		return
	}
	if strings.HasPrefix(r.URL.Path, casPathPrefix) {
		s.serveCAS(r.Context(), w, r, session)

		return
	}
	select {
	case session.admit <- struct{}{}:
		defer func() { <-session.admit }()
	default:
		http.Error(w, "another cache operation is already in progress", http.StatusTooManyRequests)

		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/docker-store":
		s.attachDockerStore(w, r, session)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/docker-store/ready":
		s.markDockerStoreReady(w, r, session)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
		s.attach(w, r, session)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/volumes/") &&
		strings.HasSuffix(r.URL.Path, "/commit"):
		s.commit(w, r, session)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/volumes/") &&
		strings.HasSuffix(r.URL.Path, "/discard"):
		s.discard(w, r, session)
	default:
		http.NotFound(w, r)
	}
}

func (s *CacheService) attachDockerStore(
	w http.ResponseWriter,
	r *http.Request,
	session *cacheSession,
) {
	started := time.Now()
	// EVERY STEP TOWARD THE ANSWER THAT TAKES A CONTEXT RUNS ON requestCtx, AND
	// EVERY CLEANUP ON ctx.
	// The answer is worth nothing once the guest has stopped waiting, so the
	// forward steps end with the request's bound or the guest's connection. A
	// cleanup ends with neither: the guest gives up just after the request's
	// bound, and the discard of a clone the session could not record, cancelled
	// by the hang-up, would leave a volume nothing knows about.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), cacheWorkLimit)
	defer cancel()
	requestCtx, cancelRequest := context.WithTimeout(r.Context(), dockerStoreRequestLimit)
	defer cancelRequest()

	var request struct {
		Architecture string `json:"architecture"`
	}
	if err := decodeCacheRequest(r.Body, &request); err != nil {
		http.Error(w, "invalid Docker image-store request", http.StatusBadRequest)

		return
	}
	if !validCacheArchitecture(request.Architecture) {
		http.Error(w, "invalid Docker image-store architecture", http.StatusBadRequest)

		return
	}
	if err := lockCacheSession(requestCtx, session); err != nil {
		s.log.Warn("Docker image store request could not take its cache session; the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond), "error", err)
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	defer session.mu.Unlock()
	if session.closed {
		http.Error(w, "cache session has ended", http.StatusGone)

		return
	}
	if session.slots[0] != nil {
		http.Error(w, "Docker image-store slot is unavailable", http.StatusConflict)

		return
	}
	setting := sessionSetting(session, config.CacheDocker)
	if !setting.Enabled || !s.sessionServingAllowed(requestCtx, session, config.CacheDocker) {
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "the Docker image store is off for this job", http.StatusForbidden)

		return
	}

	// THE ACQUISITION IS BOUNDED BY dockerStoreAttachLimit, inside the request's
	// own bound, and the cleanup below keeps the longer one. The guest asks for
	// its store before it starts its runner, and an image built before #320's fix
	// does so on a metadata token that lives five minutes, so an answer later than
	// that left it unable to read its own registration: on 2026-10-03 a store that
	// took eight and a half minutes, queued behind the cache index lock, ended with
	// "no command in the metadata" and a runner that never connected. A store not
	// ready in time is a cold job, which pulls its images; the store is offered
	// again to the next.
	key := s.cacheKeyFor(session, config.CacheDocker, request.Architecture, "")
	ceiling := volumeCeiling(setting)
	volume, cold, err := s.acquireVolume(requestCtx, session, dockerStoreAttachLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			return s.cloneOrCreate(acquireCtx, session.instance, key, ceiling, ceiling)
		})
	// A STORE THAT HAS STOPPED ANSWERING IS NOT ASKED: the guest starts Docker on its
	// own disk now, rather than after a deadline every other job has already waited
	// out.
	if errors.Is(err, errStoreOpen) {
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheBypassed})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	if err != nil {
		s.log.Warn("Docker image store is unavailable; the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond),
			"error", err)
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	// WHAT THE STORE ANSWERED: a clone of a generation is warm and names it, a
	// miss that became a fresh volume is cold. OBSERVED ONLY ONCE THE VOLUME IS
	// IN DURABLE CUSTODY, below: an observation persists the session and then
	// talks to the plane, and doing either before the slot is recorded is a
	// window in which a crash leaves a volume restart cleanup cannot find.
	observed := alloc.CacheObservation{ImageCache: alloc.ImageCacheCold}
	if !cold {
		observed = alloc.CacheObservation{
			ImageCache: alloc.ImageCacheWarm, CacheGeneration: volume.Generation,
		}
	}

	// RECORDED AS NEVER MOUNTED UNTIL THE ATTACH HAS SUCCEEDED AND THAT IS
	// DURABLE, so no path that loses track of the attach (a failed write, a
	// restart, a failed attach) leaves a store settlement would wait for.
	session.slots[0] = &cacheAttachment{
		Volume: volume, Publication: publicationLWW, Docker: true, Unmounted: true,
	}
	if err := s.persistSession(session); err != nil {
		discardErr := s.store.Discard(ctx, volume)
		var retryErr error
		if discardErr == nil {
			session.slots[0] = nil
		} else {
			retryErr = s.persistSession(session)
		}
		s.log.Warn("Docker image-store custody could not be made durable; the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond),
			"error", errors.Join(err, discardErr, retryErr))
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	if err := s.attacher.AttachVolume(requestCtx, session.instance, 0, volume.Device); err != nil {
		// A FAILED ATTACH IS NOT PROOF THE VOLUME IS FREE. EC2 may complete an
		// attachment it accepted after billet stopped waiting, its own timeouts
		// and describe calls can fail after it did, and its describes are
		// eventually consistent, so a detach and discard now would race it on
		// evidence that proves nothing. The volume stays in the session's
		// custody, already durable and still marked as never mounted, so
		// nothing waits to settle it, and the session's cleanup discards it once
		// the compute is proved gone; the guest goes cold without it.
		s.log.Warn("Docker image store could not be attached; the session keeps it until the "+
			"compute is gone, and the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond),
			"error", err)
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	// AN ATTACH THAT RETURNED AFTER THE REQUEST ENDED is answered cold: the guest
	// gives up twenty seconds after this bound, and a store recorded as mounted
	// for a guest that went cold is one settlement waits on.
	if requestCtx.Err() != nil {
		s.log.Warn("the Docker image store attached after the request's bound; the session keeps "+
			"it until the compute is gone, and the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond))
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	// MOUNTABLE ONLY ONCE THAT IS DURABLE. A store answered to the guest but
	// recorded as never mounted would be refused its readiness at settlement,
	// so a write that fails here sends the guest cold instead, and the store
	// stays in custody for the cleanup.
	session.slots[0].Unmounted = false
	if err := s.persistSession(session); err != nil {
		// A WRITE CAN FAIL AFTER ITS RENAME, at the directory sync, and leave
		// "mounted" installed; the never-mounted state is written again so the
		// record matches the cold answer, as far as a second write can.
		session.slots[0].Unmounted = true
		restoreErr := s.persistSession(session)
		s.log.Warn("the attached Docker image store could not be recorded as mounted; the session "+
			"keeps it until the compute is gone, and the job can continue cold",
			"instance", session.instance, "took", time.Since(started).Round(time.Millisecond),
			"error", errors.Join(err, restoreErr))
		s.observe(ctx, session, alloc.CacheObservation{ImageCache: alloc.ImageCacheUnavailable})
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	// THE GUEST HAS ITS STORE, so what the store answered is what it saw. How
	// long the whole request took is logged with each attach, which is what
	// measures #320's wait.
	s.observe(ctx, session, observed)
	s.log.Info("attached a Docker image store", "instance", session.instance,
		"cache", observed.ImageCache, "generation", volume.Generation,
		"took", time.Since(started).Round(time.Millisecond))

	guestDevice := guestVolumeDevice(0)
	if locator, ok := s.attacher.(provider.GuestVolumeLocator); ok {
		guestDevice = locator.GuestVolumeDevice(0, volume.Device)
	}
	writeCacheJSON(w, http.StatusCreated, map[string]any{
		"slot": 0, "device": guestDevice, "generation": volume.Generation, "cold": cold,
	})
}

func (s *CacheService) markDockerStoreReady(
	w http.ResponseWriter,
	r *http.Request,
	session *cacheSession,
) {
	// Readiness is cooperation from the guest, not authority granted to one
	// process inside it. Workflows have passwordless sudo and Docker-root
	// equivalence, so no metadata bearer can distinguish the helper from workflow
	// code. Settling remains closed until the node independently has both a
	// trusted job classification and GitHub's successful completed-job result.
	var request struct {
		Filesystem storecontract.Filesystem `json:"filesystem"`
	}
	if err := decodeCacheRequest(r.Body, &request); err != nil || request.Filesystem.Valid() != nil {
		http.Error(w, "invalid Docker image-store readiness proof", http.StatusBadRequest)

		return
	}
	if err := lockCacheSession(r.Context(), session); err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	defer session.mu.Unlock()
	attachment := session.slots[0]
	if session.closed || attachment == nil || !attachment.Docker || attachment.Unmounted {
		http.Error(w, "Docker image store is not attached", http.StatusNotFound)

		return
	}
	if !attachment.Settling {
		http.Error(w, "Docker image store is not settling", http.StatusConflict)

		return
	}
	attachment.Volume.Filesystem = request.Filesystem
	attachment.Ready = true
	if err := s.persistSession(session); err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	writeCacheJSON(w, http.StatusOK, map[string]any{"ready": true})
}

// SettleDocker publishes a prepared store only when GitHub reported success.
func (s *CacheService) SettleDocker(ctx context.Context, instance string, succeeded bool) error {
	// THIS RUNS ON THE TEARDOWN'S PATH, so a store that has stopped answering is not
	// waited on here, nor is the guest: what this job wrote is discarded with its
	// session, and the published generation stays.
	if s.breaker.isOpen() {
		s.log.Info("the site's store is not answering, so this job's Docker image store is not published",
			"instance", instance)

		return nil
	}
	s.mu.Lock()
	token, ok := s.byInstance[instance]
	if !ok {
		s.mu.Unlock()

		return nil
	}
	session := s.byToken[token]
	s.mu.Unlock()

	if !succeeded || session.trust != provider.TrustTrusted ||
		sessionPolicy(session) != config.CachePublishTrustedOnly {
		return nil
	}
	attachment, err := s.awaitDockerReady(ctx, session)
	if errors.Is(err, errNoDockerStore) {
		// SAID WHEREVER THE SESSION HAD THE CACHE: a session that never asked for a
		// store has nothing to say, and one that did published nothing, which on
		// 2026-11-15 a node's log was silent about while its guest had given the
		// store back before settlement opened. Which of the reasons below it was,
		// the node cannot tell from a slot that is empty.
		if sessionSetting(session, config.CacheDocker).Enabled {
			s.log.Info("a completed job's Docker image store will not publish: none was mounted "+
				"and still there to settle (the guest gave it back, never mounted one, or "+
				"replaced it)", "instance", instance)
		}

		return nil
	}
	if err != nil {
		return err
	}
	defer session.mu.Unlock()

	// A PUBLICATION ASKS THE KILL SWITCH NOW, before it takes the breaker's trial,
	// which a refusal would hold without asking the store: the store may have been
	// attached by a remembered answer while the plane was down. publishAcquired
	// asks again immediately before the pointer moves.
	if !s.sessionKindAllowed(ctx, session, config.CacheDocker) {
		return errPublicationRefused
	}

	// ASKED AGAIN AFTER THE WAIT, in which the breaker may have moved, and for the trial
	// on probation, which a publication can settle.
	if !s.breaker.admit() {
		s.log.Info("the site's store is not answering, so this job's Docker image store is not published",
			"instance", instance)

		return nil
	}

	return s.publishDocker(ctx, session, attachment)
}

// errNoDockerStore is awaitDockerReady's answer for a session with no Docker
// image store, one its guest never mounted, or one replaced while settlement
// waited: there is nothing to settle.
var errNoDockerStore = errors.New("this session has no Docker image store")

// awaitDockerReady opens the Docker store's settlement and waits for the guest
// to prove it quiesced, returning the ready attachment with the session still
// locked, which the caller unlocks, or errNoDockerStore when the session has
// none. Returning it locked is what keeps the whole settlement inside the
// window: a lock taken again afterwards could wait behind another request.
func (s *CacheService) awaitDockerReady(
	ctx context.Context, session *cacheSession,
) (*cacheAttachment, error) {
	// THE WHOLE WAIT IS INSIDE THE SETTLE WINDOW, every wait for the session
	// lock included: a replacement request holds that lock through its
	// acquisition and attach, and the job's teardown waits on this.
	settleCtx, cancelSettle := context.WithTimeout(ctx, dockerSettleWait)
	defer cancelSettle()
	notReady := errors.New("docker image store did not become ready before teardown")

	if err := lockCacheSession(settleCtx, session); err != nil {
		if ctx.Err() == nil {
			return nil, notReady
		}

		return nil, err
	}
	opened := session.slots[0]
	if opened == nil || !opened.Docker || opened.Unmounted {
		session.mu.Unlock()

		return nil, errNoDockerStore
	}
	if !opened.Settling {
		opened.Settling = true
		opened.Ready = false
		opened.Volume.Filesystem = storecontract.Filesystem{}
		if err := s.persistSession(session); err != nil {
			session.mu.Unlock()

			return nil, fmt.Errorf("open Docker image-store settlement: %w", err)
		}
	}
	session.mu.Unlock()

	for {
		if err := lockCacheSession(settleCtx, session); err != nil {
			if ctx.Err() == nil {
				return nil, notReady
			}

			return nil, err
		}
		// THE STORE THIS SETTLEMENT OPENED, OR NONE. A guest can discard it and
		// ask for another while this waits, and the replacement, mounted or not,
		// was never opened for settlement, so no readiness for it can arrive.
		attachment := session.slots[0]
		if attachment != opened {
			session.mu.Unlock()

			return nil, errNoDockerStore
		}
		if attachment.Ready {
			return attachment, nil
		}
		session.mu.Unlock()

		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case <-settleCtx.Done():
			timer.Stop()
			// A CALLER THAT GAVE UP IS NOT A WINDOW THAT RAN OUT: the caller's
			// end ends the settle window too, and says more.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			return nil, notReady
		case <-timer.C:
		}
	}
}

// publishDocker consumes a ready attachment while its session is locked.
func (s *CacheService) publishDocker(
	ctx context.Context,
	session *cacheSession,
	attachment *cacheAttachment,
) error {
	if attachment.refused() {
		return refusalOf(attachment)
	}
	if err := s.attacher.DetachVolume(ctx, session.instance, 0, s.detachDevice(ctx, attachment.Volume)); err != nil {
		if writesLost(err) {
			return s.noteWritesLost(session, &attachment.WritesLost, attachment.Volume.Handle, err)
		}

		return fmt.Errorf("detach Docker image store: %w", err)
	}

	lease, fence, err := s.acquireWriter(ctx, attachment, session.instance)
	if err != nil {
		return fmt.Errorf("acquire Docker image-store writer: %w", err)
	}
	if _, step, err := s.publishAcquired(ctx, session, 0, attachment, lease, fence); err != nil {
		return fmt.Errorf("%s Docker image store: %w", step, err)
	}

	return nil
}

func validCacheArchitecture(architecture string) bool {
	if architecture == "" || len(architecture) > 64 {
		return false
	}
	for i, character := range []byte(architecture) {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' || i > 0 && (character == '.' || character == '_' || character == '-') {
			continue
		}

		return false
	}

	return true
}

func (s *CacheService) authenticate(r *http.Request) (*cacheSession, bool) {
	value := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(value, "Bearer ")
	if !ok || token == "" || strings.ContainsAny(token, " ,\t\r\n") {
		return nil, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.byToken[token]

	return session, ok
}

type attachCacheRequest struct {
	Key         string `json:"key"`
	SizeBytes   int64  `json:"size_bytes"`
	Publication string `json:"publication,omitempty"`
	// Architecture scopes a default-branch sticky disk by the guest's
	// architecture; an older action sends none.
	Architecture string `json:"architecture,omitempty"`
}

func (s *CacheService) attach(w http.ResponseWriter, r *http.Request, session *cacheSession) {
	ctx, cancel := context.WithTimeout(r.Context(), cacheWorkLimit)
	defer cancel()

	var request attachCacheRequest
	if err := decodeCacheRequest(r.Body, &request); err != nil {
		http.Error(w, "invalid cache request", http.StatusBadRequest)

		return
	}

	// REFUSED HERE RATHER THAN BY THE STORE, whose refusal would count against it.
	if strings.TrimSpace(request.Key) == "" || strings.TrimSpace(request.Key) != request.Key ||
		len(request.Key) > cacheKeyLimit || strings.ContainsRune(request.Key, 0) ||
		strings.HasPrefix(request.Key, dockerStoreKey) ||
		strings.HasPrefix(request.Key, actionsStorePrefix) || request.SizeBytes <= 0 ||
		request.SizeBytes > cacheVolumeLimit {
		http.Error(w, "cache key or size is outside the allowed range", http.StatusBadRequest)

		return
	}
	if request.Publication == "" {
		request.Publication = publicationCAS
	}
	if request.Publication != publicationCAS && request.Publication != publicationLWW {
		http.Error(w, "unknown cache publication policy", http.StatusBadRequest)

		return
	}
	if request.Architecture != "" && !validCacheArchitecture(request.Architecture) {
		http.Error(w, "invalid sticky-disk architecture", http.StatusBadRequest)

		return
	}

	if err := lockCacheSession(ctx, session); err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	defer session.mu.Unlock()
	if session.closed {
		http.Error(w, "cache session has ended", http.StatusGone)

		return
	}

	slot := -1
	for i := range session.slots {
		if session.slots[i] == nil {
			slot = i

			break
		}
	}

	if slot < 0 {
		http.Error(w, "this job already attached five cache volumes", http.StatusConflict)

		return
	}
	setting := sessionSetting(session, config.CacheSticky)
	if !setting.Enabled {
		http.Error(w, "sticky disks are off for this job", http.StatusForbidden)

		return
	}
	// AN UNREADABLE SWITCH IS REFUSED AS AN OFF ONE IS; only what is recorded
	// differs.
	if answer := s.sessionServingPolicy(ctx, session, config.CacheSticky); answer != policyAllowed {
		noteRefused(session, config.CacheSticky, answer)
		http.Error(w, "sticky disks are off for this job", http.StatusForbidden)

		return
	}
	if ceiling := volumeCeiling(setting); request.SizeBytes > ceiling {
		request.SizeBytes = ceiling
	}

	key := s.cacheKeyFor(session, config.CacheSticky, request.Architecture, request.Key)
	ceiling, size := volumeCeiling(setting), request.SizeBytes
	volume, cold, err := s.acquireVolume(ctx, session, cacheWorkLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			return s.cloneOrCreate(acquireCtx, session.instance, key, ceiling, size)
		})
	if errors.Is(err, errStoreOpen) {
		noteBuildCache(session, config.CacheSticky, alloc.BuildCacheBypassed)
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	if err != nil {
		noteBuildCache(session, config.CacheSticky, alloc.BuildCacheUnavailable)
		s.log.Warn("cache volume is unavailable; the job can continue cold",
			"instance", session.instance, "error", err)
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	session.slots[slot] = &cacheAttachment{Volume: volume, Publication: request.Publication}
	if err := s.persistSession(session); err != nil {
		discardErr := s.store.Discard(ctx, volume)
		var retryErr error
		if discardErr == nil {
			session.slots[slot] = nil
		} else {
			// Keep the handle in memory and make a second durable attempt. An
			// unmounted backend orphan is also visible to eviction, but that is a
			// backstop rather than custody.
			retryErr = s.persistSession(session)
		}
		s.log.Warn("cache attachment custody could not be made durable; the job can continue cold",
			"instance", session.instance, "error", errors.Join(err, discardErr, retryErr))
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}

	// DURABLE BEFORE ATTACH. A provider call can succeed and lose its response;
	// if the process dies in that window, this record is the only fact that lets
	// restart cleanup find the mapped device and its storage handle.
	if err := s.attacher.AttachVolume(ctx, session.instance, slot, volume.Device); err != nil {
		detachErr := s.attacher.DetachVolume(ctx, session.instance, slot, s.detachDevice(ctx, volume))
		lost := writesLost(detachErr)
		if lost {
			// DETACHED, and what it lost is discarded here; marked first all the same,
			// since the discard can fail and leave the volume in the slot.
			if recorded := session.slots[slot]; recorded != nil {
				s.markWritesLost(session, &recorded.WritesLost, volume.Handle, detachErr)
			}
			detachErr = nil
		}
		var discardErr, clearErr error
		if detachErr == nil {
			discardErr = s.store.Discard(ctx, volume)
			if discardErr == nil {
				session.slots[slot] = nil
				clearErr = s.persistSession(session)
				if clearErr != nil {
					session.slots[slot] = &cacheAttachment{
						Volume: volume, Publication: request.Publication, WritesLost: lost,
					}
				}
			}
		}
		s.log.Warn("cache volume could not be attached; the job can continue cold",
			"instance", session.instance,
			"error", errors.Join(err, detachErr, discardErr, clearErr))
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	guestDevice := guestVolumeDevice(slot)
	if locator, ok := s.attacher.(provider.GuestVolumeLocator); ok {
		guestDevice = locator.GuestVolumeDevice(slot, volume.Device)
	}
	if cold {
		noteBuildCache(session, config.CacheSticky, alloc.BuildCacheCold)
	} else {
		noteBuildCache(session, config.CacheSticky, alloc.BuildCacheWarm)
	}
	writeCacheJSON(w, http.StatusCreated, map[string]any{
		"slot": slot, "device": guestDevice, "generation": volume.Generation, "cold": cold,
	})
}

func (s *CacheService) commit(w http.ResponseWriter, r *http.Request, session *cacheSession) {
	slot, ok := cacheSlot(r.URL.Path, "/commit")
	if !ok {
		http.NotFound(w, r)

		return
	}

	// Storage cleanup deliberately survives cancellation for at most
	// cacheCleanupMargin, so work stops early enough for the whole handler to stay
	// inside cacheHandlerLimit and the action's client deadline.
	ctx, cancel := context.WithTimeout(r.Context(), cacheWorkLimit)
	defer cancel()
	if err := lockCacheSession(ctx, session); err != nil {
		s.nonFatalCommit(w, session, "wait for session", err)

		return
	}
	defer session.mu.Unlock()
	if session.closed {
		http.Error(w, "cache session has ended", http.StatusGone)

		return
	}

	attachment := session.slots[slot]
	if attachment == nil {
		http.Error(w, "cache slot is not attached", http.StatusNotFound)

		return
	}
	if attachment.Docker {
		http.Error(w, "Docker image stores settle from GitHub's completed-job result", http.StatusForbidden)

		return
	}
	var request struct {
		Filesystem storecontract.Filesystem `json:"filesystem"`
	}
	if r.Body != http.NoBody {
		if err := decodeCacheRequest(r.Body, &request); err != nil {
			http.Error(w, "invalid cache commit", http.StatusBadRequest)

			return
		}
		attachment.Volume.Filesystem = request.Filesystem
	}

	// WHAT LOST WRITES IS NEVER PUBLISHED OR DEFERRED, and a commit asked again is
	// told so: the clone stays in the session's custody, and its cleanup discards it.
	lostWrites := func() {
		writeCacheJSON(w, http.StatusOK, map[string]any{"published": false, "reason": refusalOf(attachment).Error()})
	}
	if attachment.refused() {
		lostWrites()

		return
	}
	if err := s.attacher.DetachVolume(ctx, session.instance, slot,
		s.detachDevice(ctx, attachment.Volume)); err != nil {
		if writesLost(err) {
			s.markWritesLost(session, &attachment.WritesLost, attachment.Volume.Handle, err)
			lostWrites()

			return
		}
		s.nonFatalCommit(w, session, "detach", err)

		return
	}

	// A DEFAULT-BRANCH DISK WAITS FOR ITS JOB'S COMPLETION, whoever the pool
	// trusts: the node cannot yet tell which ref this job runs for, and the
	// completion's authority is what says. The guest's filesystem proof is kept
	// and the clone stays unpublished until then; unauthorised, it is discarded
	// when the session ends.
	if sessionPolicy(session) == config.CachePublishDefaultBranch {
		attachment.Deferred, attachment.Ready = true, attachment.Volume.Filesystem.Valid() == nil
		if err := s.persistSession(session); err != nil {
			s.nonFatalCommit(w, session, "record deferred write", err)

			return
		}
		writeCacheJSON(w, http.StatusOK, map[string]any{
			"published": false, "pending": attachment.Ready, "reason": "awaiting the job's result",
		})

		return
	}

	// THE CLONE STAYS IN THE SESSION'S CUSTODY for its cleanup, and the generation
	// this job started from stays published.
	storeNotAsked := func() {
		writeCacheJSON(w, http.StatusOK, map[string]any{
			"published": false, "reason": "the site's store is not answering",
		})
	}

	if session.trust != provider.TrustTrusted || sessionPolicy(session) == config.CachePublishOff {
		// NOT WAITED ON WITH THE JOB WAITING BEHIND IT, and no trial: a discard settles
		// nothing.
		if !s.breaker.allow() {
			storeNotAsked()

			return
		}
		reason := "untrusted"
		if session.trust == provider.TrustTrusted {
			reason = "publication is off"
		}
		if err := s.store.Discard(ctx, attachment.Volume); err != nil {
			s.nonFatalCommit(w, session, "discard unpublished write", err)

			return
		}

		session.slots[slot] = nil
		if err := s.persistSession(session); err != nil {
			s.nonFatalCommit(w, session, "record discarded write", err)

			return
		}
		writeCacheJSON(w, http.StatusOK, map[string]any{"published": false, "reason": reason})

		return
	}

	// A PUBLICATION ASKS THE KILL SWITCH NOW: the disk may have been attached by
	// a remembered answer while the plane was down. The clone stays in the
	// session's custody for its cleanup, as when the store is not answering.
	refused := func() {
		writeCacheJSON(w, http.StatusOK, map[string]any{
			"published": false, "reason": errPublicationRefused.Error(),
		})
	}
	if !s.sessionKindAllowed(ctx, session, config.CacheSticky) {
		refused()

		return
	}

	if !s.breaker.admit() {
		storeNotAsked()

		return
	}

	lease, fence, err := s.acquireWriter(ctx, attachment, session.instance)
	if err != nil {
		s.nonFatalCommit(w, session, "acquire writer", err)

		return
	}

	candidate, step, err := s.publishAcquired(ctx, session, slot, attachment, lease, fence)
	// AND A GENERATION THERE: a pointer that is gone is the store's word that the key
	// holds nothing, which is no generation for cas to keep.
	if moved, ok := errors.AsType[*storecontract.PointerMovedError](err); ok && moved.Current != "" &&
		step == stepPublish && attachment.Publication == publicationCAS {
		// A CAS LOSS IS AN ANSWER, NOT AN OUTAGE: the key holds a generation this disk
		// was not cloned from, and cas keeps it. Said by name, because "cache
		// unavailable" sends an operator looking for a fault that is not there; and
		// only on the store's own word, decided under its lock, that the pointer is
		// not the clone's, because every other conflict (this writer's authority
		// lost, a store that could not get its write through) is an outage.
		s.log.Info("a sticky-disk update was superseded; cas keeps the generation published since its clone",
			"instance", session.instance, "key", attachment.Volume.Key, "current", moved.Current,
			"cloned_from", moved.Expected, "error", err)
		writeCacheJSON(w, http.StatusOK, map[string]any{
			"published": false, "reason": supersededReason,
		})

		return
	}
	if errors.Is(err, errPublicationRefused) {
		refused()

		return
	}
	if err != nil {
		s.nonFatalCommit(w, session, commitOperation(step), err)

		return
	}

	writeCacheJSON(w, http.StatusOK, map[string]any{
		"published": true, "generation": candidate.Generation,
	})
}

// supersededReason is what a cas commit answers when the store says the key's pointer
// is not the generation this disk was cloned from: another job published it since, or
// the disk started cold beside one too large to clone.
const supersededReason = "superseded: the key holds a generation this disk was not cloned from, and cas keeps it"

// errPublicationRefused is a Docker image store or sticky disk publication the
// kill switch did not allow, as the plane answered at that moment.
var errPublicationRefused = errors.New("the cache kill switch did not allow publishing it")

// publishStep names the step of publishAcquired that failed, for the caller's
// own diagnostic.
type publishStep string

const (
	stepSnapshot       publishStep = "snapshot"
	stepRecordConsumed publishStep = "record consumed"
	stepPublish        publishStep = "publish"
)

func commitOperation(step publishStep) string {
	if step == stepRecordConsumed {
		return "record consumed cache clone"
	}

	return string(step)
}

// publishAcquired runs everything between a writer acquisition and the pointer
// advance, and gives the writer back on any failure: left standing, the lease
// holds the key for its whole lifetime and every other writer of the key waits
// it out. The consumed slot is cleared here because Snapshot consumes the
// writable clone: whatever publication does next, the slot no longer owns a
// mapped volume and cleanup must not try to unmap it.
func (s *CacheService) publishAcquired(
	ctx context.Context,
	session *cacheSession,
	slot int,
	attachment *cacheAttachment,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
) (storecontract.Candidate, publishStep, error) {
	if attachment.refused() {
		return storecontract.Candidate{}, stepSnapshot, errors.Join(refusalOf(attachment), s.releaseWriter(ctx, lease, fence))
	}
	// NAMED ON THE SESSION BEFORE IT IS MADE, and held there once the slot is cleared,
	// until it is published or given back (#1523).
	persist := func() error { return s.persistSession(session) }
	held := holdCandidate(session, attachment.Volume.Key)
	candidate, err := s.snapshotNamed(ctx, session, attachment.Volume, &held.Name, &held.Unsettled)
	s.countedPublication(session.instance, "a cache snapshot", err)
	if writesLost(err) {
		err = s.noteWritesLost(session, &attachment.WritesLost, attachment.Volume.Handle, err)
	}
	// A FAILED SNAPSHOT'S CANDIDATE was removed by its own cleanup, or is the session's
	// cleanup's to give back, after every writer is released: never on this request.
	if err != nil {
		return storecontract.Candidate{}, stepSnapshot, errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}
	session.slots[slot] = nil
	if err := s.persistSession(session); err != nil {
		return storecontract.Candidate{}, stepRecordConsumed,
			errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}
	was, err := unsettle(&held.Unsettled, persist)
	if err != nil {
		return storecontract.Candidate{}, stepRecordConsumed, errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}
	// ASKED AGAIN IMMEDIATELY BEFORE THE POINTER MOVES, after the writer's wait,
	// which a last-write-wins publication can spend minutes in, and the snapshot:
	// a block set meanwhile stops it.
	err = s.publish(ctx, attachment, candidate, lease, fence, func() bool {
		return s.sessionKindAllowed(ctx, session, attachmentKind(attachment))
	})
	settle(&held.Unsettled, was, err)
	if !errors.Is(err, errPublicationRefused) {
		s.countedPublish(session.instance, err)
	}
	// A REFUSAL'S OR A SUPERSEDED CAS COMMIT'S CANDIDATE, which nothing wrote, stays held
	// for the session's cleanup to give back after every writer is released, never on this
	// request; one whose answer was lost stays held unsettled, for the store's eviction
	// once the session ends.
	if err != nil {
		return storecontract.Candidate{}, stepPublish, errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}
	s.forgetCandidate(session, held)

	return candidate, "", nil
}

// releaseWriter runs on a failure path, so it must not inherit the failure: a
// commit whose budget expired still owes the key back, bounded by the margin
// the handler reserves for storage cleanup.
func (s *CacheService) releaseWriter(
	ctx context.Context,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheCleanupMargin)
	defer cancel()
	if err := s.store.ReleaseWriter(ctx, lease, fence); err != nil {
		return fmt.Errorf("release cache writer: %w", err)
	}

	return nil
}

func lockCacheSession(ctx context.Context, session *cacheSession) error {
	return lockCacheMutex(ctx, &session.mu)
}

func lockCacheMutex(ctx context.Context, mutex interface{ TryLock() bool }) error {
	return pollCacheLock(ctx, mutex.TryLock)
}

// pollCacheLock takes a lock through try until ctx ends.
func pollCacheLock(ctx context.Context, try func() bool) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	for !try() {
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}

	return nil
}

// acquireWriter takes the key's writer. A last-write-wins publication waits
// for a live holder instead of failing; the wait is a doubling back-off capped
// at cacheWriterWaitCap and never longer than the holder's remaining lease —
// a poll bounded by the expiry rather than one sleep to it, because a holder
// whose publication fails gives the lease back early. It is announced once per
// lease it waits on — a holder that re-acquires has a new deadline, and the
// deadline is the point of the announcement — so a settlement that lasts
// minutes does not read as a hang.
func (s *CacheService) acquireWriter(
	ctx context.Context,
	attachment *cacheAttachment,
	holder string,
) (storecontract.WriterLease, storecontract.FencingToken, error) {
	key := attachment.Volume.Key
	started := s.now()
	delay := cacheWriterWaitFloor
	var announced *storecontract.WriterHeldError
	contended := false
	for attempt := 0; ; attempt++ {
		lease, fence, err := s.store.AcquireWriter(ctx, key, holder, cacheWriterTTL)
		s.countedPublication(holder, "a cache writer", err)
		if err == nil && attempt > 0 {
			s.log.Info("acquired the cache writer after waiting",
				"instance", holder, "key", key,
				"waited", s.now().Sub(started).Round(time.Millisecond))
		}
		if err == nil || attachment.Publication != publicationLWW ||
			!errors.Is(err, storecontract.ErrConflict) {
			return lease, fence, err
		}

		pause := delay
		if held, ok := errors.AsType[*storecontract.WriterHeldError](err); ok {
			if announced == nil || announced.Holder != held.Holder ||
				!announced.Expires.Equal(held.Expires) {
				s.log.Info("waiting for another writer of this cache key to finish or for its lease to end",
					"instance", holder, "key", key, "held_by", held.Holder,
					"until", held.Expires.UTC().Format(time.RFC3339),
					"remaining", held.Expires.Sub(s.now()).Round(time.Second))
				announced = held
			}
			// Past the expiry the store still refused, which is its clock against
			// this one; the schedule carries on rather than spinning.
			if remaining := held.Expires.Sub(s.now()); remaining > 0 && remaining < pause {
				pause = remaining
			}
		} else if !contended {
			s.log.Info("waiting to retry a contended cache writer acquisition",
				"instance", holder, "key", key, "error", err)
			contended = true
		}
		if err := s.wait(ctx, pause); err != nil {
			return storecontract.WriterLease{}, 0, err
		}
		delay = min(delay*2, cacheWriterWaitCap)
	}
}

// sleepFor is the default CacheService.wait: one timer, stopped on cancellation.
func sleepFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()

		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// publish moves an attachment's pointer to candidate. allowed asks the kill
// switch immediately before each attempt, the first and a last-write-wins
// rebase after its lookup, and a refusal is errPublicationRefused, which asked
// the store nothing and is never counted as the store's failure.
func (s *CacheService) publish(
	ctx context.Context,
	attachment *cacheAttachment,
	candidate storecontract.Candidate,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
	allowed func() bool,
) error {
	if !allowed() {
		return errPublicationRefused
	}
	err := s.store.PublishCAS(ctx, attachment.Volume.Key, attachment.Volume.Generation,
		candidate, lease, fence)
	if attachment.Publication != publicationLWW || !errors.Is(err, storecontract.ErrConflict) {
		return err
	}

	current, currentErr := s.store.Current(ctx, attachment.Volume.Key)
	if currentErr != nil {
		return errors.Join(err, currentErr)
	}
	if !allowed() {
		return errPublicationRefused
	}

	return s.store.PublishCAS(ctx, attachment.Volume.Key, current, candidate, lease, fence)
}

func (s *CacheService) discard(w http.ResponseWriter, r *http.Request, session *cacheSession) {
	slot, ok := cacheSlot(r.URL.Path, "/discard")
	if !ok {
		http.NotFound(w, r)

		return
	}

	// BOUNDED INSIDE THE GUEST'S OWN WAIT: the detach writes the volume back first, on
	// this request's time, with the session locked, and a guest that gave up first
	// would never hear what came of it.
	ctx, cancel := context.WithTimeout(r.Context(), cacheDiscardLimit)
	defer cancel()
	if err := lockCacheSession(ctx, session); err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)

		return
	}
	defer session.mu.Unlock()
	if session.closed {
		http.Error(w, "cache session has ended", http.StatusGone)

		return
	}

	attachment := session.slots[slot]
	if attachment == nil {
		http.Error(w, "cache slot is not attached", http.StatusNotFound)

		return
	}
	// A STORE WHOSE ATTACH NEVER SUCCEEDED IS NOT THE GUEST'S TO DISCARD: a
	// detach now would race an attach EC2 may still complete, on evidence that
	// proves nothing. The session's cleanup takes it once the compute is gone.
	if attachment.Unmounted {
		http.Error(w, "this Docker image store was never mounted; it is discarded once the compute is gone",
			http.StatusConflict)

		return
	}

	// NOTHING PUBLISHES WHAT THE GUEST DISCARDED, recorded before anything else: a
	// detach that fails can have heard of lost writes it keeps for the slot's next
	// detach, a deferred publication snapshots the volume after the compute is gone,
	// with no detach to be told them, and a discard the breaker turns away below is
	// still the guest's word.
	attachment.Discarded = true
	if err := s.persistSession(session); err != nil {
		s.nonFatalCommit(w, session, "record the discard", err)

		return
	}

	// THE SESSION'S CLEANUP TAKES IT LATER, off the job's path, rather than this request
	// waiting on a store that has stopped answering.
	if !s.breaker.allow() {
		writeCacheJSON(w, http.StatusOK, map[string]any{
			"discarded": false, "reason": "the site's store is not answering",
		})

		return
	}

	// THE DETACH ON PART OF THE TIME, so its write-back cannot spend what the store's
	// discard needs (Ceph's unmap takes up to a minute of its own, whatever its caller).
	detachCtx, cancelDetach := context.WithTimeout(ctx, cacheDiscardDetachLimit)
	err := s.attacher.DetachVolume(detachCtx, session.instance, slot, s.detachDevice(detachCtx, attachment.Volume))
	cancelDetach()
	// A DETACH THAT LOST WRITES DETACHED, and what it lost is being discarded; marked
	// first all the same, since the discard can fail and leave the volume for a commit.
	if writesLost(err) {
		s.markWritesLost(session, &attachment.WritesLost, attachment.Volume.Handle, err)
		err = nil
	}
	if err != nil {
		s.nonFatalCommit(w, session, "detach discarded volume", err)

		return
	}
	if err := s.store.Discard(ctx, attachment.Volume); err != nil {
		s.nonFatalCommit(w, session, "discard rejected volume", err)

		return
	}

	session.slots[slot] = nil
	if err := s.persistSession(session); err != nil {
		s.nonFatalCommit(w, session, "record discarded volume", err)

		return
	}
	writeCacheJSON(w, http.StatusOK, map[string]any{"discarded": true})
}

func cacheSlot(path, suffix string) (int, bool) {
	middle := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/volumes/"), suffix)
	if middle == "" || strings.Contains(middle, "/") {
		return 0, false
	}

	slot, err := strconv.Atoi(middle)

	return slot, err == nil && slot >= 0 && slot < provider.MaxVolumes
}

func (s *CacheService) nonFatalCommit(
	w http.ResponseWriter,
	session *cacheSession,
	operation string,
	err error,
) {
	s.log.Warn("cache commit failed; the job result is unchanged",
		"instance", session.instance, "operation", operation, "error", err)
	writeCacheJSON(w, http.StatusOK, map[string]any{"published": false, "reason": "cache unavailable"})
}

func decodeCacheRequest(body io.ReadCloser, into any) error {
	defer body.Close()

	decoder := json.NewDecoder(io.LimitReader(body, cacheRequestLimit+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}

	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request carries more than one json value")
	}

	return nil
}

func writeCacheJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(value); err != nil {
		return
	}
}

func guestVolumeDevice(slot int) string {
	return "/dev/vd" + string(rune('b'+slot))
}
