package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/node/reapi"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// deviceVolumes is a mount manager that gives every device a directory of its
// own and mounts it as a link, so two volumes really are two filesystems.
type deviceVolumes struct {
	t     *testing.T
	mu    sync.Mutex
	root  string
	dirs  map[string]string
	fresh map[string]bool
	// targets records every mount point, and failSuffix fails a mount whose
	// target ends with it.
	targets    []string
	failSuffix string
	// mountedButFailedSuffix mounts a target ending with it and then reports the
	// mount failed, as a mount command killed after the kernel mounted does.
	mountedButFailedSuffix string
	// damaged are the devices that refuse every mount the way the kernel
	// refuses a corrupt ext4.
	damaged map[string]bool
	// lostSuffix answers SyncWrites with lost writes for a target ending with it,
	// and synced records every target SyncWrites was asked about.
	lostSuffix string
	synced     []string
}

func newDeviceVolumes(t *testing.T) *deviceVolumes {
	t.Helper()

	return &deviceVolumes{t: t, root: t.TempDir(), dirs: map[string]string{}, fresh: map[string]bool{}}
}

func (d *deviceVolumes) dir(device string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dir, ok := d.dirs[device]; ok {
		return dir
	}
	dir := filepath.Join(d.root, strings.ReplaceAll(device, "/", "_"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		d.t.Errorf("make the directory standing in for %s: %v", device, err)
	}
	d.dirs[device] = dir

	return dir
}

func (d *deviceVolumes) mount(device, target string) error {
	d.mu.Lock()
	d.targets = append(d.targets, target)
	fail := d.failSuffix != "" && strings.HasSuffix(target, d.failSuffix)
	mountedButFailed := d.mountedButFailedSuffix != "" && strings.HasSuffix(target, d.mountedButFailedSuffix)
	damaged := d.damaged[device]
	d.mu.Unlock()
	if fail {
		return errors.New("the mount failed")
	}
	if damaged {
		return errors.New("exit status 32: mount: cannot mount; probably corrupted filesystem on " + device)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if err := os.Symlink(d.dir(device), target); err != nil {
		return err
	}
	if mountedButFailed {
		return errors.New("signal: killed: ")
	}

	return nil
}

func (d *deviceVolumes) MountNew(_ context.Context, device, target string) error {
	d.mu.Lock()
	d.fresh[device] = true
	d.mu.Unlock()

	return d.mount(device, target)
}

func (d *deviceVolumes) MountWritable(_ context.Context, device, target string) error {
	return d.mount(device, target)
}

func (d *deviceVolumes) MountReadOnly(_ context.Context, device, target string) error {
	return d.mount(device, target)
}

func (d *deviceVolumes) Trim(context.Context, string) error { return nil }

func (d *deviceVolumes) SyncWrites(_ context.Context, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.synced = append(d.synced, target)
	if d.lostSuffix != "" && strings.HasSuffix(target, d.lostSuffix) {
		return fmt.Errorf("%w: the filesystem at %s: input/output error", storecontract.ErrWritesLost, target)
	}

	return nil
}

// Mounted reports a link, which is what this manager's mount makes.
func (d *deviceVolumes) Mounted(_ context.Context, target string) (bool, error) {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return info.Mode()&os.ModeSymlink != 0, nil
}

func (d *deviceVolumes) Unmount(_ context.Context, target string) error {
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}

	return nil
}

func digestOf(body string) string {
	sum := sha256.Sum256([]byte(body))

	return hex.EncodeToString(sum[:])
}

// casService is a cache service with one session whose tier enables the Go
// and Bazel caches.
func casService(
	t *testing.T, trust provider.TrustClass, spec *config.CacheSpec, storage storecontract.Store,
) (*CacheService, *deviceVolumes, string, string) {
	t.Helper()

	service, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	// A REFRESH OF A GIT MIRROR OUTLIVES ITS REQUEST, so it is ended and joined
	// before the state directory it writes is removed.
	t.Cleanup(service.git.close)
	// NO TEST ASKS THE REAL GITHUB which repository a name is: one with a
	// stand-in points this at it, and any other is refused at once.
	service.git.api = "http://127.0.0.1:1"
	volumes := newDeviceVolumes(t)
	service.actionIO = volumes
	instance := provider.InstanceName(scopedLease)
	credentials, err := service.PrepareScoped(instance, CacheSessionScope{
		Trust: trust, LeaseID: scopedLease, Epoch: 1, Cache: spec,
	})
	if err != nil {
		t.Fatalf("PrepareScoped: %v", err)
	}

	return service, volumes, credentials.Token, instance
}

func goBazelCache() *config.CacheSpec {
	enabled := true
	spec := config.Tier{Cache: &config.TierCache{
		Go:    &config.GoCache{Enabled: &enabled},
		Bazel: &config.CacheToggle{Enabled: &enabled},
	}}.EffectiveCache()

	return &spec
}

func casRequest(t *testing.T, service *CacheService, token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	service.ServeHTTP(response, req)

	return response
}

// AN OBJECT IS STORED ONLY UNDER THE DIGEST OF ITS OWN CONTENT, and read back
// exactly; an action result is stored as given, for the job's own clone.
func TestTheCASStoresOnlyContentUnderItsOwnDigest(t *testing.T) {
	t.Parallel()

	service, _, token, _ := casService(t, provider.TrustTrusted, goBazelCache(), &fakeCacheStore{})
	body := "compiled object"
	good := "/v1/cas/go/cas/" + digestOf(body)

	if got := casRequest(t, service, token, http.MethodPut, "/v1/cas/go/cas/"+digestOf("other"), body); got.Code != http.StatusBadRequest {
		t.Fatalf("a mislabelled object was stored: %d %s", got.Code, got.Body.String())
	}
	if got := casRequest(t, service, token, http.MethodGet, good, ""); got.Code != http.StatusNotFound {
		t.Fatalf("a missing object answered %d", got.Code)
	}
	if got := casRequest(t, service, token, http.MethodPut, good, body); got.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", got.Code, got.Body.String())
	}
	if got := casRequest(t, service, token, http.MethodGet, good, ""); got.Code != http.StatusOK ||
		got.Body.String() != body {
		t.Fatalf("GET = %d %q", got.Code, got.Body.String())
	}
	if got := casRequest(t, service, token, http.MethodPut, "/v1/cas/bazel/ac/"+digestOf("action"),
		"an action result"); got.Code != http.StatusOK {
		t.Fatalf("PUT ac = %d %s", got.Code, got.Body.String())
	}
	for _, path := range []string{"/v1/cas/npm/cas/" + digestOf(body), "/v1/cas/go/xx/" + digestOf(body),
		"/v1/cas/go/cas/" + strings.ToUpper(digestOf(body)), "/v1/cas/go/cas/../../x"} {
		if got := casRequest(t, service, token, http.MethodGet, path, ""); got.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", path, got.Code)
		}
	}
}

// A CACHE THE TIER DOES NOT ENABLE ATTACHES NOTHING.
func TestADisabledCASKindIsRefused(t *testing.T) {
	t.Parallel()

	legacy := config.Tier{}.EffectiveCache()
	storage := &fakeCacheStore{}
	service, _, token, _ := casService(t, provider.TrustTrusted, &legacy, storage)
	if got := casRequest(t, service, token, http.MethodGet, "/v1/cas/go/cas/"+digestOf("x"), ""); got.Code != http.StatusForbidden {
		t.Fatalf("a disabled Go cache answered %d", got.Code)
	}
	if len(storage.keys) != 0 {
		t.Errorf("a disabled cache touched storage: %v", storage.keys)
	}
}

// A TRUSTED JOB'S WRITES PUBLISH AS THEY ARE WHEN NOTHING MOVED, and, when
// another job published meanwhile, are merged into the newest generation, so
// both jobs' objects survive.
func TestACASVolumePublishesAndMergesIntoTheNewestGeneration(t *testing.T) {
	t.Parallel()

	for name, moved := range map[string]bool{"nothing moved": false, "another job published": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := &fakeCacheStore{}
			service, volumes, token, instance := casService(t, provider.TrustTrusted,
				goBazelCache(), storage)
			ours := "our object"
			if got := casRequest(t, service, token, http.MethodPut, "/v1/cas/go/cas/"+digestOf(ours), ours); got.Code != http.StatusOK {
				t.Fatalf("PUT = %d %s", got.Code, got.Body.String())
			}
			if moved {
				storage.current = "theirs"
				theirs := volumes.dir("/dev/rbd8")
				dir := filepath.Join(theirs, "cas", digestOf("their object")[:2])
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, digestOf("their object")),
					[]byte("their object"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if err := service.SettleCompleted(t.Context(), instance, true, dispatch.CacheAuthority{}); err != nil {
				t.Fatalf("SettleCompleted: %v", err)
			}
			if err := service.Close(t.Context(), instance); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := service.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}

			if storage.published != 1 || storage.snapshots != 1 || storage.current != "next" {
				t.Fatalf("snapshots/publications = %d/%d and current %q, want 1/1 and the candidate",
					storage.snapshots, storage.published, storage.current)
			}
			if !moved {
				return
			}
			merged := volumes.dir("/dev/rbd8")
			for _, body := range []string{ours, "their object"} {
				got, err := os.ReadFile(filepath.Join(merged, "cas", digestOf(body)[:2], digestOf(body)))
				if err != nil || !bytes.Equal(got, []byte(body)) {
					t.Errorf("the merged generation lacks %q: %v", body, err)
				}
			}
			if storage.discarded == 0 {
				t.Error("the job's own clone was not discarded after the merge")
			}
		})
	}
}

// A gRPC CALL REACHES THE REMOTE EXECUTION API ONLY AUTHENTICATED, carrying its
// session to the bazel volume; a tier without the bazel cache is refused there.
func TestAGRPCCallReachesTheBazelVolumeOfItsOwnSession(t *testing.T) {
	t.Parallel()

	legacy := config.Tier{}.EffectiveCache()
	for name, tc := range map[string]struct {
		spec    *config.CacheSpec
		bearer  bool
		reached bool
		off     bool
	}{
		"the bazel cache":      {spec: goBazelCache(), bearer: true, reached: true},
		"no bearer":            {spec: goBazelCache()},
		"a tier without bazel": {spec: &legacy, bearer: true, reached: true, off: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			service, _, token, _ := casService(t, provider.TrustTrusted, tc.spec, &fakeCacheStore{})
			var reached bool
			var opened error
			service.remoteAPI = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				volume, err := service.openRemoteAPIVolume(r.Context(), true)
				opened = err
				if err != nil {
					return
				}
				defer volume.Close()
				body := "a bazel blob"
				if err := volume.Put(r.Context(), reapi.TableCAS, digestOf(body), strings.NewReader(body)); err != nil {
					opened = err

					return
				}
				file, err := volume.Open(reapi.TableCAS, digestOf(body))
				if err != nil {
					opened = err

					return
				}
				_ = file.Close()
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs", nil)
			req.ProtoMajor, req.ProtoMinor = 2, 0
			req.Header.Set("Content-Type", "application/grpc")
			if tc.bearer {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			response := httptest.NewRecorder()
			service.ServeHTTP(response, req)

			if reached != tc.reached {
				t.Fatalf("the remote API was reached = %v, want %v (status %d)", reached, tc.reached,
					response.Code)
			}
			if !tc.reached {
				if response.Code != http.StatusUnauthorized {
					t.Errorf("an unauthenticated call answered %d", response.Code)
				}

				return
			}
			if tc.off != errors.Is(opened, reapi.ErrOff) || (!tc.off && opened != nil) {
				t.Errorf("opening the volume = %v, want off=%v", opened, tc.off)
			}
		})
	}
}

// WHAT EACH BUILD CACHE DID IS REPORTED WHEN THE SESSION ENDS: warm for one
// that served something it already held, cold for one used and found empty,
// unused for one the tier enabled and the guest never asked for, and nothing
// for one the tier does not enable.
func TestTheBuildCachesOutcomesAreReportedWhenTheSessionEnds(t *testing.T) {
	t.Parallel()

	enabled, disabled := true, false
	spec := config.Tier{Cache: &config.TierCache{
		Go:          &config.GoCache{Enabled: &enabled},
		Bazel:       &config.CacheToggle{Enabled: &enabled},
		Git:         &config.CacheToggle{Enabled: &enabled},
		StickyDisks: &config.CacheToggle{Enabled: &disabled},
	}}.EffectiveCache()
	service, _, token, instance := casService(t, provider.TrustTrusted, &spec, &fakeCacheStore{})
	observer := &recordingObserver{}
	service.SetCacheObserver(observer)

	if code := putObject(t, service, token, "go object"); code != http.StatusOK {
		t.Fatalf("PUT go = %d", code)
	}
	if code := casRequest(t, service, token, http.MethodGet, "/v1/cas/go/cas/"+digestOf("go object"), "").Code; code != http.StatusOK {
		t.Fatalf("GET go = %d", code)
	}
	if code := casRequest(t, service, token, http.MethodGet, "/v1/cas/bazel/cas/"+digestOf("absent"), "").Code; code != http.StatusNotFound {
		t.Fatalf("GET bazel = %d", code)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	calls := observer.recorded()
	if len(calls) == 0 {
		t.Fatal("nothing was reported")
	}
	got := calls[len(calls)-1].obs.BuildCaches
	want := alloc.BuildCaches{Go: alloc.BuildCacheWarm, Bazel: alloc.BuildCacheCold,
		Git: alloc.BuildCacheUnused}
	if got != want {
		t.Fatalf("build caches reported %+v, want %+v", got, want)
	}
}

// A STICKY DISK IS REPORTED COLD when its first attach found no generation, and
// WARM when it cloned one.
func TestAStickyDiskIsReportedColdOrWarm(t *testing.T) {
	t.Parallel()

	for want, current := range map[alloc.BuildCache]string{
		alloc.BuildCacheCold: "", alloc.BuildCacheWarm: "baseline",
	} {
		legacy := config.Tier{}.EffectiveCache()
		service, _, token, instance := casService(t, provider.TrustTrusted, &legacy,
			&fakeCacheStore{current: current})
		observer := &recordingObserver{}
		service.SetCacheObserver(observer)
		if got := cacheRequest(t, service, token, "/v1/volumes",
			map[string]any{"key": "npm", "size_bytes": int64(1 << 30)}); got.Code != http.StatusCreated {
			t.Fatalf("attach = %d %s", got.Code, got.Body.String())
		}
		if err := service.Close(t.Context(), instance); err != nil {
			t.Fatalf("Close: %v", err)
		}
		calls := observer.recorded()
		if got := calls[len(calls)-1].obs.Sticky; got != want {
			t.Errorf("a sticky disk over generation %q was reported %q, want %q", current, got, want)
		}
	}
}

// AN UNAUTHORISED DEFAULT-BRANCH JOB'S WRITES ARE DISCARDED.
func TestAnUnauthorisedJobsCASWritesAreDiscarded(t *testing.T) {
	t.Parallel()

	spec := goBazelCache()
	spec.Publish, spec.Owner, spec.Repository = config.CachePublishDefaultBranch, "acme", "api"
	storage := &fakeCacheStore{}
	service, _, token, instance := casService(t, provider.TrustUntrusted, spec, storage)
	body := "pull request object"
	if got := casRequest(t, service, token, http.MethodPut, "/v1/cas/go/cas/"+digestOf(body), body); got.Code != http.StatusOK {
		t.Fatalf("PUT = %d", got.Code)
	}
	pr := publishingAuthority()
	pr.PublishDefault = false
	if err := service.SettleCompleted(t.Context(), instance, true, pr); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if storage.published != 0 || storage.discarded != 1 {
		t.Fatalf("published %d, discarded %d; want the clone discarded", storage.published,
			storage.discarded)
	}
}

// ledgerPolicy answers the way the ledger does: it refuses a lookup that names
// no repository, and blocks while blocked is set.
type ledgerPolicy struct{ blocked atomic.Bool }

func (l *ledgerPolicy) CacheAllowed(_ context.Context, _ config.CacheKind, owner, repository string) (bool, error) {
	if owner == "" || repository == "" {
		return false, errors.New("cache policy lookup needs an owner and repository")
	}

	return !l.blocked.Load(), nil
}

func putObject(t *testing.T, service *CacheService, token, body string) int {
	t.Helper()

	return casRequest(t, service, token, http.MethodPut, "/v1/cas/go/cas/"+digestOf(body), body).Code
}

// finish completes the session's job with no authority, as a trusted pool's
// completion is, and closes it.
func finish(t *testing.T, service *CacheService, instance string) {
	t.Helper()

	if err := service.SettleCompleted(t.Context(), instance, true, dispatch.CacheAuthority{}); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// THE BEARER NEVER NAMES A MOUNT POINT, which every process on the host can
// read from the mount table; a session an older binary recorded keeps the
// token it mounted under, so its mounts are still found.
func TestNoMountPointNamesTheBearer(t *testing.T) {
	t.Parallel()

	service, volumes, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), &fakeCacheStore{})
	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	if len(volumes.targets) == 0 {
		t.Fatal("nothing was mounted")
	}
	for _, target := range volumes.targets {
		if strings.Contains(target, token) {
			t.Fatalf("mount point %s names the bearer", target)
		}
	}

	session := service.sessionOf(instance)
	record := filepath.Join(service.stateDir, token+".json")
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	legacy := strings.Replace(string(raw), `"path_id":"`+session.pathID+`",`, "", 1)
	if legacy == string(raw) {
		t.Fatal("the session record carries no path_id to remove")
	}
	if err := os.WriteFile(record, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", service.rootState,
		&fakeCacheStore{}, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	if got := reloaded.sessionOf(instance).pathID; got != token {
		t.Fatalf("a record without a path id mounts under %q, want its token", got)
	}
}

// A WRITE FINISHING WHILE THE CACHE LOOP RELEASES THE VOLUME NEVER DEADLOCKS:
// the transfer does not wait for the session lock the loop holds, and the loop
// gives up on a volume still in use and comes back for it.
func TestAWriteDuringReleaseDoesNotDeadlock(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	if code := putObject(t, service, token, "first"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	session := service.sessionOf(instance)
	handle, err := service.openCASHandle(t.Context(), session, config.CacheGo, true)
	if err != nil {
		t.Fatalf("openCASHandle: %v", err)
	}
	finish(t, service, instance)

	// THE LOOP HOLDS THE SESSION LOCK WHILE IT WAITS FOR THE VOLUME, so a
	// transfer holding the volume must finish without it.
	session.mu.Lock()
	stored := make(chan error, 1)
	go func() {
		stored <- handle.Put(t.Context(), reapi.TableCAS, digestOf("second"), strings.NewReader("second"))
	}()
	select {
	case err := <-stored:
		session.mu.Unlock()
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
	case <-time.After(5 * time.Second):
		session.mu.Unlock()
		t.Fatal("a transfer waited for the session lock while holding the volume")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := service.RetryClosed(ctx); err == nil {
		t.Fatal("the loop released a volume a transfer still holds")
	}
	handle.Close()

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.published != 1 {
		t.Fatalf("published %d, want the volume released and published once", storage.published)
	}
}

// DISABLING A CACHE STOPS A RUNNING JOB'S USE OF IT, not only the next job's.
func TestTheKillSwitchStopsACacheAlreadyInUse(t *testing.T) {
	t.Parallel()

	spec := goBazelCache()
	spec.Owner, spec.Repository = "acme", "api"
	service, _, token, _ := casService(t, provider.TrustTrusted, spec, &fakeCacheStore{})
	policy := &ledgerPolicy{}
	service.SetCachePolicy(policy)
	now := time.Now()
	service.now = func() time.Time { return now }

	if code := putObject(t, service, token, "allowed"); code != http.StatusOK {
		t.Fatalf("PUT before the block = %d", code)
	}
	policy.blocked.Store(true)
	if code := putObject(t, service, token, "within the age"); code != http.StatusOK {
		t.Fatalf("PUT within %s of the last answer = %d", casPolicyAge, code)
	}
	now = now.Add(casPolicyAge)
	if code := putObject(t, service, token, "after the block"); code != http.StatusForbidden {
		t.Fatalf("PUT after the block = %d, want 403", code)
	}
}

// A WRITE SURVIVES A RESTART BEFORE THE JOB COMPLETES: the node that reloads
// the session still knows the volume holds something, and publishes it when
// the completion authorises it.
func TestAWriteBeforeARestartIsStillPublished(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, volumes, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	if code := putObject(t, service, token, "written before the restart"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	reloaded, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", service.rootState,
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	reloaded.actionIO = volumes
	finish(t, reloaded, instance)
	if err := reloaded.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.current != "next" {
		t.Fatalf("current = %q, want the write made before the restart published", storage.current)
	}
}

// A BLOCK SET WHILE A PUBLICATION IS UNDER WAY STOPS IT before the pointer
// moves: the kill switch is asked again after the snapshot, not only before.
func TestABlockDuringPublicationStopsIt(t *testing.T) {
	t.Parallel()

	spec := goBazelCache()
	spec.Owner, spec.Repository = "acme", "api"
	policy := &ledgerPolicy{}
	storage := &fakeCacheStore{snapshotHook: func() { policy.blocked.Store(true) }}
	service, _, token, instance := casService(t, provider.TrustTrusted, spec, storage)
	service.SetCachePolicy(policy)
	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if storage.snapshots != 1 || storage.published != 0 {
		t.Fatalf("snapshots/publications = %d/%d, want the snapshot taken and nothing published",
			storage.snapshots, storage.published)
	}
}

// A TRUSTED-ONLY TIER WITH NO CACHE SCOPE PUBLISHES under the ledger's policy,
// which cannot answer for a session that names no repository.
func TestAnUnscopedTrustedCachePublishesUnderTheLedgersPolicy(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	service.SetCachePolicy(&ledgerPolicy{})
	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.current != "next" {
		t.Fatalf("current = %q, want the job's objects published", storage.current)
	}
}

// A DISCARD THAT FAILS KEEPS THE VOLUME'S RECORD, so the next pass discards it
// rather than leave it mapped and forgotten.
func TestAFailedDiscardIsRetried(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{discardFailures: 1}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	if code := putObject(t, service, token, "unpublished"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); err == nil {
		t.Fatal("RetryClosed reported nothing of a discard that failed")
	}
	session := service.sessionOf(instance)
	if session == nil || len(session.hosts) != 1 {
		t.Fatal("a failed discard dropped the volume's record")
	}
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.discarded != 2 {
		t.Fatalf("discard attempts = %d, want a retry after the failure", storage.discarded)
	}
}

// A MERGE THAT FAILS DISCARDS ITS CLONE OF THE NEWEST GENERATION as well as the
// job's own, because the clone was recorded before anything used it.
func TestAFailedMergeDiscardsItsClone(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, volumes, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	if code := putObject(t, service, token, "ours"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	storage.current = "theirs"
	volumes.failSuffix = ".merge"
	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.published != 0 || storage.current != "theirs" {
		t.Fatalf("a failed merge published: %d, current %q", storage.published, storage.current)
	}
	if storage.discarded != 2 {
		t.Fatalf("discards = %d, want the merge clone and the job's own", storage.discarded)
	}
}

// A FULL VOLUME REFUSES A WRITE with 507 and stores nothing, and the same write
// is taken once the volume has room again; the job builds either way.
func TestAFullVolumeRefusesAWrite(t *testing.T) {
	t.Parallel()

	service, _, token, _ := casService(t, provider.TrustTrusted, goBazelCache(), &fakeCacheStore{})
	if code := putObject(t, service, token, "before it filled"); code != http.StatusOK {
		t.Fatalf("PUT on a volume with room = %d", code)
	}

	service.casFill = 0
	if code := putObject(t, service, token, "once it filled"); code != http.StatusInsufficientStorage {
		t.Fatalf("PUT on a full volume = %d, want %d", code, http.StatusInsufficientStorage)
	}

	service.casFill = 1
	get := casRequest(t, service, token, http.MethodGet, "/v1/cas/go/cas/"+digestOf("once it filled"), "")
	if get.Code != http.StatusNotFound {
		t.Fatalf("GET of the refused object = %d, want %d: the full volume stored it", get.Code, http.StatusNotFound)
	}
	if code := putObject(t, service, token, "once it filled"); code != http.StatusOK {
		t.Fatalf("PUT once the volume has room = %d", code)
	}
}

// A FULL GENERATION IS NOT MERGED INTO FOREVER: a job that finds its clone
// past the fill line starts empty, and what it publishes replaces the full
// generation rather than being refused alongside it.
func TestAFullGenerationStartsOver(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{current: "full"}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	session := service.sessionOf(instance)
	service.casFill = 0
	session.mu.Lock()
	hv, err := service.casVolume(t.Context(), session, config.CacheGo)
	session.mu.Unlock()
	if err != nil {
		t.Fatalf("casVolume: %v", err)
	}
	if hv.Supersedes != "full" || storage.discarded != 1 {
		t.Fatalf("supersedes %q, discarded %d; want the full clone discarded and a fresh start",
			hv.Supersedes, storage.discarded)
	}
	service.casFill = 1
	if code := putObject(t, service, token, "after the reset"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.current != "next" || storage.cloned != 1 {
		t.Fatalf("current %q after %d clones; want the fresh volume published without a merge",
			storage.current, storage.cloned)
	}
}

// A FRESH START REPLACES ONLY THE GENERATION IT FOUND FULL: when another job
// published after it (another fresh start, say), its objects are merged into
// that publication, or the other job's work would vanish from the cache.
func TestAFreshStartMergesIntoANewerPublication(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{current: "full"}
	service, volumes, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	session := service.sessionOf(instance)
	service.casFill = 0
	session.mu.Lock()
	hv, err := service.casVolume(t.Context(), session, config.CacheGo)
	session.mu.Unlock()
	if err != nil || hv.Supersedes != "full" {
		t.Fatalf("casVolume: %v, supersedes %q; want a fresh start in place of full", err, hv.Supersedes)
	}
	service.casFill = 1
	if code := putObject(t, service, token, "after the reset"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	// THE NEWER PUBLICATION HOLDS AN OBJECT OF ITS OWN, on the device a clone of
	// it is given.
	storage.current = "another fresh start"
	theirs := volumes.dir("/dev/rbd8")
	if err := os.RemoveAll(theirs); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(theirs, "cas", digestOf("their object")[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, digestOf("their object")), []byte("their object"), 0o600); err != nil {
		t.Fatal(err)
	}
	cloned := storage.cloned
	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.cloned != cloned+1 || storage.published != 1 {
		t.Fatalf("%d clones and %d publications after the newer one; want it cloned and merged into",
			storage.cloned-cloned, storage.published)
	}
	if got := storage.publishExpected[0]; got != "another fresh start" {
		t.Fatalf("published over %q, want over the newer publication", got)
	}
	published := storage.snapshotVolumes[len(storage.snapshotVolumes)-1]
	if published.Device != "/dev/rbd8" {
		t.Fatalf("snapshotted %s, want the merge clone of the newer publication", published.Device)
	}
	for _, body := range []string{"after the reset", "their object"} {
		got, err := os.ReadFile(filepath.Join(volumes.dir(published.Device), "cas", digestOf(body)[:2], digestOf(body)))
		if err != nil || !bytes.Equal(got, []byte(body)) {
			t.Errorf("the published generation lacks %q: %v", body, err)
		}
	}
}

// A SESSION A RESTART RECOVERED REPORTS ONLY WHAT IT CAN VOUCH FOR: a warm
// cache stays warm whatever the rest of the job did, and nothing lower does,
// because the part of the job before the restart may have outranked it.
func TestARecoveredSessionReportsOnlyWhatItCanVouchFor(t *testing.T) {
	t.Parallel()

	session := &cacheSession{recovered: true, cache: goBazelCache()}
	noteBuildCache(session, config.CacheGo, alloc.BuildCacheWarm)
	noteBuildCache(session, config.CacheBazel, alloc.BuildCacheCold)
	got := settledBuildCaches(session)
	if got.Go != alloc.BuildCacheWarm || got.Bazel != "" || got.Git != "" {
		t.Fatalf("a recovered session reported %+v, want only the warm cache", got)
	}

	live := &cacheSession{cache: gitCacheSpecForTest(), gitPending: 1}
	if got := settledBuildCaches(live); got.Git != "" {
		t.Fatalf("a git refresh in flight was reported %q, want nothing yet", got.Git)
	}
}

func gitCacheSpecForTest() *config.CacheSpec {
	enabled := true
	spec := config.Tier{Cache: &config.TierCache{Git: &config.CacheToggle{Enabled: &enabled}}}.EffectiveCache()

	return &spec
}

// A FAILED ATTACH IS NOT RETRIED BY EVERY REQUEST. A build asks for objects by
// the thousand and an attach takes the site's one cache index lock; retried per
// request, one failure starved every other session's cache work, the Docker
// image store a guest's runner waits on among it (#320). The kind is refused
// without touching storage until casAttachBackoff passes, then tried once more.
func TestAFailedCASAttachIsNotRetriedUntilTheBackoffPasses(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{createErr: errors.New("ceph: wait for the cache index lock: context canceled")}
	service, _, token, _ := casService(t, provider.TrustTrusted, goBazelCache(), storage)

	now := time.Date(2026, 10, 3, 5, 40, 0, 0, time.UTC)
	service.now = func() time.Time { return now }

	body := "compiled object"
	path := "/v1/cas/go/cas/" + digestOf(body)

	// 503 AND NOTHING ELSE: the Go helper reads it as a miss and keeps asking,
	// while a 403 would turn the remote cache off for the rest of the build.
	for i := range 10 {
		if got := casRequest(t, service, token, http.MethodGet, path, ""); got.Code != http.StatusServiceUnavailable {
			t.Fatalf("request %d answered %d, want 503", i, got.Code)
		}
	}

	if len(storage.keys) != 1 {
		t.Fatalf("storage was asked to attach %d time(s) for 10 requests inside the backoff, want 1",
			len(storage.keys))
	}

	now = now.Add(casAttachBackoff - time.Second)
	if got := casRequest(t, service, token, http.MethodGet, path, ""); got.Code != http.StatusServiceUnavailable ||
		len(storage.keys) != 1 {
		t.Fatalf("a second before the backoff passed: %d, %d attach(es); want 503 and still 1",
			got.Code, len(storage.keys))
	}

	storage.createErr = nil
	now = now.Add(time.Second)

	if got := casRequest(t, service, token, http.MethodPut, path, body); got.Code != http.StatusOK {
		t.Fatalf("once the backoff passed and storage recovered, PUT = %d %s", got.Code, got.Body.String())
	}
	if got := casRequest(t, service, token, http.MethodGet, path, ""); got.Code != http.StatusOK ||
		got.Body.String() != body {
		t.Fatalf("GET after recovery = %d %q", got.Code, got.Body.String())
	}
	// THE FAKE RECORDS A KEY FOR EVERY CLONE AND EVERY CREATE THAT SUCCEEDS: the
	// failed attach inside the backoff is one clone miss, and the one after it a
	// clone miss and the create it fell back to. Exactly one attempt after the
	// backoff, then, is three keys and one volume created.
	if len(storage.keys) != 3 || storage.created != 1 {
		t.Fatalf("storage saw %d key(s) and created %d volume(s), want 3 and 1: one failed attach "+
			"inside the backoff and one after it", len(storage.keys), storage.created)
	}
}

// A MOUNT THAT REPORTED FAILURE IS STILL UNMOUNTED BEFORE ITS VOLUME GOES. A mount
// command killed by its context can finish in the kernel; on 2026-11-06 one left a
// Go cache volume mounted that the node recorded as never mounted, so its release
// skipped the unmount and the discard could not unmap the device, for hours.
func TestAVolumeWhoseMountReportedFailureIsUnmountedBeforeItIsDiscarded(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, volumes, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	volumes.mountedButFailedSuffix = "/go"

	body := "compiled object"
	if got := casRequest(t, service, token, http.MethodGet, "/v1/cas/go/cas/"+digestOf(body), ""); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET with the mount reported failed = %d, want 503", got.Code)
	}
	volumes.mu.Lock()
	targets := slices.Clone(volumes.targets)
	volumes.mu.Unlock()
	if len(targets) != 1 {
		t.Fatalf("mounted %v, want the one Go cache target", targets)
	}
	if mounted, err := volumes.Mounted(t.Context(), targets[0]); err != nil || !mounted {
		t.Fatalf("the reported-failed mount is not standing in as mounted (%v, %v); the test proves nothing", mounted, err)
	}

	finish(t, service, instance)
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if mounted, err := volumes.Mounted(t.Context(), targets[0]); err != nil || mounted {
		t.Fatalf("the volume is still mounted at %s after its session closed (%v, %v)", targets[0], mounted, err)
	}
	if storage.discarded != 1 {
		t.Fatalf("discarded %d volume(s), want the job's one", storage.discarded)
	}
}

// A PUBLICATION THAT FINDS ITS KEY'S WRITER HELD WAITS FOR A LATER PASS rather
// than being abandoned: the jobs of one run end together, and abandoned, every
// one but the first lost its writes (#689).
func TestAPublicationWhoseWriterIsHeldWaitsItsTurn(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{heldRefusals: 1, heldHolder: "billet-other/go"}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)
	ours := "our object"
	if got := casRequest(t, service, token, http.MethodPut, "/v1/cas/go/cas/"+digestOf(ours), ours); got.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", got.Code, got.Body.String())
	}
	if err := service.SettleCompleted(t.Context(), instance, true, dispatch.CacheAuthority{}); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.published != 0 || storage.discarded != 0 {
		t.Fatalf("with the writer held, the pass published %d and discarded %d, want neither",
			storage.published, storage.discarded)
	}

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}
	if storage.published != 1 || storage.current != "next" {
		t.Fatalf("the next pass published %d and current is %q, want the job's writes published",
			storage.published, storage.current)
	}
}
