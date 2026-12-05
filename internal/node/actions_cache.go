package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

const (
	actionsCreatePath   = "/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry"
	actionsFinalizePath = "/twirp/github.actions.results.api.v1.CacheService/FinalizeCacheEntryUpload"
	actionsDownloadPath = "/twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL"
	actionsBlobPrefix   = "/_billet/actions-cache/"
	actionsStorePrefix  = "actions-cache/"
	actionsArchiveLimit = int64(10 << 30)
	actionsVolumeSize   = int64(22 << 30)
	actionsArchiveCount = 32
	actionsRequestLimit = 64 << 10
	actionsPolicyLimit  = 2 * time.Second
	actionsModeUpload   = "upload"
	actionsModeDownload = "download"
	actionsLocalHeader  = "X-Billet-Actions-Cache"
	actionsUserAgent    = "@actions/cache-"

	// INTENDED FOR BILLET'S LOOPBACK ADAPTER, AND NOT AN IDENTITY CREDENTIAL.
	// Any process in the guest can set it, exactly as any of them could already
	// send "@actions/cache-1.0" and be served locally. It grants nothing that
	// forging the user agent did not: what bounds both is the same boundary —
	// interception is refused on an untrusted pool, requires a static
	// cache_scope, and that scope's workflow must be one the tier allowlists, so
	// anything reaching either gate is a workflow this deployment vouched for.
	//
	// It exists because BuildKit cannot be told apart by user agent without
	// admitting every client that types "buildkit/", and because a plaintext
	// blob URL is only usable by a caller inside the guest the adapter serves.
	actionsClientHeader = "X-Billet-Cache-Client"
	actionsOriginHeader = "X-Billet-Cache-Origin"
	actionsClientLocal  = "billet-loopback"
	// actionsSingleBlock names the one block of an upload the client sent whole. A
	// block id spelled the same could only overwrite that job's own upload.
	actionsSingleBlock = "\x00whole"
)

type actionsArchive struct {
	// mu is held shared by a blob request and alone by whatever changes the
	// archive's file or its mount: a single-shot upload, the block list's commit,
	// the finalization and the session's cleanup. A block is its own file, so the
	// client's concurrent blocks are written side by side. Taken only through
	// lockShared and lockExclusive.
	mu sync.RWMutex `json:"-"`
	// exclusiveWaiting and sharedWaiting count who is waiting for mu.
	exclusiveWaiting atomic.Int32 `json:"-"`
	sharedWaiting    atomic.Int32 `json:"-"`

	ID        string               `json:"id"`
	Signature string               `json:"signature"`
	Mode      string               `json:"mode"`
	CacheKey  string               `json:"cache_key"`
	StoreKey  string               `json:"store_key"`
	Version   string               `json:"version"`
	Volume    storecontract.Volume `json:"volume"`
	Unmounted bool                 `json:"unmounted,omitempty"`
	// WritesLost says its filesystem's syncfs or its snapshot reported that writes
	// to it never reached its volume, which the kernel says once: no finalization
	// publishes it, and the session's cleanup discards it (writeslost.go).
	WritesLost bool `json:"writes_lost,omitempty"`
	// CandidateName is the candidate a finalization makes, written before its
	// Snapshot, which the receipt names once it is made; one that never became a
	// receipt's is given back by the session's cleanup (#1523): nothing publishes an
	// archive's candidate before its receipt, so none is ever unsettled.
	CandidateName string `json:"candidate_name,omitempty"`
	// Upload names this reservation's blocks, and Object the archive a download
	// reads, on a store that keeps whole objects (actions_objects.go). Neither has a
	// volume.
	Upload string                 `json:"upload,omitempty"`
	Object *storecontract.Archive `json:"object,omitempty"`
	// committed is the block list the client committed, in memory: it is written
	// under this archive's lock and the record under the session's.
	committed atomic.Pointer[[]string] `json:"-"`
	// lost says this process could not mount the archive's volume again after a
	// restart (RestoreMounts); it is served and finalized as if absent. Never
	// recorded.
	lost bool
}

// lockExclusive takes the archive alone. AN EXCLUSIVE WAITER ADMITS NO NEW
// SHARED HOLDER: a lock taken by polling announces no waiting writer, so blocks
// arriving one after another would otherwise keep a commit, a finalization or a
// cleanup out until its request expired.
func (a *actionsArchive) lockExclusive(ctx context.Context) error {
	a.exclusiveWaiting.Add(1)
	defer a.exclusiveWaiting.Add(-1)

	return lockCacheMutex(ctx, &a.mu)
}

// lockShared takes the archive beside the other blob requests, once nothing
// waits to hold it alone.
func (a *actionsArchive) lockShared(ctx context.Context) error {
	a.sharedWaiting.Add(1)
	defer a.sharedWaiting.Add(-1)

	return pollCacheLock(ctx, func() bool { return a.exclusiveWaiting.Load() == 0 && a.mu.TryRLock() })
}

// errActionsArchiveLost is a blob request for an archive this process could not
// mount again after a restart: billet's own failure, not an unknown archive.
var errActionsArchiveLost = errors.New("the Actions cache archive could not be mounted again after a restart")

// errActionsPolicyUnreadable is a blob request on a URL billet signed whose
// cache policy or job authority could not be read.
var errActionsPolicyUnreadable = errors.New("the Actions cache policy for this archive could not be read")

// errActionsBodyCut is the guest's request body ending or failing before it was
// whole: the client's doing, or its network's, never billet's storage.
var errActionsBodyCut = errors.New("the guest's request body was cut short")

// actionsGuestBody marks a failure reading the guest's request body as the
// guest's.
type actionsGuestBody struct{ io.Reader }

func (b actionsGuestBody) Read(buffer []byte) (int, error) {
	count, err := b.Reader.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("%w: %w", errActionsBodyCut, err)
	}

	return count, err
}

type actionsReceipt struct {
	ID        string                     `json:"id"`
	CacheKey  string                     `json:"cache_key"`
	StoreKey  string                     `json:"store_key"`
	Version   string                     `json:"version"`
	Candidate storecontract.Candidate    `json:"candidate"`
	Lease     storecontract.WriterLease  `json:"lease"`
	Fence     storecontract.FencingToken `json:"fence"`
	EntryID   string                     `json:"entry_id"`
	Size      int64                      `json:"size_bytes"`
	Complete  bool                       `json:"complete,omitempty"`
	OK        bool                       `json:"ok,omitempty"`
	// Unsettled says a PublishCAS of the candidate may have landed and not been
	// answered: written before each call and cleared by an answer that says it did not
	// land, so the session's cleanup gives back only a candidate no publication of
	// which is still unsettled (#1523).
	Unsettled bool `json:"unsettled,omitempty"`
	// CandidateGone says the session's cleanup gave the candidate back. Settles says
	// this receipt keeps Unsettled, which a receipt an older release wrote does not: one
	// without it may have been inside a PublishCAS when its process ended, so the node
	// never gives its candidate back, and the store's eviction does once no session
	// names it.
	CandidateGone bool `json:"candidate_gone,omitempty"`
	Settles       bool `json:"settles,omitempty"`
	// Upload and Blocks are what a commit publishes on a store that keeps whole
	// objects, whose receipts have no candidate, lease or fence.
	Upload string   `json:"upload,omitempty"`
	Blocks []string `json:"blocks,omitempty"`
	// commit lets one commit of this receipt run at a time, made under session.mu.
	commit *sync.Mutex
}

func (r *actionsReceipt) valid() error {
	if r.Upload != "" {
		return r.validObject()
	}
	rawID, idErr := hex.DecodeString(r.ID)
	entryID, err := strconv.ParseInt(r.EntryID, 10, 64)
	if idErr != nil || len(rawID) != 32 || r.ID != actionsReceiptID(r.CacheKey, r.Version) ||
		!validActionsCacheField(r.CacheKey) ||
		!validActionsCacheField(r.Version) || strings.TrimSpace(r.StoreKey) == "" ||
		r.Candidate.Key != r.StoreKey || r.Candidate.Generation == "" ||
		r.Candidate.Handle == "" || r.Candidate.Filesystem.Valid() != nil ||
		r.Lease.Key != r.StoreKey || r.Lease.ID == "" || r.Fence == 0 || err != nil || entryID <= 0 ||
		r.Size < 0 || r.Size > actionsArchiveLimit || r.OK && !r.Complete {
		return errors.New("invalid finalization receipt")
	}

	return nil
}

func (a *actionsArchive) valid() error {
	for name, value := range map[string]string{"id": a.ID, "signature": a.Signature} {
		raw, err := hex.DecodeString(value)
		if err != nil || len(raw) != 32 {
			return fmt.Errorf("invalid %s", name)
		}
	}
	if a.Mode != actionsModeUpload && a.Mode != actionsModeDownload {
		return errors.New("invalid mode")
	}
	if !validActionsCacheField(a.CacheKey) || !validActionsCacheField(a.Version) ||
		strings.TrimSpace(a.StoreKey) == "" {
		return errors.New("invalid cache identity or volume")
	}
	if a.objectBacked() {
		if (a.Mode == actionsModeUpload) != (a.Upload != "") ||
			(a.Mode == actionsModeDownload) != (a.Object != nil) ||
			a.Object != nil && a.Object.Key != a.StoreKey {
			return errors.New("invalid cache identity or object")
		}

		return nil
	}
	if a.Volume.Key != a.StoreKey || a.Volume.Handle == "" || a.Volume.Device == "" {
		return errors.New("invalid cache identity or volume")
	}
	if a.Mode == actionsModeDownload && a.Volume.Generation == "" {
		return errors.New("download has no generation")
	}
	if a.Mode == actionsModeDownload && a.Unmounted {
		return errors.New("download is marked unmounted")
	}

	return nil
}

func (s *CacheService) actionsMountPath(session *cacheSession, archive *actionsArchive) string {
	return filepath.Join(s.rootState, "actions-cache-volumes", session.pathID, archive.ID)
}

func (s *CacheService) actionsArchivePath(session *cacheSession, archive *actionsArchive) string {
	return filepath.Join(s.actionsMountPath(session, archive), "archive")
}

func (s *CacheService) actionsStagingPath(
	session *cacheSession,
	archive *actionsArchive,
) string {
	return filepath.Join(s.actionsMountPath(session, archive), "staging")
}

func (s *CacheService) actionsBlockPath(
	session *cacheSession,
	archive *actionsArchive,
	blockID string,
) string {
	digest := sha256.Sum256([]byte(blockID))

	return filepath.Join(s.actionsStagingPath(session, archive), "blocks",
		hex.EncodeToString(digest[:]))
}

func actionsReceiptID(key, version string) string {
	digest := sha256.Sum256([]byte(key + "\x00" + version))

	return hex.EncodeToString(digest[:])
}

func (s *CacheService) actionsResponse(
	req *http.Request,
	session *cacheSession,
) (*http.Response, bool, error) {
	// A CacheService call is what the observation is about. The blob legs that
	// follow a served call, and everything on the artifact side, are not. Only
	// the dispositions decided HERE are recorded here; a call that goes to a
	// handler is recorded by the proxy, once the handler has answered.
	cacheCall := actionsCacheCall(req)

	if !actionsLocalRequest(req) {
		if cacheCall {
			s.observeActions(req.Context(), session, alloc.ActionsCacheSpliced)
		}

		return nil, false, nil
	}

	keys, disposition := s.actionsKeysForCall(req.Context(), session, authorityCall{
		runHint: actionsRunHint(req), write: req.URL.Path == actionsCreatePath,
	})
	if disposition != "" {
		if cacheCall {
			s.observeActions(req.Context(), session, disposition)
		}
		// A BLOB URL BILLET SIGNED IS BILLET'S TO ANSWER, and GitHub knows nothing
		// of it: a policy or an authority that could not be read for one is a
		// local failure, not a splice (#694). The kill switch stays a refusal.
		if disposition == alloc.ActionsCacheSpliced && s.ownsActionsBlob(req, session) {
			return nil, true, errActionsPolicyUnreadable
		}

		return nil, false, nil
	}
	// A JOB THAT MAY NOT WRITE ITS OWN REF RESERVES NOTHING HERE: its save goes to
	// GitHub, which applies its own rule to the same job.
	if req.URL.Path == actionsCreatePath && keys.write == nil {
		s.observeActions(req.Context(), session, alloc.ActionsCacheSpliced)

		return nil, false, nil
	}
	// A STORE THAT HAS STOPPED ANSWERING IS NOT ASKED. A lookup or a reservation goes to
	// GitHub, as one the store failed to answer does, without waiting for it to fail; on
	// probation it goes on, and its volume is admitted or not where it is asked for.
	// A finalize and a blob are bound to a volume only this node holds, so they fail
	// here, as one the store failed does: a blob's read or write waits in the kernel on
	// that volume, holding what its cleanup needs, and a save's failure is the client's
	// warning. A blob URL nobody signed fails the same, being no one else's to answer.
	switch req.URL.Path {
	case actionsCreatePath, actionsDownloadPath:
		if s.breaker.isOpen() {
			s.observeActions(req.Context(), session, alloc.ActionsCacheBypassed)

			return nil, false, nil
		}
	case actionsFinalizePath:
		if !s.breaker.admit() {
			return nil, true, errStoreOpen
		}
	default:
		if !s.breaker.allow() {
			return nil, true, errStoreOpen
		}
	}
	// A CALL THAT IS ANSWERED HERE IS NOT OBSERVED HERE. Whether the guest was
	// served is known only once the handler has answered, and a handler that
	// fails is retried through GitHub by the proxy, which is where the final
	// disposition is recorded.
	// Resolved once, from the request, and checked there: a signed URL must name
	// an origin this client can reach without TLS, and only the request says
	// which that is.
	origin := actionsLoopbackOrigin(req)

	switch req.URL.Path {
	case actionsCreatePath:
		response, err := s.createActionsCache(req.Context(), req.Body, session, origin, keys)
		return response, true, err
	case actionsFinalizePath:
		response, err := s.finalizeActionsCache(req.Context(), req.Body, session)
		return response, true, err
	case actionsDownloadPath:
		response, err := s.findActionsCache(req.Context(), req.Body, session, origin, keys)
		return response, true, err
	default:
		response, err := s.serveActionsBlob(req, session)
		return response, true, err
	}
}

// actionsCacheCall reports whether a request is one of the three CacheService
// calls billet serves, whoever sent it.
func actionsCacheCall(req *http.Request) bool {
	if req.URL.RawPath != "" {
		return false
	}

	switch req.URL.Path {
	case actionsCreatePath, actionsFinalizePath, actionsDownloadPath:
		return true
	default:
		return false
	}
}

// observeActions records what interception did for a CacheService call.
//
// TAKES THE SESSION LOCK ITSELF, briefly, outside the handlers' own hold of
// it: the observation is decided by then, and holding the lock across the
// report would hold it across a plane round trip inside every cache call.
//
// DETACHED FROM THE GUEST'S REQUEST, and bounded. The outcome is final at the
// moment this is called, and a guest that disconnected or ran out of time in
// that same instant is no reason to lose it; waiting on the request's context
// would drop the outcome and let settlement write `unused` over a call that
// was answered.
func (s *CacheService) observeActions(
	ctx context.Context, session *cacheSession, outcome alloc.ActionsCache,
) {
	// A FAILURE IS KEPT EVEN WHEN THE LOCK IS NOT HAD: the next write of the
	// record takes it up (absorbActionsFailure), so a renewal holding the lock
	// across storage cannot leave the job recorded as served.
	if outcome == alloc.ActionsCacheUnavailable {
		session.actionsFailed.Store(true)
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheReportLimit)
	defer cancel()

	if err := lockCacheSession(recordCtx, session); err != nil {
		s.log.Warn("could not record what the Actions cache did for a job; the session was "+
			"held for longer than the bound", "instance", session.instance, "error", err)

		return
	}
	defer session.mu.Unlock()

	s.observe(recordCtx, session, alloc.CacheObservation{ActionsCache: outcome})
}

func actionsLocalRequest(req *http.Request) bool {
	if req.URL.RawPath != "" {
		return false
	}
	if strings.HasPrefix(req.URL.Path, actionsBlobPrefix) {
		return true
	}

	switch req.URL.Path {
	case actionsCreatePath, actionsFinalizePath, actionsDownloadPath:
		return actionsTwirpRequest(req)
	default:
		return false
	}
}

func actionsTwirpRequest(req *http.Request) bool {
	if req.Method != http.MethodPost || req.URL.RawQuery != "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))

	if err != nil || mediaType != "application/json" {
		return false
	}

	// The official toolkit client by its user agent, or billet's own adapter by
	// the header it sets. A container-driver BuildKit is neither on its own: it
	// sends "buildkit/<version>" and is spliced upstream, which is why the
	// adapter has to speak for it.
	// A CALLER CLAIMING THE ADAPTER MUST BRING A USABLE ORIGIN. Admitted without
	// one, it is served locally and handed an https results-host URL it cannot
	// verify — the x509 failure this whole path exists to remove, arriving after
	// storage has already been allocated. Refusing admission instead splices it
	// upstream, which is what happens to such a client today.
	if req.Header.Get(actionsClientHeader) == actionsClientLocal {
		return actionsLoopbackOrigin(req) != ""
	}

	return strings.HasPrefix(req.UserAgent(), actionsUserAgent) &&
		len(req.UserAgent()) > len(actionsUserAgent)
}

// actionsLoopbackOrigin is the origin a signed blob URL must name for a client
// that reached billet through the guest's plaintext adapter.
//
// THE WHOLE POINT OF THE ADAPTER IS DEFEATED WITHOUT THIS. A locally served
// entry answers with a signed URL, and building that URL against the results
// host sends the client back over TLS to a certificate it does not trust — the
// x509 failure this path exists to remove, one leg later.
//
// The value comes from the client, so it is checked rather than believed: only
// a bare http origin on a loopback or private address is accepted. THE PRIVATE
// RANGE IS THERE FOR THE GUEST'S DOCKER GATEWAY: the adapter binds it so that a
// builder running in a container reaches the adapter with no `network=host`,
// and a signed URL naming that address is usable only inside the guest's own
// network, exactly as a loopback one is. A public address, a link-local one or
// a name is refused, because a URL naming any of those is a token carried
// somewhere billet does not serve.
func actionsLoopbackOrigin(req *http.Request) string {
	if req.Header.Get(actionsClientHeader) != actionsClientLocal {
		return ""
	}

	raw := req.Header.Get(actionsOriginHeader)
	if raw == "" {
		return ""
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return ""
	}

	host := u.Hostname()
	if host == "" {
		return ""
	}

	ip := net.ParseIP(host)
	if ip == nil || (!ip.IsLoopback() && !ip.IsPrivate()) {
		return ""
	}

	// An explicit port has to be one that can be dialled. "0", "99999" and ""
	// all survive url.Parse and all mint a URL the client cannot use.
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return ""
		}
	} else if strings.Contains(u.Host, ":") && !strings.HasSuffix(u.Host, "]") {
		return ""
	}

	return u.Scheme + "://" + u.Host
}

func decodeActionsRequest(body io.Reader, into any) error {
	limited := io.LimitReader(body, actionsRequestLimit+1)
	decoder := json.NewDecoder(limited)
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("request has trailing data")
	}

	return nil
}

func validActionsCacheField(value string) bool {
	return value != "" && len(value) <= cacheKeyLimit && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, "\x00\r\n")
}

func actionsScopeDigest(session *cacheSession) string {
	digest := sha256.Sum256([]byte(session.owner + "\x00" + session.repository + "\x00" +
		session.workflowRef))

	return hex.EncodeToString(digest[:])
}

func actionsVersionPrefix(session *cacheSession, version string) string {
	digest := sha256.Sum256([]byte(version))

	return actionsStorePrefix + actionsScopeDigest(session) + "/" + hex.EncodeToString(digest[:]) + "/"
}

// actionsStoreKey is the store key of one entry of a trusted-only session.
func (s *CacheService) actionsStoreKey(session *cacheSession, key, version string) string {
	return s.qualifiedKey(actionsVersionPrefix(session, version) + key)
}

// actionsKeys are where one session's Actions cache calls read and write.
type actionsKeys struct {
	// write is the prefix a save is reserved under, or nil when the job may not
	// write anywhere billet serves.
	write func(version string) string
	// read are the prefixes a lookup tries, in GitHub's restore order.
	read func(version string) []string
}

// actionsKeysFor decides where a session's Actions cache calls go, or the
// disposition that sends them to GitHub instead.
//
// A TRUSTED-ONLY SESSION is scoped by its static workflow, as it always was,
// and served only for a trusted pool. A DEFAULT-BRANCH SESSION is scoped by the
// ref GitHub proves for its job, asked of the control plane: a job restores from
// its own ref, then its pull request's base branch, then the default branch,
// and saves only under its own ref, and only where GitHub would let it. An
// authority that is not proven sends every call to GitHub.
func (s *CacheService) actionsKeysFor(
	ctx context.Context, session *cacheSession,
) (actionsKeys, alloc.ActionsCache) {
	return s.actionsKeysForCall(ctx, session, authorityCall{})
}

// authorityCall is what one Actions cache call tells the authority it is asked for:
// the run its token names, and whether it is a save.
type authorityCall struct {
	runHint int64
	write   bool
}

// actionsKeysForCall is actionsKeysFor for one call.
func (s *CacheService) actionsKeysForCall(
	ctx context.Context, session *cacheSession, call authorityCall,
) (actionsKeys, alloc.ActionsCache) {
	if sessionPolicy(session) != config.CachePublishDefaultBranch {
		// Untrusted work never writes a generation that trusted work can read.
		if session.trust != provider.TrustTrusted || s.actionRule == nil {
			return actionsKeys{}, alloc.ActionsCacheSpliced
		}
		ask := s.policyMemo.begin(s.now())
		policyCtx, cancel := context.WithTimeout(ctx, actionsPolicyLimit)
		allowed, policyErr := s.actionRule.ActionsCacheAllowed(policyCtx,
			session.owner, session.repository)
		cancel()
		answer := s.notePolicy(config.CacheActions, session.owner, session.repository, allowed, policyErr, ask)
		if answer == policyUnknown {
			answer, _ = s.rememberedPolicy(config.CacheActions, session.owner, session.repository, policyErr)
		}
		switch answer {
		case policyUnknown:
			return actionsKeys{}, alloc.ActionsCacheSpliced
		case policyRefused:
			return actionsKeys{}, alloc.ActionsCacheDisabled
		}
		prefix := func(version string) string {
			return s.qualifiedKey(actionsVersionPrefix(session, version))
		}

		return actionsKeys{write: prefix, read: func(version string) []string {
			return []string{prefix(version)}
		}}, ""
	}

	authority, ok := s.sessionAuthorityFor(ctx, session, call)
	if !ok {
		return actionsKeys{}, alloc.ActionsCacheSpliced
	}
	if s.servingPolicy(ctx, config.CacheActions, session.cache.Owner, session.cache.Repository) != policyAllowed {
		return actionsKeys{}, alloc.ActionsCacheDisabled
	}
	prefix := func(ref, version string) string {
		refDigest := sha256.Sum256([]byte(ref))
		versionDigest := sha256.Sum256([]byte(version))

		return s.cacheKeyFor(session, config.CacheActions, "",
			hex.EncodeToString(refDigest[:])+"/"+hex.EncodeToString(versionDigest[:])) + "/"
	}
	keys := actionsKeys{read: func(version string) []string {
		var prefixes []string
		seen := map[string]bool{}
		for _, ref := range []string{authority.Ref, authority.BaseRef, authority.DefaultRef} {
			if ref != "" && !seen[ref] {
				seen[ref] = true
				prefixes = append(prefixes, prefix(ref, version))
			}
		}

		return prefixes
	}}
	if authority.WriteOwnRef && !authority.Provisional {
		keys.write = func(version string) string { return prefix(authority.Ref, version) }
	}

	return keys, ""
}

// sessionActionsAuthority is the proven authority of a default-branch
// session's job, asked of the control plane once and kept once proven. An
// unproven answer is not kept, and a later call asks again.
func (s *CacheService) sessionActionsAuthority(
	ctx context.Context, session *cacheSession,
) (dispatch.CacheAuthority, bool) {
	return s.sessionAuthorityFor(ctx, session, authorityCall{})
}

// sessionAuthorityFor is sessionActionsAuthority for one call.
//
// A PROVISIONAL ANSWER SERVES READS AND NO SAVE. The plane gives one before the
// job is bound, from GitHub's record of the run the job's token names (#948), so
// a restore need not wait for JobStarted. A save that holds only one waits, once
// a session, for the bound answer that can grant it a write, as the first restore
// used to wait for any answer; past that it goes to GitHub.
func (s *CacheService) sessionAuthorityFor(
	ctx context.Context, session *cacheSession, call authorityCall,
) (dispatch.CacheAuthority, bool) {
	// A CALL QUEUED BEHIND ANOTHER'S WAIT FOR THE BINDING keeps its own deadline.
	if err := lockCacheMutex(ctx, &session.authorityMu); err != nil {
		return dispatch.CacheAuthority{}, false
	}
	defer session.authorityMu.Unlock()
	if call.runHint > 0 && session.runHint == 0 {
		session.runHint = call.runHint
	}

	authority, ok := s.keptOrAskedAuthority(ctx, session)
	if !ok || !authority.Provisional || !call.write || session.writeWaited {
		return authority, ok
	}
	bound, err := s.awaitAuthority(ctx, session, authority, provisionalAuthority)
	// A CALLER THAT GAVE UP leaves the wait to the session's next save.
	if ctx.Err() == nil {
		session.writeWaited = true
	}
	if err != nil || !bound.Proven || bound.Provisional || !s.authorityIsTheSessions(session, bound) {
		return authority, true
	}
	session.actionsAuthority = &bound

	return bound, true
}

// keptOrAskedAuthority is the session's kept authority, or the plane's answer,
// waited for once if the job is not bound yet. Under authorityMu.
func (s *CacheService) keptOrAskedAuthority(
	ctx context.Context, session *cacheSession,
) (dispatch.CacheAuthority, bool) {
	if session.actionsAuthority != nil {
		return *session.actionsAuthority, true
	}
	if s.authority == nil || session.leaseID == "" || s.now().Before(session.unprovenUntil) {
		return dispatch.CacheAuthority{}, false
	}
	authority, err := s.askActionsAuthority(ctx, session)
	// A JOB THE PLANE HAS NOT BOUND YET IS WAITED FOR, once per session. The
	// binding comes from GitHub's JobStarted message, which reached the plane a
	// median of 18 s and at most 51 s after GitHub started the job (44 jobs of
	// one run, 2026-10-17), and setup-go restores about 20 s in. A call answered
	// unproven then is spliced, and a restore is one call: its whole archive comes
	// from GitHub over the site's line instead of from the site's store.
	if err == nil && !session.bindingWaited && unboundAuthority(authority, session.leaseID) {
		authority, err = s.awaitAuthority(ctx, session, authority, unboundAuthority)
	}
	if err != nil {
		s.log.Warn("could not ask what this job may do with the Actions cache; it goes to GitHub",
			"instance", session.instance, "error", err)

		return dispatch.CacheAuthority{}, false
	}
	if !authority.Proven || !s.authorityIsTheSessions(session, authority) {
		// AN UNPROVEN ANSWER STANDS A LITTLE WHILE: a job that cannot be proved
		// (a fork's pull request, another repository's job) makes many cache calls,
		// and each ask costs the control plane GitHub requests.
		session.unprovenUntil = s.now().Add(actionsUnprovenFor)

		return dispatch.CacheAuthority{}, false
	}
	session.actionsAuthority = &authority

	return authority, true
}

// authorityIsTheSessions reports whether an answer is about this session's lease
// and its tier's cache repository.
func (s *CacheService) authorityIsTheSessions(session *cacheSession, authority dispatch.CacheAuthority) bool {
	return authority.LeaseID == session.leaseID &&
		strings.EqualFold(authority.Owner, session.cache.Owner) &&
		strings.EqualFold(authority.Repository, session.cache.Repository)
}

// HintedAuthorityReader is a CacheAuthorityReader that can name the run the
// job's own token names (#948). The node client implements it.
type HintedAuthorityReader interface {
	CacheAuthorityFor(ctx context.Context, leaseID string, runHint int64) (dispatch.CacheAuthority, error)
}

// askActionsAuthority asks the control plane once, naming the run the job's token
// named when the reader can. Under authorityMu.
func (s *CacheService) askActionsAuthority(
	ctx context.Context, session *cacheSession,
) (dispatch.CacheAuthority, error) {
	askCtx, cancel := context.WithTimeout(ctx, actionsPolicyLimit)
	defer cancel()

	if hinted, ok := s.authority.(HintedAuthorityReader); ok && session.runHint > 0 {
		return hinted.CacheAuthorityFor(askCtx, session.leaseID, session.runHint)
	}

	return s.authority.CacheAuthority(askCtx, session.leaseID)
}

// provisionalAuthority is an answer for reads only, given before the job was
// bound.
func provisionalAuthority(authority dispatch.CacheAuthority, _ string) bool {
	return authority.Proven && authority.Provisional
}

// unboundAuthority is an answer about this lease that names no job: the plane
// holds the lease and has not yet learned which job its runner took. A job the
// plane knows and cannot prove (a fork's pull request) is answered with its job.
func unboundAuthority(authority dispatch.CacheAuthority, leaseID string) bool {
	return !authority.Proven && authority.LeaseID == leaseID && authority.JobID == ""
}

// awaitAuthority asks again every actionsBindingPoll while waiting says the
// answer is not the one wanted (unboundAuthority, for the job to be bound;
// provisionalAuthority, for a bound answer a save can use), for at most
// actionsBindingWait, and returns the last answer. A caller that gives up first
// gets its context's error, which sends the call to GitHub as a failed ask does;
// a plane that fails meanwhile ends the wait as running out of time does.
func (s *CacheService) awaitAuthority(
	ctx context.Context, session *cacheSession, authority dispatch.CacheAuthority,
	waiting func(dispatch.CacheAuthority, string) bool,
) (dispatch.CacheAuthority, error) {
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, actionsBindingWait)
	defer cancel()

	poll := time.NewTicker(actionsBindingPoll)
	defer poll.Stop()

	for waiting(authority, session.leaseID) {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return authority, ctx.Err()
			}
			session.bindingWaited = true
			s.log.Warn("the control plane did not learn this job in time; this Actions cache call goes to GitHub",
				"instance", session.instance, "waited", time.Since(started).Round(time.Second))

			return authority, nil
		case <-poll.C:
		}

		next, err := s.askActionsAuthority(waitCtx, session)
		if err != nil {
			if ctx.Err() != nil {
				return authority, ctx.Err()
			}
			if waitCtx.Err() != nil {
				continue
			}
			session.bindingWaited = true

			return next, err
		}
		authority = next
	}
	session.bindingWaited = true
	s.log.Info("waited for the control plane to learn this job before its first Actions cache call",
		"instance", session.instance, "waited", time.Since(started).Round(time.Second),
		"proven", authority.Proven, "provisional", authority.Provisional)

	return authority, nil
}

const (
	// actionsUnprovenFor is how long an unproven authority stands before a
	// job's next cache call asks again.
	actionsUnprovenFor = 30 * time.Second
	// actionsBindingWait bounds the wait for the plane to bind a job, past the
	// longest lag measured, and actionsBindingPoll is how often it asks
	// meanwhile.
	actionsBindingWait = time.Minute
	actionsBindingPoll = time.Second
)

// actionsLimit is the largest archive a session's tier accepts.
func actionsLimit(session *cacheSession) int64 {
	if limit := int64(sessionSetting(session, config.CacheActions).MaxSize); limit > 0 &&
		limit < actionsArchiveLimit {
		return limit
	}

	return actionsArchiveLimit
}

func (s *CacheService) actionsSignedURL(archive *actionsArchive, origin string) string {
	u := url.URL{
		Scheme: "https", Host: actionsResultsHost, Path: actionsBlobPrefix + archive.ID,
	}

	// A loopback client gets a loopback URL. The path and signature are the same;
	// only the origin moves, so the blob leg avoids TLS exactly as the metadata
	// leg does. An empty origin is every other client, unchanged.
	if origin != "" {
		if parsed, err := url.Parse(origin); err == nil {
			u.Scheme, u.Host = parsed.Scheme, parsed.Host
		}
	}
	query := u.Query()
	query.Set("sig", archive.Signature)
	u.RawQuery = query.Encode()

	return u.String()
}

func (s *CacheService) createActionsCache(
	ctx context.Context,
	body io.Reader,
	session *cacheSession,
	origin string,
	keys actionsKeys,
) (*http.Response, error) {
	var request struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}
	if err := decodeActionsRequest(body, &request); err != nil ||
		!validActionsCacheField(request.Key) || !validActionsCacheField(request.Version) {
		return nil, errors.New("invalid Actions cache reservation")
	}
	storeKey := keys.write(request.Version) + request.Key
	if err := lockCacheSession(ctx, session); err != nil {
		return nil, err
	}
	defer session.mu.Unlock()
	if session.closed {
		return nil, errors.New("cache session has ended")
	}
	if len(session.actions)+len(session.receipts) >= s.actionsArchiveCeiling() {
		return nil, errors.New("this job has too many active Actions cache archives")
	}
	if session.receipts[actionsReceiptID(request.Key, request.Version)] != nil {
		return actionsJSONResponse(map[string]any{
			"ok": false, "message": "this job already finalized that cache key and version",
		})
	}
	for _, active := range session.actions {
		if active.Mode == actionsModeUpload && active.CacheKey == request.Key &&
			active.Version == request.Version {
			return actionsJSONResponse(map[string]any{
				"ok": false, "message": "this job already reserved that cache key and version",
			})
		}
	}
	if store := s.archiveStore(); store != nil {
		return s.createObjectArchive(ctx, store, session, storeKey, request.Key, request.Version, origin)
	}
	if err := s.asked(ctx, session, "an Actions cache lookup", func(askCtx context.Context) error {
		_, err := s.store.Current(askCtx, storeKey)

		return err
	}); err == nil {
		return actionsJSONResponse(map[string]any{
			"ok": false, "message": "a cache entry already exists for this key and version",
		})
	} else if !errors.Is(err, storecontract.ErrMiss) {
		return nil, err
	}

	id, err := randomCacheToken()
	if err != nil {
		return nil, err
	}
	signature, err := randomCacheToken()
	if err != nil {
		return nil, err
	}
	volume, _, err := s.acquireVolume(ctx, session, cacheWorkLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			created, err := s.handOver(session.instance, "an Actions cache reservation",
				func() (storecontract.Volume, error) {
					return s.store.Create(acquireCtx, storeKey, actionsVolumeSize)
				})

			return created, false, err
		})
	if err != nil {
		return nil, err
	}
	archive := &actionsArchive{
		ID: id, Signature: signature, Mode: actionsModeUpload,
		CacheKey: request.Key, StoreKey: storeKey, Version: request.Version, Volume: volume,
	}
	session.actions[id] = archive
	if err := s.persistSession(session); err != nil {
		discardErr := s.store.Discard(ctx, volume)
		var retryErr error
		if discardErr == nil {
			delete(session.actions, id)
		} else {
			retryErr = s.persistSession(session)
		}

		return nil, errors.Join(err, discardErr, retryErr)
	}

	mountPath := s.actionsMountPath(session, archive)
	if err := s.actionIO.MountNew(ctx, volume.Device, mountPath); err != nil {
		return nil, errors.Join(err, s.discardActionsArchive(ctx, session, archive))
	}
	if err := os.MkdirAll(filepath.Join(s.actionsStagingPath(session, archive), "blocks"),
		0o700); err != nil {
		return nil, errors.Join(err, s.discardActionsArchive(ctx, session, archive))
	}

	return actionsJSONResponse(map[string]any{
		"ok": true, "signed_upload_url": s.actionsSignedURL(archive, origin),
	})
}

// discardActionsArchive is called while session.mu is held. Custody is removed
// only after both the host mount and the storage handle are gone.
func (s *CacheService) discardActionsArchive(
	ctx context.Context,
	session *cacheSession,
	archive *actionsArchive,
) error {
	if !archive.Unmounted {
		if err := s.actionIO.Unmount(ctx, s.actionsMountPath(session, archive)); err != nil {
			return err
		}
		// ONLY AN UPLOAD RECORDS IT. A download marked unmounted is a record
		// actionsArchive.valid refuses, so a restart after a discard that failed here
		// would refuse the whole session and never clean it up. A download's retry
		// unmounts again instead, which asks the kernel, as the session's cleanup does.
		if archive.Mode == actionsModeUpload {
			archive.Unmounted = true
			if err := s.persistSession(session); err != nil {
				return err
			}
		}
	}
	if err := s.store.Discard(ctx, archive.Volume); err != nil {
		return err
	}
	delete(session.actions, archive.ID)
	if err := s.persistSession(session); err != nil {
		session.actions[archive.ID] = archive

		return err
	}

	return nil
}

type actionsFinalizeRequest struct {
	Key       string          `json:"key"`
	Version   string          `json:"version"`
	SizeBytes json.RawMessage `json:"size_bytes"`
}

func (s *CacheService) actionsFinalizeReserved(
	ctx context.Context,
	body []byte,
	session *cacheSession,
) (bool, error) {
	var request actionsFinalizeRequest
	if err := decodeActionsRequest(bytes.NewReader(body), &request); err != nil ||
		!validActionsCacheField(request.Key) || !validActionsCacheField(request.Version) {
		return false, nil
	}
	if err := lockCacheSession(ctx, session); err != nil {
		return false, err
	}
	defer session.mu.Unlock()
	if session.receipts[actionsReceiptID(request.Key, request.Version)] != nil {
		return true, nil
	}
	for _, archive := range session.actions {
		if archive.Mode == actionsModeUpload && archive.CacheKey == request.Key &&
			archive.Version == request.Version {
			return true, nil
		}
	}

	return false, nil
}

func (s *CacheService) actionsFinalizeReceipt(
	ctx context.Context,
	body []byte,
	session *cacheSession,
) (*http.Response, bool, error) {
	var request actionsFinalizeRequest
	if err := decodeActionsRequest(bytes.NewReader(body), &request); err != nil ||
		!validActionsCacheField(request.Key) || !validActionsCacheField(request.Version) {
		return nil, false, nil
	}
	if err := lockCacheSession(ctx, session); err != nil {
		return nil, true, err
	}
	defer session.mu.Unlock()
	receipt := session.receipts[actionsReceiptID(request.Key, request.Version)]
	if receipt == nil || !receipt.Complete {
		return nil, false, nil
	}
	size, err := parseActionsSize(request.SizeBytes)
	if err != nil || size != receipt.Size {
		return nil, true, errors.New("finalization does not match the local reservation receipt")
	}
	response, err := actionsReceiptResponse(receipt)

	return response, true, err
}

func parseActionsSize(raw json.RawMessage) (int64, error) {
	var encoded string
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return 0, err
		}
	} else {
		encoded = string(raw)
	}
	size, err := strconv.ParseInt(encoded, 10, 64)
	if err != nil || size < 0 || size > actionsArchiveLimit {
		return 0, errors.New("invalid Actions cache archive size")
	}

	return size, nil
}

func (s *CacheService) finalizeActionsCache(
	ctx context.Context,
	body io.Reader,
	session *cacheSession,
) (*http.Response, error) {
	var request actionsFinalizeRequest
	if err := decodeActionsRequest(body, &request); err != nil ||
		!validActionsCacheField(request.Key) || !validActionsCacheField(request.Version) {
		return nil, errors.New("invalid Actions cache finalization")
	}
	size, err := parseActionsSize(request.SizeBytes)
	if err != nil {
		return nil, err
	}
	if size > actionsLimit(session) {
		return nil, fmt.Errorf("the archive is larger than this tier's %d-byte limit", actionsLimit(session))
	}

	if err := lockCacheSession(ctx, session); err != nil {
		return nil, err
	}
	if receipt := session.receipts[actionsReceiptID(request.Key, request.Version)]; receipt != nil {
		defer session.mu.Unlock()
		if receipt.Size != size {
			return nil, errors.New("finalization does not match the local reservation receipt")
		}

		// A SESSION ALREADY CLOSED PUBLISHES NOTHING MORE, as an archive's finalize does
		// not: its cleanup may have given the candidate back, and a finalize that waited
		// on its lock meanwhile is answered with the verdict it had, or none (#1523).
		if session.closed && !receipt.Complete {
			return actionsJSONResponse(map[string]any{"ok": false})
		}

		return s.publishActionsReceipt(ctx, session, receipt)
	}
	var archive *actionsArchive
	lost := false
	for _, candidate := range session.actions {
		if candidate.Mode == actionsModeUpload && candidate.CacheKey == request.Key &&
			candidate.Version == request.Version {
			if candidate.lost {
				lost = true

				continue
			}
			archive = candidate

			break
		}
	}
	if archive == nil && lost && !session.closed {
		session.mu.Unlock()

		return nil, errActionsArchiveLost
	}
	if archive == nil || session.closed {
		session.mu.Unlock()

		return actionsJSONResponse(map[string]any{"ok": false})
	}
	if err := archive.lockExclusive(ctx); err != nil {
		session.mu.Unlock()

		return nil, err
	}
	defer archive.mu.Unlock()
	defer session.mu.Unlock()

	if archive.Upload != "" {
		return s.finalizeObjectArchive(ctx, session, archive, size)
	}
	if archive.WritesLost {
		return nil, errWritesLost
	}

	info, err := os.Stat(s.actionsArchivePath(session, archive))
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return nil, errors.New("uploaded Actions cache archive has the wrong size")
	}
	if err := os.RemoveAll(s.actionsStagingPath(session, archive)); err != nil {
		return nil, fmt.Errorf("remove staged Actions cache files: %w", err)
	}
	if err := s.actionIO.Trim(ctx, s.actionsMountPath(session, archive)); err != nil {
		return nil, fmt.Errorf("trim freed Actions cache blocks: %w", err)
	}
	// ASKED BEFORE THE UNMOUNT, which writes back without asking: an archive whose
	// blocks never reached the volume would otherwise unmount, check clean and be
	// published short. Nothing is mounted to ask once an earlier finalize unmounted
	// it, and that one asked.
	if err := s.actionIO.SyncWrites(ctx, s.actionsMountPath(session, archive)); err != nil {
		if writesLost(err) {
			return nil, s.noteWritesLost(session, &archive.WritesLost, archive.Volume.Handle, err)
		}

		return nil, fmt.Errorf("write the Actions cache archive back: %w", err)
	}
	// ASKED BEFORE A WRITER IS TAKEN, so a finalize the switch does not allow
	// leaves no writer for anyone to give back; publishActionsReceipt asks again
	// immediately before the pointer moves.
	if err := s.actionsPublicationErr(ctx, session); err != nil {
		return nil, err
	}
	lease, fence, err := s.store.AcquireWriter(ctx, archive.StoreKey,
		session.instance+"/actions/"+archive.ID, cacheWriterTTL)
	s.countedPublication(session.instance, "an Actions cache writer", err)
	if err != nil {
		return nil, err
	}
	// Until the receipt below is durable, this frame is all that holds the
	// lease, so a failure gives it back rather than holding the key for the
	// lease's lifetime. The durable receipt then carries the lease for a
	// retried finalize, and nothing past it releases.
	abandon := func(err error) error {
		return errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}
	if !archive.Unmounted {
		if err := s.actionIO.Unmount(ctx, s.actionsMountPath(session, archive)); err != nil {
			return nil, abandon(err)
		}
		archive.Unmounted = true
		if err := s.persistSession(session); err != nil {
			return nil, abandon(err)
		}
	}
	unsettled := false
	candidate, err := s.snapshotNamed(ctx, session, archive.Volume, &archive.CandidateName, &unsettled)
	s.countedPublication(session.instance, "an Actions cache snapshot", err)
	if writesLost(err) {
		err = s.noteWritesLost(session, &archive.WritesLost, archive.Volume.Handle, err)
	}
	if err != nil {
		return nil, abandon(err)
	}
	entryDigest := sha256.Sum256([]byte(archive.StoreKey + "\x00" + candidate.Generation))
	entryNumber := binary.BigEndian.Uint64(entryDigest[:8]) & math.MaxInt64
	if entryNumber == 0 {
		entryNumber = 1
	}
	receipt := &actionsReceipt{
		ID: actionsReceiptID(archive.CacheKey, archive.Version), CacheKey: archive.CacheKey,
		StoreKey: archive.StoreKey, Version: archive.Version, Candidate: candidate,
		Lease: lease, Fence: fence, EntryID: strconv.FormatUint(entryNumber, 10), Size: size, Settles: true,
	}
	delete(session.actions, archive.ID)
	session.receipts[receipt.ID] = receipt
	if err := s.persistSession(session); err != nil {
		return nil, abandon(err)
	}

	return s.publishActionsReceipt(ctx, session, receipt)
}

// publishActionsReceipt is called while session.mu is held. The receipt is
// durable before the pointer CAS and complete before success is returned.
func (s *CacheService) publishActionsReceipt(
	ctx context.Context,
	session *cacheSession,
	receipt *actionsReceipt,
) (*http.Response, error) {
	if receipt.Complete {
		return actionsReceiptResponse(receipt)
	}
	if receipt.Upload != "" {
		return s.publishObjectReceipt(ctx, session, receipt)
	}
	current, err := s.store.Current(ctx, receipt.StoreKey)
	s.countedPublication(session.instance, "an Actions cache lookup", err)
	if err == nil {
		return s.completeReceipt(ctx, session, receipt, current)
	}
	if !errors.Is(err, storecontract.ErrMiss) {
		return nil, err
	}
	if err := receipt.Lease.ValidAt(receipt.StoreKey, s.now()); err != nil {
		if err := s.reacquireReceiptWriter(ctx, session, receipt); err != nil {
			return nil, err
		}
	}
	for attempt := range 2 {
		// A PUBLICATION ASKS THE KILL SWITCH NOW, immediately before each attempt
		// moves the pointer, after any reacquisition or lookup before it, and on
		// a retried finalize too: the reservation and its upload may have been
		// served by a remembered answer while the plane was down, and what this
		// publishes is what later jobs restore. A refused receipt keeps its
		// writer for a retry, and the session's cleanup gives it back.
		if err := s.actionsPublicationErr(ctx, session); err != nil {
			return nil, err
		}
		var was bool
		if was, err = unsettle(&receipt.Unsettled, func() error { return s.persistSession(session) }); err != nil {
			return nil, err
		}
		err = s.store.PublishCAS(ctx, receipt.StoreKey, "", receipt.Candidate,
			receipt.Lease, receipt.Fence)
		settle(&receipt.Unsettled, was, err)
		s.countedPublish(session.instance, err)
		if !errors.Is(err, storecontract.ErrConflict) {
			if err != nil {
				return nil, err
			}
			receipt.Complete = true
			receipt.OK = true
			if err := s.persistSession(session); err != nil {
				return nil, err
			}

			return actionsReceiptResponse(receipt)
		}
		current, currentErr := s.store.Current(ctx, receipt.StoreKey)
		s.countedPublication(session.instance, "an Actions cache lookup", currentErr)
		if currentErr == nil {
			return s.completeReceipt(ctx, session, receipt, current)
		}
		if !errors.Is(currentErr, storecontract.ErrMiss) {
			return nil, currentErr
		}
		if err := s.reacquireReceiptWriter(ctx, session, receipt); err != nil {
			return nil, err
		}
		if attempt == 1 {
			return nil, storecontract.ErrConflict
		}
	}

	return nil, storecontract.ErrConflict
}

// completeReceipt records the pointer the store now shows as the receipt's
// verdict. The lease is given back first, because a receipt completed this way
// never uses it again and, left standing — a pointer written whose writer
// removal then failed — it holds the key until expiry. A lease the publication
// consumed makes the release a no-op. A release that fails does not withhold a
// verdict that is already known; the lease then ends on its own.
func (s *CacheService) completeReceipt(
	ctx context.Context,
	session *cacheSession,
	receipt *actionsReceipt,
	current string,
) (*http.Response, error) {
	if err := s.releaseWriter(ctx, receipt.Lease, receipt.Fence); err != nil {
		s.log.Warn("could not give back a completed Actions cache receipt's writer; it ends on its own",
			"instance", session.instance, "key", receipt.StoreKey, "error", err)
	}
	receipt.Complete = true
	receipt.OK = current == receipt.Candidate.Generation
	if err := s.persistSession(session); err != nil {
		return nil, err
	}

	return actionsReceiptResponse(receipt)
}

// reacquireReceiptWriter replaces a receipt's writer with a fresh one. The
// lease it holds is given back FIRST and unconditionally: the conflict that
// brought us here may be contention rather than supersession, in which case
// the receipt's own live lease would refuse the acquisition for the rest of
// its lifetime — and whether it is live is the store's question, not this
// clock's, since exact matching already makes a consumed, superseded or
// expired lease a no-op. A fresh lease counts only once the receipt carrying
// it is durable; one the receipt could not record is released again, or a
// crash would leave the store holding a writer nothing durable can publish
// with or give back.
func (s *CacheService) reacquireReceiptWriter(
	ctx context.Context,
	session *cacheSession,
	receipt *actionsReceipt,
) error {
	if err := s.releaseWriter(ctx, receipt.Lease, receipt.Fence); err != nil {
		return err
	}
	lease, fence, err := s.store.AcquireWriter(ctx, receipt.StoreKey,
		session.instance+"/actions/"+receipt.ID, cacheWriterTTL)
	s.countedPublication(session.instance, "an Actions cache writer", err)
	if err != nil {
		return err
	}
	previous, previousFence := receipt.Lease, receipt.Fence
	receipt.Lease, receipt.Fence = lease, fence
	if err := s.persistSession(session); err != nil {
		receipt.Lease, receipt.Fence = previous, previousFence

		return errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}

	return nil
}

func actionsReceiptResponse(receipt *actionsReceipt) (*http.Response, error) {
	if !receipt.OK {
		return actionsJSONResponse(map[string]any{"ok": false})
	}

	return actionsJSONResponse(map[string]any{"ok": true, "entry_id": receipt.EntryID})
}

func (s *CacheService) findActionsCache(
	ctx context.Context,
	body io.Reader,
	session *cacheSession,
	origin string,
	keys actionsKeys,
) (*http.Response, error) {
	var request struct {
		Key         string   `json:"key"`
		RestoreKeys []string `json:"restore_keys"`
		Version     string   `json:"version"`
	}
	if err := decodeActionsRequest(body, &request); err != nil ||
		!validActionsCacheField(request.Key) || !validActionsCacheField(request.Version) ||
		len(request.RestoreKeys) > 9 {
		return nil, errors.New("invalid Actions cache lookup")
	}
	for _, key := range request.RestoreKeys {
		if !validActionsCacheField(key) {
			return nil, errors.New("invalid Actions cache restore key")
		}
	}
	if err := lockCacheSession(ctx, session); err != nil {
		return nil, err
	}
	defer session.mu.Unlock()
	if session.closed {
		return nil, errors.New("cache session has ended")
	}
	if len(session.actions)+len(session.receipts) >= s.actionsArchiveCeiling() {
		return nil, errors.New("this job has too many active Actions cache archives")
	}
	if store := s.archiveStore(); store != nil {
		return s.findObjectArchive(ctx, store, session, keys, request.Key, request.RestoreKeys,
			request.Version, origin)
	}
	matcher, ok := s.store.(storecontract.KeyMatcher)
	if !ok {
		return nil, errors.New("site cache store cannot match restore keys")
	}
	// THE FIRST SCOPE THAT HAS A MATCH WINS, exact key before restore keys within
	// it, which is GitHub's own order: a job's own ref, its base, the default.
	var prefix, matched, generation string
	for _, candidate := range keys.read(request.Version) {
		restore := make([]string, len(request.RestoreKeys))
		for index, key := range request.RestoreKeys {
			restore[index] = candidate + key
		}
		var found, foundGeneration string
		err := s.asked(ctx, session, "an Actions cache lookup", func(askCtx context.Context) error {
			var err error
			found, foundGeneration, err = matcher.Match(askCtx, candidate+request.Key, restore)

			return err
		})
		if errors.Is(err, storecontract.ErrMiss) {
			continue
		}
		if err != nil {
			return nil, err
		}
		prefix, matched, generation = candidate, found, foundGeneration

		break
	}
	if matched == "" {
		return actionsJSONResponse(map[string]any{"ok": false})
	}
	matchedKey, ok := strings.CutPrefix(matched, prefix)
	if !ok || !validActionsCacheField(matchedKey) {
		return nil, errors.New("site cache returned a key outside the Actions namespace")
	}
	volume, _, err := s.acquireVolume(ctx, session, cacheWorkLimit,
		func(acquireCtx context.Context) (storecontract.Volume, bool, error) {
			cloned, err := s.handOver(session.instance, "an Actions cache restore",
				func() (storecontract.Volume, error) {
					return s.store.Clone(acquireCtx, matched, generation)
				})

			return cloned, false, err
		})
	if err != nil {
		return nil, err
	}
	id, err := randomCacheToken()
	if err != nil {
		return nil, errors.Join(err, s.store.Discard(ctx, volume))
	}
	signature, err := randomCacheToken()
	if err != nil {
		return nil, errors.Join(err, s.store.Discard(ctx, volume))
	}
	archive := &actionsArchive{
		ID: id, Signature: signature, Mode: actionsModeDownload, CacheKey: matchedKey,
		StoreKey: matched, Version: request.Version, Volume: volume,
	}
	// RECORDED BEFORE IT IS MOUNTED, as an upload is, so a clone whose mount or
	// discard fails is still the session's to clean up. Recorded only after, a mount
	// that finished in the kernel and then could not be undone left a mounted clone
	// that nothing would retry. Its signed URL is handed out only once it opens.
	session.actions[id] = archive
	if err := s.persistSession(session); err != nil {
		discardErr := s.store.Discard(ctx, volume)
		var retryErr error
		if discardErr == nil {
			delete(session.actions, id)
		} else {
			retryErr = s.persistSession(session)
		}

		return nil, errors.Join(err, discardErr, retryErr)
	}
	if err := s.actionIO.MountReadOnly(ctx, volume.Device, s.actionsMountPath(session, archive)); err != nil {
		return nil, errors.Join(err, s.discardActionsArchive(ctx, session, archive))
	}
	file, err := s.openActionsArchive(session, archive)
	if err != nil {
		return nil, errors.Join(errors.New("published Actions cache has no usable archive"),
			s.discardActionsArchive(ctx, session, archive))
	}
	if err := file.Close(); err != nil {
		return nil, errors.Join(err, s.discardActionsArchive(ctx, session, archive))
	}

	return actionsJSONResponse(map[string]any{
		"ok": true, "signed_download_url": s.actionsSignedURL(archive, origin), "matched_key": matchedKey,
	})
}

func actionsJSONResponse(value any) (*http.Response, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode Actions cache response: %w", err)
	}

	return &http.Response{
		StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{
			"Content-Type":     []string{"application/json"},
			"Content-Length":   []string{strconv.Itoa(len(body))},
			actionsLocalHeader: []string{"local"},
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, nil
}

// ownsActionsBlob says req names an archive this session holds, by a URL it
// signed. A path it never issued is not billet's to fail.
//
// THE LOCK IS WAITED FOR AS LONG AS AN OBSERVATION WAITS, not for the request's
// budget: the answer is already a refusal, and a renewal holds the lock across
// storage. One that cannot be had says it could not tell, and nothing is marked.
func (s *CacheService) ownsActionsBlob(req *http.Request, session *cacheSession) bool {
	id, ok := strings.CutPrefix(req.URL.Path, actionsBlobPrefix)
	if !ok || id == "" || strings.Contains(id, "/") || session.closing.Load() {
		return false
	}
	lockCtx, cancel := context.WithTimeout(req.Context(), cacheReportLimit)
	defer cancel()
	if err := lockCacheSession(lockCtx, session); err != nil {
		s.log.Warn("could not tell whether a blob request the policy refused is this session's; "+
			"it is not recorded", "instance", session.instance, "path", req.URL.Path, "error", err)

		return false
	}
	defer session.mu.Unlock()
	archive := session.actions[id]

	return !session.closed && archive != nil && req.URL.Query().Get("sig") == archive.Signature
}

func (s *CacheService) serveActionsBlob(
	req *http.Request,
	session *cacheSession,
) (*http.Response, error) {
	id := strings.TrimPrefix(req.URL.Path, actionsBlobPrefix)
	if id == "" || strings.Contains(id, "/") {
		return actionsBlobError(http.StatusNotFound, "cache archive not found"), nil
	}
	if err := lockCacheSession(req.Context(), session); err != nil {
		return nil, err
	}
	archive := session.actions[id]
	if session.closed || archive == nil || req.URL.Query().Get("sig") != archive.Signature {
		session.mu.Unlock()

		return actionsBlobError(http.StatusForbidden, "cache archive is unavailable"), nil
	}
	if archive.lost {
		session.mu.Unlock()

		return nil, errActionsArchiveLost
	}
	exclusive := archive.Mode == actionsModeUpload && req.Method == http.MethodPut &&
		req.URL.Query().Get("comp") != "block"
	// THE SESSION'S LOCK IS LET GO BEFORE THE ARCHIVE'S IS WAITED FOR. A block
	// waiting behind another block's transfer held it for the whole transfer, and
	// everything else of the job's queued behind that wait (#694).
	session.mu.Unlock()
	if exclusive {
		if err := archive.lockExclusive(req.Context()); err != nil {
			return nil, err
		}
		defer archive.mu.Unlock()
	} else {
		if err := archive.lockShared(req.Context()); err != nil {
			return nil, err
		}
		defer archive.mu.RUnlock()
	}
	// The session may have closed while this waited; its cleanup holds the
	// archive alone to unmount it, so a request let in after that finds it shut.
	if session.closing.Load() {
		return actionsBlobError(http.StatusForbidden, "cache archive is unavailable"), nil
	}
	if archive.Mode == actionsModeUpload {
		return s.uploadActionsBlob(req, session, archive)
	}

	return s.downloadActionsBlob(req, session, archive)
}

func (s *CacheService) uploadActionsBlob(
	req *http.Request,
	session *cacheSession,
	archive *actionsArchive,
) (*http.Response, error) {
	if req.Method == http.MethodHead {
		return actionsBlobResponse(http.StatusOK), nil
	}
	if req.Method != http.MethodPut || archive.Unmounted {
		return actionsBlobError(http.StatusMethodNotAllowed, "upload method is unavailable"), nil
	}
	body := actionsGuestBody{req.Body}

	switch req.URL.Query().Get("comp") {
	case "":
		if !strings.EqualFold(req.Header.Get("X-Ms-Blob-Type"), "BlockBlob") {
			return actionsBlobError(http.StatusBadRequest, "blob type must be BlockBlob"), nil
		}
		if archive.Upload != "" {
			if refused := objectBlockRefused(req); refused != nil {
				return refused, nil
			}
			if err := s.stageObjectBlock(req, archive, actionsSingleBlock, body); err != nil {
				return nil, err
			}
			archive.committed.Store(&[]string{actionsSingleBlock})

			break
		}
		if err := writeActionsFile(req.Context(), s.actionsArchivePath(session, archive),
			s.actionsStagingPath(session, archive), body, actionsArchiveLimit); err != nil {
			return nil, err
		}
	case "block":
		blockID := req.URL.Query().Get("blockid")
		if blockID == "" || len(blockID) > 1024 {
			return actionsBlobError(http.StatusBadRequest, "block id is invalid"), nil
		}
		if archive.Upload != "" {
			if refused := objectBlockRefused(req); refused != nil {
				return refused, nil
			}
			if err := s.stageObjectBlock(req, archive, blockID, body); err != nil {
				return nil, err
			}

			break
		}
		if err := writeActionsFile(req.Context(), s.actionsBlockPath(session, archive, blockID),
			s.actionsStagingPath(session, archive), body, actionsArchiveLimit); err != nil {
			return nil, err
		}
	case "blocklist":
		if archive.Upload != "" {
			blocks, err := decodeActionsBlockList(body)
			if err == nil {
				blocks, err = actionsBlockNames(blocks)
			}
			if err != nil {
				return nil, err
			}
			archive.committed.Store(&blocks)

			break
		}
		if err := s.commitActionsBlockList(req.Context(), body, session, archive); err != nil {
			return nil, err
		}
	default:
		return actionsBlobError(http.StatusBadRequest, "blob operation is unsupported"), nil
	}

	response := actionsBlobResponse(http.StatusCreated)
	response.Header.Set("ETag", `"billet-`+archive.ID+`"`)
	response.Header.Set("X-Ms-Request-Id", archive.ID)

	return response, nil
}

func writeActionsFile(
	ctx context.Context,
	path string,
	temporaryDirectory string,
	body io.Reader,
	limit int64,
) error {
	temporary, err := os.CreateTemp(temporaryDirectory, ".upload-")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	written, copyErr := copyActionsData(ctx, temporary, body, limit)
	if copyErr == nil && written > limit {
		copyErr = errors.New("actions cache archive exceeds the site limit")
	}
	workErr := finishActionsFile(ctx, temporary, copyErr)
	if workErr != nil {
		return workErr
	}

	return os.Rename(temporaryPath, path)
}

type actionsUploadFile interface {
	Sync() error
	Close() error
}

func finishActionsFile(ctx context.Context, file actionsUploadFile, copyErr error) error {
	if copyErr != nil {
		return errors.Join(copyErr, file.Close())
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, file.Close())
	}

	return errors.Join(file.Sync(), file.Close())
}

func copyActionsData(
	ctx context.Context,
	destination io.Writer,
	source io.Reader,
	limit int64,
) (int64, error) {
	reader := io.LimitReader(source, limit+1)
	buffer := make([]byte, 1<<20)
	var written int64
	for {
		select {
		case <-ctx.Done():
			return written, ctx.Err()
		default:
		}
		read, readErr := reader.Read(buffer)
		if read > 0 {
			select {
			case <-ctx.Done():
				return written, ctx.Err()
			default:
			}
			stored, writeErr := destination.Write(buffer[:read])
			written += int64(stored)
			if writeErr != nil {
				return written, writeErr
			}
			if stored != read {
				return written, io.ErrShortWrite
			}
		}
		if errors.Is(readErr, io.EOF) {
			return written, nil
		}
		if readErr != nil {
			return written, readErr
		}
	}
}

func (s *CacheService) commitActionsBlockList(
	ctx context.Context,
	body io.Reader,
	session *cacheSession,
	archive *actionsArchive,
) error {
	blocks, err := decodeActionsBlockList(body)
	if err != nil {
		return err
	}
	if len(blocks) == 0 || len(blocks) > 10000 {
		return errors.New("azure block list is empty or too large")
	}
	target := s.actionsArchivePath(session, archive)
	temporary, err := os.CreateTemp(s.actionsStagingPath(session, archive), ".blocks-")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	var total int64
	for _, blockID := range blocks {
		if blockID == "" || len(blockID) > 1024 {
			temporary.Close()

			return errors.New("azure block list contains an invalid id")
		}
		block, err := os.Open(s.actionsBlockPath(session, archive, blockID))
		if err != nil {
			temporary.Close()

			return err
		}
		written, copyErr := copyActionsData(ctx, temporary, block, actionsArchiveLimit-total)
		closeErr := block.Close()
		total += written
		if err := errors.Join(copyErr, closeErr); err != nil {
			temporary.Close()

			return err
		}
		if total > actionsArchiveLimit {
			temporary.Close()

			return errors.New("actions cache archive exceeds the site limit")
		}
	}
	if err := errors.Join(temporary.Sync(), temporary.Close()); err != nil {
		return err
	}

	return os.Rename(temporaryPath, target)
}

func decodeActionsBlockList(body io.Reader) ([]string, error) {
	raw, err := io.ReadAll(io.LimitReader(body, actionsRequestLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > actionsRequestLimit {
		return nil, errors.New("azure block list exceeds 64KiB")
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	var blocks []string
	root := false
	closed := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode Azure block list: %w", err)
		}
		switch value := token.(type) {
		case xml.StartElement:
			if !root {
				if value.Name.Space != "" || value.Name.Local != "BlockList" || len(value.Attr) != 0 {
					return nil, errors.New("azure block list has an invalid root")
				}
				root = true

				continue
			}
			if closed || value.Name.Space != "" || len(value.Attr) != 0 ||
				value.Name.Local != "Latest" && value.Name.Local != "Committed" &&
					value.Name.Local != "Uncommitted" {
				return nil, errors.New("azure block list contains an unsupported element")
			}
			var blockID string
			if err := decoder.DecodeElement(&blockID, &value); err != nil {
				return nil, fmt.Errorf("decode Azure block id: %w", err)
			}
			blocks = append(blocks, blockID)
		case xml.EndElement:
			if !root || closed || value.Name.Space != "" || value.Name.Local != "BlockList" {
				return nil, errors.New("azure block list has invalid nesting")
			}
			closed = true
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return nil, errors.New("azure block list contains text outside an id")
			}
		}
	}
	if !root || !closed {
		return nil, errors.New("azure block list is incomplete")
	}

	return blocks, nil
}

// openActionsArchive confines reads to the mounted volume and rejects links and
// special files before any bytes are served. Stored filesystems are not host authority.
func (s *CacheService) openActionsArchive(session *cacheSession, archive *actionsArchive) (*os.File, error) {
	root, err := os.OpenFile(s.actionsMountPath(session, archive),
		os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	fd, err := unix.Openat(int(root.Fd()), "archive",
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "actions-cache archive")
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() || info.Size() > actionsArchiveLimit {
		return nil, errors.Join(errors.New("published Actions cache has no usable archive"), file.Close())
	}

	return file, nil
}

func (s *CacheService) downloadActionsBlob(
	req *http.Request,
	session *cacheSession,
	archive *actionsArchive,
) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return actionsBlobError(http.StatusMethodNotAllowed, "download method is unavailable"), nil
	}
	if archive.Object != nil {
		return s.downloadObjectArchive(req, session, archive)
	}
	file, err := s.openActionsArchive(session, archive)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()

		return nil, err
	}
	start, length, partial, rangeResponse := actionsRequestedRange(req, info.Size())
	if rangeResponse != nil {
		file.Close()

		return rangeResponse, nil
	}
	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
	}
	response := actionsBlobResponse(status)
	response.Header.Set("Accept-Ranges", "bytes")
	response.Header.Set("Content-Type", "application/octet-stream")
	response.Header.Set("Content-Length", strconv.FormatInt(length, 10))
	response.Header.Set("ETag", `"billet-`+archive.ID+`"`)
	response.Header.Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
	if partial {
		response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d",
			start, start+length-1, info.Size()))
	}
	if req.Method == http.MethodHead {
		file.Close()

		return response, nil
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		file.Close()

		return nil, err
	}
	response.Body = &limitedFile{Reader: io.LimitReader(file, length), file: file,
		service: s, session: session, archive: archive.ID}

	return response, nil
}

// limitedFile is an archive's answer, read as it is written to the guest. A
// read of the archive that fails is billet's failure, marked on the session for
// the next write of its record to take up (absorbActionsFailure): it happens
// after the request's disposition was recorded, and outside its lock.
type limitedFile struct {
	io.Reader
	file    io.Closer
	service *CacheService
	session *cacheSession
	archive string
	told    bool
}

func (f *limitedFile) Read(buffer []byte) (int, error) {
	count, err := f.Reader.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) && !f.told && f.session != nil {
		f.told = true
		f.session.actionsFailed.Store(true)
		f.service.log.Warn("an Actions cache archive could not be read while it was being served",
			"instance", f.session.instance, "archive", f.archive, "error", err)
	}

	return count, err
}

func (f *limitedFile) Close() error { return f.file.Close() }

// actionsRequestedRange is the byte range a download asks for, whichever of the two
// headers it names it in, or the refusal when the two disagree or it cannot be served.
func actionsRequestedRange(req *http.Request, size int64) (int64, int64, bool, *http.Response) {
	rangeHeader := req.Header.Get("Range")
	azureRange := req.Header.Get("X-Ms-Range")
	if rangeHeader == "" {
		rangeHeader = azureRange
	} else if azureRange != "" && azureRange != rangeHeader {
		response := actionsBlobError(http.StatusRequestedRangeNotSatisfiable,
			"range headers conflict")
		response.Header.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))

		return 0, 0, false, response
	}

	return actionsResponseByteRange(rangeHeader, size)
}

func actionsResponseByteRange(value string, size int64) (int64, int64, bool, *http.Response) {
	start, length, partial, err := actionsByteRange(value, size)
	if err == nil {
		return start, length, partial, nil
	}
	response := actionsBlobError(http.StatusRequestedRangeNotSatisfiable, "range is invalid")
	response.Header.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))

	return 0, 0, false, response
}

func actionsByteRange(value string, size int64) (int64, int64, bool, error) {
	if value == "" {
		return 0, size, false, nil
	}
	if size == 0 {
		return 0, 0, false, errors.New("an empty archive has no satisfiable byte range")
	}
	raw, ok := strings.CutPrefix(value, "bytes=")
	if !ok || strings.Contains(raw, ",") {
		return 0, 0, false, errors.New("unsupported range")
	}
	first, last, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, false, errors.New("invalid range")
	}
	if first == "" {
		suffix, err := strconv.ParseInt(last, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false, errors.New("invalid suffix range")
		}
		if suffix > size {
			suffix = size
		}

		return size - suffix, suffix, true, nil
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false, errors.New("invalid range start")
	}
	end := size - 1
	if last != "" {
		end, err = strconv.ParseInt(last, 10, 64)
		if err != nil || end < start {
			return 0, 0, false, errors.New("invalid range end")
		}
		if end >= size {
			end = size - 1
		}
	}

	return start, end - start + 1, true, nil
}

func actionsBlobResponse(status int) *http.Response {
	return &http.Response{
		StatusCode: status, ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{actionsLocalHeader: []string{"local"}}, Body: http.NoBody,
	}
}

func actionsBlobError(status int, message string) *http.Response {
	body := []byte(message + "\n")
	response := actionsBlobResponse(status)
	response.Header.Set("Content-Type", "text/plain; charset=utf-8")
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	response.Body = io.NopCloser(bytes.NewReader(body))

	return response
}
