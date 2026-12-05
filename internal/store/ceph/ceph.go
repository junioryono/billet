// Package ceph reaches the RBD pools a site keeps.
//
// billet drives Ceph through the `rbd` COMMAND rather than through librados, and
// that is a decision rather than an omission. The Go binding is cgo over
// librados, which would end the single static binary and the cross-build matrix
// in one move — the same reason `mattn/go-sqlite3` is banned here — and billet
// already treats Ceph the way it treats Docker and Tart: an external dependency
// an operator installs. What it costs is that every call is a process, so this
// package is for operations measured in tens per job, never per block.
//
// The same client owns golden-image roots and cache generations. Cache publication
// is fenced and pointer-based; a failed commit leaves the old generation readable.
package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/blockfs"
)

// DefaultTimeout bounds one rbd invocation.
//
// A CLUSTER THAT IS NOT THERE DOES NOT REFUSE, IT WAITS. librados retries a
// monitor it cannot reach for minutes, so an unreachable cluster with no bound
// here is `billet check` hanging with no output rather than telling an operator
// which pool it could not read.
const DefaultTimeout = 15 * time.Second

// MapTimeout bounds one `rbd device map`, which waits for the kernel client and
// udev to create the device and so slows with the host's load, not the cluster's.
// Measured on the reference deployment's Linux node on 2026-10-03, through a
// restart's relaunch of 26 guests: 0.21s idle, commonly 4-13s at a load average
// of 25-38, 17.83s at worst, past DefaultTimeout, while `rbd ls` and lock calls
// stayed under 0.1s. A map cut short there failed the launch, and the kernel
// finished it anyway, leaving a mapping nothing tracked.
const MapTimeout = 60 * time.Second

// mapRequestTimeout is the kernel client's osd_request_timeout on every device
// billet maps: an OSD request still unanswered after it fails with ETIMEDOUT
// rather than waiting for ever.
//
// A MAPPED DEVICE OTHERWISE HOLDS ITS HOST UNTIL THE OSDS RETURN, AND ON A HOST
// THAT RUNS ITS OWN OSDS THEY CANNOT. An OSD's start runs ceph-volume, whose
// `lvs` reads every block device, the ones billet mapped too, and a read waits
// for its device's writeback, which waits for the OSDs. On 2026-11-13 a libc6
// upgrade restarted the reference deployment's two OSDs that way and neither came
// back for nine hours. Measured the same day on kernel 7.0 against Ceph 19.2.3 and
// 20.2.0, with the only OSD stopped: with the timeout at 30s the direct read
// failed ETIMEDOUT after 31s and the device worked again once the OSD returned;
// without it a buffered write alone sat in D state until the OSD came back; and a
// 10s restart under 30s lost nothing. Five minutes is many times an ordinary OSD
// restart (a stop of 7.5s and a start of about 12s on the reference deployment),
// so only an outage longer than that fails a job's IO, and a host whose OSDs wait
// on a device billet mapped frees itself within it.
const mapRequestTimeout = 5 * time.Minute

// Client runs the ceph client commands against one site's pools.
//
// TWO BINARIES, ONE PACKAGE. `rbd` addresses images and `ceph` answers for the
// cluster itself, and ceph-common ships both — so a host that has one has the
// other, and a missing binary is one diagnostic rather than two.
type Client struct {
	cfg config.CephConfig
	// sysfs is where the kernel's tables are read, "" meaning /sys; only a test sets
	// it (withSysfs), and readSysfs how an attribute there is read, nil meaning
	// os.ReadFile (withSysfsReader), for the answers kernfs gives a node it removes.
	sysfs     string
	readSysfs func(path string) ([]byte, error)
	// workspaceLock is the host-wide lock of one workspace's checkout, nil for none
	// (WithWorkspaceVolumeLock).
	workspaceLock func(ctx context.Context, name string) (func(), error)
	// openDevice holds a device open, nil meaning os.Open; only a test sets it
	// (withDeviceOpener).
	openDevice func(path string) (io.Closer, error)
	bin        string // rbd
	ceph       string
	run        runner
	wait       time.Duration
	// cacheLockRetry overrides the cache-index contention retry delay. Zero means
	// the production delay; only a test sets it, for the reason withRunner exists.
	cacheLockRetry time.Duration
	// cacheLockElapsed replaces elapsed wall time while cache-index contention is
	// tested. Production always uses time.Since so retry and acquisition time stay
	// on one monotonic clock.
	cacheLockElapsed func() time.Duration

	// observation shortens the publish-lock liveness window. Zero means the real
	// one; only a test sets it, for the reason withRunner exists.
	observation time.Duration
	verify      filesystemVerifier

	// halfRemoved remembers when each cache image finishHalfRemoved found
	// unopenable was first seen so, which a second sighting requires.
	halfRemovedMu sync.Mutex
	halfRemoved   map[string]time.Time
	// halfRemovedResume is the last image a finishHalfRemoved pass cut short by
	// halfRemovedBudget reached, so the next pass begins after it. Under
	// halfRemovedMu.
	halfRemovedResume string
	// openable remembers when finishHalfRemoved last found each cache image
	// openable, so the next `rbd info` waits openableRecheck. Under halfRemovedMu.
	openable map[string]time.Time
	// purgeSlot serialises PurgeTrash passes: a pass holds its one token, and a
	// caller waiting for it can still be cancelled.
	purgeSlot chan struct{}
	// checkSlot serialises every read-only map of a generation's snapshot, from
	// the map to the unmap; generationMapSlot, shared by every Client in the
	// process, outside tests. See withGenerationMap.
	checkSlot chan struct{}
	// mapLock is the file whose flock extends checkSlot to every process on the
	// host, empty for none; see WithGenerationMapLock.
	mapLock string
	// damaged checks a mapped generation's filesystem; checkDamage outside tests.
	damaged func(ctx context.Context, device string) (bool, error)
	// machine is this host as `uname -m` spells it, which a generation's ArchKey
	// is held to wherever one is resolved.
	machine string
	// readProbe reads the head of archProbePath on a mapped root filesystem;
	// readProbeWithDebugfs outside tests.
	readProbe func(ctx context.Context, device string) ([]byte, error)
	// read is the machine LearnArchitectures read of each generation, by
	// image@generation, with the snapshot id it was read from, which this
	// client's next import records under its lock.
	readMu sync.Mutex
	read   map[string]archRead
	// trashHeld remembers each trash entry a deletion found still read by a
	// copy-on-write child, so PurgeTrash asks again only when trashHeldDue says.
	trashHeldMu sync.Mutex
	trashHeld   map[string]trashHold
	// cacheRemovals counts the cache images this client removed with `rbd rm`, the
	// event that can free a trash entry a child held.
	cacheRemovals atomic.Uint64
	// claimsUnsettled says a purge may have left one of this client's trash claims in the pool
	// (trashclaim.go): true from the start, so a pass after a crash looks for one, and again
	// whenever a claim is made, until a pass finds none. claimsReported are claims a pass found
	// not their entry, said once and then left; claimOwner is what this client claims under, if
	// it is not its map owner.
	claimsUnsettled atomic.Bool
	claimsReported  map[string]bool
	claimOwner      string
	// rootPurges counts the root disks this client's purges deleted from the trash: a
	// reclaimed golden's children are its forks' root disks, which leave that way.
	rootPurges atomic.Uint64
	// yield replaces the reap's pause between generations, and waitObserve its watch
	// of a publication's waiting token; only a test sets them.
	yield       func(context.Context) error
	waitObserve func(context.Context) error
	// purgeWorkers is how many trash deletions PurgeTrash runs at once.
	purgeWorkers int
	// ioPressure reads how starved the host is for IO, which each purge deletion
	// waits out (waitForQuietIO), and pause is how it waits. Nil reads nothing and
	// paces nothing.
	ioPressure func() (float64, bool)
	pause      func(ctx context.Context, d time.Duration) bool
	// clock replaces time.Now for finishHalfRemoved, an eviction round's lock
	// budget and pressure's deferrals; only a test sets it.
	clock func() time.Time

	// sessions reads which images the node's cache sessions name, for Evict.
	sessions func() (func(name string) bool, error)

	// owner names the node this client maps writable volumes for, written on each
	// before it is mapped (markMapper); empty writes nothing and sweeps nothing.
	owner string

	// mapSightings is when a SweepKernelMappings pass first found each mapping
	// it holds unaccounted, keyed by device and image; under mapSightingsMu.
	mapSightingsMu sync.Mutex
	mapSightings   map[string]time.Time

	// evictResume is the last generation an eviction pass cut short by its lock
	// budget reached, so the next pass begins after it; sweepResume is the same for
	// the superseded sweep, kept apart so neither moves the other's.
	evictMu     sync.Mutex
	evictResume string
	sweepResume string
	// foreignCandidates are the unrecorded generation images this process read another
	// node's name, or none, on as their maker, under evictMu: never this node's to judge
	// (#1523).
	foreignCandidates map[string]bool
	// poolFill is the cache pool's fill past which pressure evicts, 0 to 1, zero meaning
	// pressureFill (WithPoolFillPercent, #1524).
	poolFill float64
	// evictSettle is how long EvictTo waits before it reads the pool again, zero
	// meaning evictToSettle; a test's is short.
	evictSettle time.Duration
	// clusterClock is the last reading of the cluster's clock the candidates' judgement
	// took, at clusterClockAt by this process's clock, under evictMu.
	clusterClock   time.Time
	clusterClockAt time.Time
	// pressureDeferred is when each generation pressure could not remove may be
	// tried again, so failures at the front of its order cannot spend every
	// sweep's budget; pressureTried is what the sweep in hand tried and has not
	// removed, deferred when it ends. Both under evictMu.
	pressureDeferred map[string]time.Time
	pressureTried    map[string]bool
	// pressureLineage is, for each generation of a key proved published by a
	// removal pressure made (lineageKey), when pressure learnt it: the lineage it
	// may take with no pointer naming it, and nothing else no pointer names is;
	// under evictMu.
	pressureLineage map[string]time.Time

	// lockImages holds the advisory-lock images a `lock add` has proved exist, so a
	// retry skips the `rbd create` that could only fail.
	lockImages sync.Map
	// abandoned holds the lock cookies this process gave up on without knowing
	// whether Ceph holds them, keyed by abandonKey, valued by when.
	abandoned sync.Map

	// undoBackoff is the wait before an undo of a half-done golden publication is
	// tried again (undo); a test sets it to zero.
	undoBackoff time.Duration

	// stream runs rbd with its output written to a writer (execStreamer); a test
	// stands in for it.
	stream streamer
}

func (c *Client) now() time.Time {
	if c.clock != nil {
		return c.clock()
	}

	return time.Now()
}

// runner executes one rbd invocation. A seam, so a test can assert the ARGUMENTS
// billet builds — which is where the mistakes are — without a cluster.
type runner func(ctx context.Context, bin string, args []string) ([]byte, error)

type exitCoder interface {
	ExitCode() int
}

func exitedWith(err error, code int) bool {
	// errors.As RATHER THAN errors.AsType, because exitCoder is a BEHAVIOURAL
	// interface — it has ExitCode and no Error — and AsType's type parameter is
	// constrained to error. Asking "does anything in this chain report an exit
	// code" is what this needs, and errors.As is the only one that can express it.
	var exitError exitCoder

	//nolint:forbidigo // exitCoder has no Error method, so errors.AsType cannot take it.
	return errors.As(err, &exitError) && exitError.ExitCode() == code
}

// Option configures a Client.
type Option func(*Client)

// withObservation shortens how long TakePublishLock watches a held lock for signs
// of life. Unexported for the same reason withRunner is.
func withObservation(d time.Duration) Option {
	return func(c *Client) { c.observation = d }
}

// withRunner replaces process execution. Unexported because its parameter is:
// an exported option nothing outside this package can construct is a worse API
// than one that is honestly package-private.
// A fake runner is serial: it purges the trash with one worker, because the
// fakes and the closures tests wrap them in are not safe for concurrent calls.
// withPurgeWorkers, given after it, says otherwise for a runner that is.
func withRunner(r runner) Option {
	return func(c *Client) {
		if r != nil {
			c.run = r
			c.purgeWorkers = 1
			// AND READS NOTHING OF THE HOST IT RUNS ON: a test's purge must not wait
			// on whatever the machine running the suite is doing.
			c.ioPressure = nil
		}
	}
}

// withSysfs reads the kernel's tables under dir instead of /sys.
func withSysfs(dir string) Option {
	return func(c *Client) { c.sysfs = dir }
}

// WithWorkspaceVolumeLock takes lock, the host-wide lock of one workspace's checkout
// that its provider takes around every map, unmap and discard of it, before the purge
// lets go of a trashed checkout's mapping. A client without one leaves such a mapping
// to one that has it, rather than unmap it beside a discard asked again.
func WithWorkspaceVolumeLock(lock func(ctx context.Context, name string) (func(), error)) Option {
	return func(c *Client) { c.workspaceLock = lock }
}

// withSysfsReader reads the kernel's attributes through read instead of os.ReadFile.
func withSysfsReader(read func(path string) ([]byte, error)) Option {
	return func(c *Client) { c.readSysfs = read }
}

// withDeviceOpener holds devices open through open instead of os.Open.
func withDeviceOpener(open func(path string) (io.Closer, error)) Option {
	return func(c *Client) { c.openDevice = open }
}

// withIOPressure gives the purge a pressure reader and a pause of a test's own;
// only a test sets it, after withRunner.
func withIOPressure(read func() (float64, bool), pause func(context.Context, time.Duration) bool) Option {
	return func(c *Client) {
		c.ioPressure = read
		c.pause = pause
	}
}

// withPurgeWorkers sets how many trash deletions run at once; only a test sets it.
func withPurgeWorkers(n int) Option {
	return func(c *Client) { c.purgeWorkers = n }
}

// WithCacheSessions gives Evict a reader of the node's cache sessions, asked once
// per pass before it moves an expired writable volume to the trash. Without one,
// Evict keeps every writable volume and reports that it did.
func WithCacheSessions(read func() (func(name string) bool, error)) Option {
	return func(c *Client) { c.sessions = read }
}

// WithMapOwner names the node this client maps writable cache volumes for: its
// deployment identity and node name. Create and Clone record it on each volume
// before mapping it, and SweepKernelMappings unmaps only a volume that names it,
// since another identity on the same host maps volumes this node's sessions
// cannot know about.
func WithMapOwner(owner string) Option {
	return func(c *Client) { c.owner = strings.TrimSpace(owner) }
}

// WithClaimOwner names what this client's purge claims trash entries under (trashclaim.go),
// for a client that maps no writable volumes and so has no map owner: unique to the node and
// the client, since a client finishes only the claims its own name tags.
func WithClaimOwner(owner string) Option {
	return func(c *Client) { c.claimOwner = strings.TrimSpace(owner) }
}

// WithTimeout bounds one invocation.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.wait = d
		}
	}
}

// WithBinary names the rbd executable, skipping the PATH lookup.
func WithBinary(path string) Option {
	return func(c *Client) {
		if strings.TrimSpace(path) != "" {
			c.bin = strings.TrimSpace(path)
		}
	}
}

// WithCephBinary names the ceph executable, skipping the PATH lookup.
func WithCephBinary(path string) Option {
	return func(c *Client) {
		if strings.TrimSpace(path) != "" {
			c.ceph = strings.TrimSpace(path)
		}
	}
}

// ErrNoClient is returned when the ceph client commands are not installed.
var ErrNoClient = errors.New("the ceph client commands are not on PATH")

// New returns a client for the pools this configuration names.
//
// IT RE-APPLIES config.CheckCeph, because this constructor is exported and cannot
// assume its configuration came through config.Load. Two of those rules are load
// bearing HERE and not only there. A pool name is half of the POSITIONAL
// `pool/image` specs billet builds, where rbd reads a leading dash as an option it
// does not recognise — measured, and NOT true of `-p`, which consumes whatever
// token follows it. And an identity of `admin` would hand this process a key that
// can delete the pools it is only meant to read.
func New(cfg config.CephConfig, opts ...Option) (*Client, error) {
	if errs := config.CheckCeph(cfg); len(errs) > 0 {
		return nil, fmt.Errorf("ceph: %w", errors.Join(errs...))
	}

	c := &Client{cfg: cfg, run: execRunner, wait: DefaultTimeout, verify: verifyWrittenBack,
		purgeWorkers: trashPurgeWorkers, ioPressure: readHostIOPressure, pause: sleepFor,
		purgeSlot: make(chan struct{}, 1), checkSlot: generationMapSlot, damaged: checkDamage,
		machine: config.HostMachine(runtime.GOARCH), readProbe: readProbeWithDebugfs,
		undoBackoff: undoBackoff, stream: execStreamer}
	for _, opt := range opts {
		opt(c)
	}

	for _, want := range []struct {
		name string
		into *string
	}{{"rbd", &c.bin}, {"ceph", &c.ceph}} {
		if *want.into != "" {
			continue
		}

		bin, err := exec.LookPath(want.name)
		if err != nil {
			return nil, fmt.Errorf("%w: billet drives ceph through them rather than linking "+
				"librados, so a node needs the ceph client package installed (ceph-common on "+
				"debian and ubuntu): %w", ErrNoClient, err)
		}

		*want.into = bin
	}

	c.claimsUnsettled.Store(true)

	return c, nil
}

// Report is what a reachability check learned.
type Report struct {
	// User is the identity the invocations authenticated as, without the `client.`
	// prefix. It comes from the configuration rather than from the cluster — Ceph
	// does not echo it back — so it says who billet asked AS, not who answered.
	User string
	// MinCompatClient is the oldest client release the cluster admits. It is one
	// half of what decides the clone format; the other half is per pool, in
	// Pool.CloneFormat.
	MinCompatClient string
	// CloneV2 reports whether a snapshot can be cloned WITHOUT being protected —
	// and, the half that matters, removed while a clone of it is still live.
	CloneV2 bool
	// Pools describes each pool billet was pointed at, in the order it names them.
	Pools []Pool
}

// Pool is one pool billet uses, and what the cluster says about it.
type Pool struct {
	// Name and Purpose are what the config called it and what billet keeps there.
	Name    string
	Purpose string
	// Images is a count rather than a list: this goes on an operator's terminal,
	// and a site with a thousand cache volumes should not print a thousand lines.
	Images int
	// Size and MinSize are the replication the operator chose. Zero means the
	// cluster did not say, which is reported rather than guessed at.
	Size    int
	MinSize int
	// CloneFormat is rbd_default_clone_format AS THIS POOL SEES IT.
	//
	// PER POOL, because it can be set per pool: `rbd config pool set billet-cache
	// rbd_default_clone_format 1` leaves the image pool reporting `auto` while
	// clones in the cache pool fail with `(22) Invalid argument` — measured. Both
	// pools hold clones (root clones in one, cache generations in the other), so
	// reading one and calling it the cluster's answer is the same proxy mistake one
	// level down.
	CloneFormat string
	// CloneFormatSource is where that value came from — `pool` for an override on
	// the pool, `config` for one set cluster-wide — because it decides which
	// command removes it.
	CloneFormatSource string
}

// ErrCloneV1 is returned when the cluster would clone a snapshot the old way.
//
// IT IS A REFUSAL RATHER THAN A NOTE, and the reason is when the cost lands. On a
// clone-v1 cluster a snapshot must be PROTECTED before it can be cloned, and a
// protected snapshot with a live clone can be neither unprotected nor removed —
// so a cache generation that any running job holds a clone of is undeletable, and
// eviction is blocked by ordinary traffic rather than by anything wrong. Nothing
// in billet clones yet, which is exactly why this is the moment to say so: the fix
// is one command on an empty cluster, and the same fix after a fleet has been
// built on it is a full pool and a debugging session that starts nowhere near
// here.
var ErrCloneV1 = errors.New("this cluster would clone snapshots the old way, which makes a cache " +
	"generation undeletable while any job holds a clone of it")

// CheckReachable proves this host can act on its ceph configuration.
//
// THE SAME DISTINCTION checkEC2Credentials MAKES, one backend over. Config
// validation proves the block is coherent, and coherence is not what an operator
// running `billet check` is asking: a node whose keyring is missing, whose monitor
// is unreachable, or whose pool was never created validates perfectly and then
// fails on the first job of the day, with a librados error that names none of
// those.
//
// IT IS A READ, and the caller must say so. Listing a pool proves the monitors
// answered, the keyring authenticated and the pool exists; it proves nothing about
// permission to CREATE, clone or remove an image, which is what a launch actually
// does.
func (c *Client) CheckReachable(ctx context.Context) (Report, error) {
	report := Report{User: c.cfg.User}

	for _, p := range []Pool{
		{Name: c.cfg.ImagePool, Purpose: "golden images and per-job root clones"},
		{Name: c.cfg.CachePool, Purpose: "cache volumes"},
	} {
		images, err := c.list(ctx, p.Name)
		if err != nil {
			return Report{}, err
		}

		p.Images = images
		report.Pools = append(report.Pools, p)
	}

	// THE CLUSTER'S OWN CONFIGURATION, which is a different question from whether
	// this host can reach it — and the one that decides whether the storage layer
	// can ever reclaim anything.
	release, err := c.minCompatClient(ctx)
	if err != nil {
		return Report{}, err
	}

	report.MinCompatClient = release

	// EVERY POOL, not the first one. The clone format can be set per pool, and both
	// of these hold clones — root clones in one, cache generations in the other —
	// so a cluster where only the cache pool is forced to v1 has exactly the
	// undeletable-generation problem this check exists to catch.
	var v1 []string

	for i := range report.Pools {
		configured, source, err := c.cloneFormat(ctx, report.Pools[i].Name)
		if err != nil {
			return Report{}, err
		}

		report.Pools[i].CloneFormat, report.Pools[i].CloneFormatSource = configured, source

		format, err := EffectiveCloneFormat(release, configured)
		if err != nil {
			return Report{}, fmt.Errorf("ceph: %w", err)
		}

		if format == 1 {
			v1 = append(v1, report.Pools[i].Name)
		}
	}

	report.CloneV2 = len(v1) == 0

	sizes, err := c.poolSizes(ctx)
	if err != nil {
		return Report{}, err
	}

	// NO PRESENCE CHECK, because the zero value already means what absence means. A
	// pool the cluster did not describe comes back size 0, which the report renders
	// as "replication unknown" — writing `if ok` around it would be a guard whose
	// mutation survives, because both branches produce the same answer.
	for i := range report.Pools {
		s := sizes[report.Pools[i].Name]
		report.Pools[i].Size, report.Pools[i].MinSize = s.Size, s.MinSize
	}

	if !report.CloneV2 {
		return report, fmt.Errorf("%w: %s", ErrCloneV1, strings.Join(cloneV1Causes(release, report), "; and "))
	}

	return report, nil
}

// beforeMimic is every Ceph release older than the one that introduced clone v2.
//
// THE CLOSED HALF OF THE LIST, deliberately. A set of releases at-or-after mimic
// would go stale on the next Ceph release and start refusing correct clusters,
// while the set BEFORE mimic can never grow — Ceph is not going to ship a release
// older than one from 2018. So an unrecognised NAME is treated as newer, which is
// the only direction that stays true without maintenance.
//
// Measured against Ceph 20.2.3 rather than remembered: every name here is one the
// cluster accepts for `osd set-require-min-compat-client`, and a name it does not
// know is refused with "is not recognized", so this is the complete set of answers
// that can mean "older than mimic".
var beforeMimic = map[string]bool{
	"argonaut": true, "bobtail": true, "cuttlefish": true, "dumpling": true,
	"emperor": true, "firefly": true, "giant": true, "hammer": true,
	"infernalis": true, "jewel": true, "kraken": true, "luminous": true,

	// NOT A RELEASE, AND NOT GARBAGE EITHER. `unknown` is the zero value of Ceph's
	// release enum, and `osd set-require-min-compat-client unknown` is refused —
	// measured — so it can only arrive from Ceph, meaning the cluster was never
	// told which clients it admits. A cluster that was never told takes the old
	// clone format, so it belongs here rather than in an error: the operator gets
	// the same one-command remedy as a cluster that was told `luminous`, which is
	// the thing they actually need. Refusing it as unclassifiable instead sent them
	// to a diagnostic about billet not understanding their cluster.
	"unknown": true,
}

// releaseName is the shape of a Ceph release: a short lowercase word. Every
// release from argonaut to tentacle is one, and the naming convention has not
// varied in fifteen years.
//
// A SHAPE CHECK IS NOT PEDANTRY HERE, because "anything I do not recognise is
// newer than mimic" is a fail-OPEN rule and this is what bounds what can walk
// through it. Without it, whatever the binary at that path happened to print —
// a megabyte of output, a usage message, an error from a different program — is
// read as a release newer than mimic and the check passes.
var releaseName = regexp.MustCompile(`^[a-z]{3,20}$`)

// ErrUnclassifiedRelease is returned when the cluster's answer is not a release
// billet can place relative to mimic.
//
// `unknown` is the case that matters and it is not hypothetical: it is the zero
// value of Ceph's release enum, and `osd set-require-min-compat-client unknown` is
// REFUSED — measured — so it is a value that can only arrive from Ceph itself,
// never from an operator who chose it. Which is exactly why it must not be read as
// "some release newer than mimic": it means the cluster has not been told, and a
// cluster that has not been told defaults to the old clone format.
var ErrUnclassifiedRelease = errors.New("the cluster's minimum client release is not one billet " +
	"can place relative to mimic")

// EffectiveCloneFormat resolves what rbd will ACTUALLY do from the two settings
// that decide it.
//
// THE FLOOR ALONE IS A PROXY, AND IT IS DEFEATED BY ONE CONFIG KEY. `auto` — the
// default — means "v2 if the cluster admits mimic or later", which is where the
// release rule applies. But `rbd_default_clone_format` can be set outright, and
// then it wins: measured, a cluster whose floor is mimic and whose clone format is
// forced to 1 refuses to clone an unprotected snapshot with
// `rbd: clone error: (22) Invalid argument`. Checking the floor and calling it
// "this cluster clones the new way" would have been a green preflight beside the
// exact failure the preflight exists to prevent.
func EffectiveCloneFormat(minCompatClient, configured string) (int, error) {
	switch strings.TrimSpace(configured) {
	case "1":
		return 1, nil
	case "2":
		return 2, nil
	case "", "auto":
		// The default, and the case where the floor decides.
	default:
		// BOUNDED, because this arrived as a value inside successfully-parsed JSON
		// from a binary billet did not write. Parsing something does not make its
		// contents safe to put on a terminal, and the package refuses to echo
		// unparseable output for exactly the same reason.
		return 0, fmt.Errorf("rbd_default_clone_format is %s, which is not auto, 1 or 2",
			bounded(configured))
	}

	release := strings.ToLower(strings.TrimSpace(minCompatClient))
	if !releaseName.MatchString(release) {
		return 0, fmt.Errorf("%w: %s", ErrUnclassifiedRelease, bounded(release))
	}

	if beforeMimic[release] {
		return 1, nil
	}

	return 2, nil
}

// bounded renders a value that came from another program, capped and quoted.
//
// The package's rule is that output billet cannot parse is never echoed. A value
// that DID parse is not thereby safe: it arrived inside json a binary billet does
// not control, and a megabyte of it in an error string reaches the same terminal.
func bounded(v string) string { return blockfs.Bounded(v) }

// minCompatClient asks the cluster which client releases it admits.
//
// NO --format json FOR THIS ONE. The mon answers it as a bare string whatever the
// formatter says — measured — so asking for json buys nothing and would make a mon
// that DID honour it answer `"luminous"` with quotes, which the release shape then
// refuses. Refusing is the safe direction, but not asking is better than relying
// on it.
func (c *Client) minCompatClient(ctx context.Context) (string, error) {
	out, err := c.cephCmd(ctx, false, "osd", "get-require-min-compat-client")
	if err != nil {
		return "", fmt.Errorf("ceph: the cluster would not say which client releases it admits, "+
			"so billet cannot tell whether a cache generation could ever be reclaimed: %w", err)
	}

	release := strings.TrimSpace(string(out))
	if release == "" {
		return "", errors.New("ceph: the cluster named no minimum client release")
	}

	// NOT RENDERED IF IT IS NOT A RELEASE NAME, the same rule the image listing
	// follows: output billet cannot parse means it is talking to something that is
	// not the ceph it expects, and echoing that onto a terminal is how another
	// program's output — or a file it printed — becomes billet's error message.
	if !releaseName.MatchString(strings.ToLower(release)) {
		return "", fmt.Errorf("ceph: %s did not answer with a release name when asked which "+
			"client releases the cluster admits; is it the ceph command?", c.ceph)
	}

	return release, nil
}

// cloneFormat reads the setting that can override the cluster's floor.
//
// Read through `rbd` rather than `ceph config get`, because the scoped identity
// can do the first and not the second — measured, `ceph config get client
// rbd_default_clone_format` answers EACCES for a `profile rbd` key, while
// `rbd config pool list` answers with the effective value and where it came from.
func (c *Client) cloneFormat(ctx context.Context, pool string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()

	// THE POOL IS POSITIONAL HERE, not the value of -p, and that is not a detail
	// this could be reasoned to: `rbd --format json -p <pool> config pool list`
	// answers `unrecognised option '-p'`, while `rbd config pool list <pool>`
	// works. `rbd help config pool list` states the grammar — `<pool-name>` as a
	// positional — and the unit test asserted billet's own mistake until the real
	// cluster refused it.
	args := append(c.identity(), "--format", "json", "config", "pool", "list", pool)

	out, err := c.run(ctx, c.bin, args)
	if err != nil {
		return "", "", fmt.Errorf("ceph: the rbd configuration for pool %q could not be read as "+
			"client.%s: %w", pool, c.cfg.User, err)
	}

	var options []struct {
		Name   string `json:"name"`
		Value  string `json:"value"`
		Source string `json:"source"`
	}

	if err := json.Unmarshal(bytes.TrimSpace(out), &options); err != nil || options == nil {
		return "", "", fmt.Errorf("ceph: %s did not answer with a json configuration list for "+
			"pool %q; is it the rbd command?", c.bin, pool)
	}

	for _, o := range options {
		if o.Name != "rbd_default_clone_format" {
			continue
		}

		// CANONICALISED HERE, ONCE, and everything downstream sees the canonical
		// value. This is the fourth time in this one check that a value was
		// normalised for a DECISION while a consumer acted on the raw one: a value
		// of "\n 1 \r" resolved to clone v1 correctly and then failed a `== "1"`
		// comparison, so billet refused the cluster and recommended raising a floor
		// that was already high enough — and printed the raw bytes through %s. The
		// fix that generalises is not another TrimSpace at the comparison; it is
		// having one value.
		//
		// THE SOURCE IS KEPT, because it decides the remedy: rbd reports `pool` for
		// an override set on the pool and `config` for one set cluster-wide, and
		// `ceph config rm client …` does not remove the first.
		return strings.TrimSpace(o.Value), strings.TrimSpace(o.Source), nil
	}

	// ABSENT MEANS THE DEFAULT, which is `auto`. A cluster that does not list the
	// option has not overridden it.
	return "auto", "", nil
}

// poolSpec is the half of `ceph osd pool ls detail` billet reads.
type poolSpec struct {
	Name    string `json:"pool_name"`
	Size    int    `json:"size"`
	MinSize int    `json:"min_size"`
}

// poolSizes reads the replication the operator chose, for every pool at once.
//
// ONE CALL RATHER THAN ONE PER FIELD. `osd pool get <pool> size` answers a single
// parameter, so the targeted form is four invocations for two pools; the detail
// listing is one, and billet already knows which names it cares about.
func (c *Client) poolSizes(ctx context.Context) (map[string]poolSpec, error) {
	out, err := c.cephCmd(ctx, true, "osd", "pool", "ls", "detail")
	if err != nil {
		return nil, fmt.Errorf("ceph: the pool listing could not be read as client.%s: %w",
			c.cfg.User, err)
	}

	// `pools == nil` CATCHES A JSON `null`, which unmarshals into a slice happily
	// and would be read as "the cluster described no pools" — reported as
	// "replication unknown" beside a successful check. A cluster that answered
	// `null` is not one billet understood.
	var pools []poolSpec
	if err := json.Unmarshal(bytes.TrimSpace(out), &pools); err != nil || pools == nil {
		return nil, fmt.Errorf("ceph: %s did not answer with a json pool listing; is it the ceph "+
			"command?", c.ceph)
	}

	byName := make(map[string]poolSpec, len(pools))
	for _, p := range pools {
		byName[p.Name] = p
	}

	return byName, nil
}

// cloneV1Causes names every reason this cluster would clone the old way, each
// with the command that removes it.
//
// EVERY REASON, NOT THE FIRST. They are independent and a cluster can have
// several: unsetting a forced format leaves the pool on `auto`, where the floor
// decides — so an operator told only about the override fixes it, re-runs, and is
// refused again for a reason nobody mentioned. Both pools can be forced, too, and
// naming one of them is the same failure.
func cloneV1Causes(release string, report Report) []string {
	var causes []string

	for _, p := range report.Pools {
		if p.CloneFormat == "1" {
			causes = append(causes, fmt.Sprintf("pool %s has rbd_default_clone_format set to 1, "+
				"which overrides the cluster's minimum client release (%s)", p.Name,
				unsetCloneFormat(p)))
		}
	}

	// WHICH POOLS ACTUALLY TAKE THE FLOOR'S ANSWER — the ones with no override of
	// their own. A pool forced to 2 does not, however old the floor is.
	//
	// `wouldTakeFloor` is the same question after the other clauses are acted on: a
	// pool forced to 1 falls back to the floor once that override is removed, and a
	// pool forced to 2 never does. Saying "its pools would" when one of them is
	// pinned to the new format describes the aggregate rather than what happens.
	var fromFloor, wouldTakeFloor []string

	for _, p := range report.Pools {
		switch p.CloneFormat {
		case "", "auto":
			fromFloor = append(fromFloor, p.Name)

		case "1":
			wouldTakeFloor = append(wouldTakeFloor, p.Name)
		}
	}

	if beforeMimic[strings.ToLower(strings.TrimSpace(release))] {
		floor := fmt.Sprintf("require-min-compat-client is %q", release)
		if strings.EqualFold(strings.TrimSpace(release), "unknown") {
			// NOT A RELEASE THE OPERATOR CHOSE. Printing `require-min-compat-client
			// is "unknown"` reads as a value somebody set; what it means is that
			// nobody has, which is the sentence that leads to the fix.
			floor = "the cluster has never been told which client releases it admits"
		}

		// WHICH POOLS, not "its pools". With the floor at luminous and one pool forced
		// to 2, only the other one takes the floor's answer — and saying both do
		// describes the aggregate rather than what is actually wrong.
		//
		// AND IT IS STILL A CAUSE WHEN NO POOL TAKES IT TODAY, because removing the
		// overrides is what the other clauses tell the operator to do, and it lands
		// them right back here. Remedies have to converge: an operator who fixes
		// everything billet names must not be refused again for something it knew.
		effect := fmt.Sprintf("so %s take%s the old clone format from it",
			poolList(fromFloor), plural(len(fromFloor)))
		if len(fromFloor) == 0 {
			effect = fmt.Sprintf("so %s would take the old clone format from it once the "+
				"override%s above %s removed", poolList(wouldTakeFloor),
				nounPlural(len(wouldTakeFloor)), isAre(len(wouldTakeFloor)))
		}

		causes = append(causes, fmt.Sprintf("%s, %s (raise it with `ceph osd "+
			"set-require-min-compat-client mimic`, which refuses while clients older than mimic "+
			"are connected — `ceph features` lists them)", floor, effect))
	}

	// A REFUSAL WITH NO REASON IS THE ONE OUTCOME THIS MUST NOT PRODUCE. This list
	// re-derives what EffectiveCloneFormat already decided, and two functions
	// applying one rule is how they come to disagree — so if they ever do, the
	// operator gets a sentence rather than a colon with nothing after it.
	//
	// A PLAIN CONDITIONAL, NOT A DEFER. The first version deferred an assignment to
	// `causes`, which does nothing at all: the result is unnamed, so its value was
	// copied at `return` before the deferred function ran. The fallback read as
	// though it were future-proofing and was dead code.
	if len(causes) == 0 {
		return []string{fmt.Sprintf("its pools resolve to the old clone format from "+
			"require-min-compat-client %s and their rbd_default_clone_format settings, which "+
			"`billet check` lists above", bounded(release))}
	}

	return causes
}

// poolList renders pool names for a sentence.
func poolList(names []string) string {
	if len(names) == 0 {
		return "its pools"
	}

	return "pool " + strings.Join(names, " and ")
}

func plural(n int) string {
	if n == 1 {
		return "s"
	}

	return ""
}

// nounPlural is the opposite agreement to plural, which reads as a mistake until
// you see both: a VERB takes its "s" for one subject ("pool X takes") and a NOUN
// takes its "s" for several ("two overrides").
func nounPlural(n int) string {
	if n == 1 {
		return ""
	}

	return "s"
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}

	return "are"
}

// unsetCloneFormat is the command that removes THIS override.
//
// rbd reports where an effective value came from, and the two places take
// different commands — `ceph config rm client …` does not remove an override set
// on a pool. Naming the wrong one sends an operator to a setting that is already
// absent and leaves them believing billet is wrong about their cluster.
// EACH BRANCH WRITES ITS WHOLE CLAUSE, rather than a command slotted into a fixed
// "unset it with" wrapper. The unknown-source branch has no unsetting command to
// give — it has two READS — and passing those through a wrapper that says "unset
// it with" is the same class of defect as everything else this check has produced:
// a sentence claiming one thing while supplying an adjacent one.
func unsetCloneFormat(p Pool) string {
	switch p.CloneFormatSource {
	case "pool":
		return "unset it with `rbd config pool rm " + shellQuote(p.Name) +
			" rbd_default_clone_format`"

	case "config":
		return "unset it with `ceph config rm client rbd_default_clone_format`"

	default:
		// SAID, NOT GUESSED. Treating an unrecognised source as cluster-wide hands
		// the operator a command billet has no reason to believe removes anything,
		// and a command that changes nothing is worse than an honest "look here":
		// they run it, see no change, and conclude billet is wrong about their
		// cluster.
		return "the cluster reports it came from " + bounded(p.CloneFormatSource) +
			", which billet does not recognise, so find it with `ceph config get client " +
			"rbd_default_clone_format` or `rbd config pool get " + shellQuote(p.Name) +
			" rbd_default_clone_format`"
	}
}

// shellQuote makes a value safe to paste into a shell.
//
// A POOL NAME IS NOT A WORD. Ceph creates pools called `a b` and `a/b` — measured,
// which is why billet's own validation stopped refusing interior whitespace — so
// concatenating one into a suggested command produces `rbd config pool rm billet
// cache …`, which addresses two arguments and neither of them the pool. Every
// remedy billet prints is something an operator will paste.
func shellQuote(s string) string {
	// UNCONDITIONALLY, because the claim is "safe to paste into a shell" and the
	// shells people paste into are not POSIX sh. A metacharacter allowlist covered
	// sh exactly and still let `billet-{images,cache}` through, which bash and zsh
	// brace-expand into two arguments — a remedy addressing neither the pool nor
	// either argument. Quoting everything makes the claim true instead of true for
	// the shell the list was written against.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// cephCmd runs one `ceph` invocation, bounded like every other.
//
// `asJSON` is a parameter rather than always true because one of the two commands
// billet runs does not answer in JSON whatever the formatter says — see
// minCompatClient — and asking anyway would make a mon that DID honour it return
// a quoted string the release shape then refuses.
func (c *Client) cephCmd(ctx context.Context, asJSON bool, command ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()

	args := c.identity()
	if asJSON {
		args = append(args, "--format", "json")
	}

	return c.run(ctx, c.ceph, append(args, command...))
}

// rbdCmd runs one `rbd` invocation, bounded like every other.
//
// The counterpart to cephCmd, and `asJSON` is a parameter for the same reason: the
// commands that ACT — clone, map, unmap, rm — answer in prose or in nothing at
// all, and asking them for json buys an empty object where the caller wants the
// device path rbd printed.
//
// NO `-p`, and that is the measured half. These commands take POSITIONAL
// `pool/image` specs, which is also why the pool and image names either side of
// this are checked for a leading dash rather than assumed to be quotable.
func (c *Client) rbdCmd(ctx context.Context, asJSON bool, command ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()

	args := c.identity()
	if asJSON {
		args = append(args, "--format", "json")
	}

	return c.run(ctx, c.bin, append(args, command...))
}

// rbdMap maps one image under MapTimeout rather than DefaultTimeout, with the
// kernel client's mapRequestTimeout, and is the only way billet runs `rbd device
// map`. options come before the spec.
func (c *Client) rbdMap(ctx context.Context, spec string, options ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, MapTimeout)
	defer cancel()

	args := append(c.identity(), "device", "map", "-o", requestTimeoutOption())
	args = append(args, options...)

	return c.run(ctx, c.bin, append(args, spec))
}

// requestTimeoutOption is mapRequestTimeout as `rbd device map -o` takes it, in
// whole seconds: rbd 20.2.0 refuses any other spelling ("couldn't parse map
// options", measured 2026-11-13).
func requestTimeoutOption() string {
	return fmt.Sprintf("osd_request_timeout=%d", int64(mapRequestTimeout/time.Second))
}

// noBlocklist prefixes a command that may break a lock so that Ceph does not
// blocklist the lock's owner, which it does by default.
//
// AN IMAGE'S EXCLUSIVE LOCK IS OWNED BY THE HOST'S ONE KERNEL CLIENT. Every device
// mapped on a host shares it, so blocklisting it takes every disk on the host with
// it, not the one image being removed (measured 2026-10-03, after an interrupted
// unmap left a root disk's lock behind). These commands run only once the image is
// billet's to dispose of and this host lists no mapping of it, either because its
// unmaps succeeded or because none was listed, so the owner whose lock they break
// is an orphan of an earlier unmap, not a guest.
//
// AN ADVISORY LOCK IS OWNED BY THE `rbd lock add` THAT TOOK IT, which exited the
// moment it did. Blocklisting that client fences nothing: the holder is a billet
// process or a build script, not a Ceph client, and each command it runs after the
// add is a new client the entry does not name, so who holds the lock is decided by
// its cookie, its age and its heartbeat alone. With the blocklist, every removal of
// the cache index's lock added an entry and an OSD map epoch: 54 removals and 56
// entries in 150 s on ubuntu-01 (2026-11-10, Ceph 20.2.0), where `lock rm` with
// this prefix removed the lock and added none (#845).
func noBlocklist(command ...string) []string {
	return append([]string{"--rbd_blocklist_on_break_lock", "false"}, command...)
}

// rbdCmdWithin is rbdCmd under a bound of its own, for the one deletion that
// takes minutes by nature and is only ever run off the command path.
func (c *Client) rbdCmdWithin(ctx context.Context, bound time.Duration, command ...string) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	_, err := c.run(ctx, c.bin, append(c.identity(), command...))

	return err
}

// list counts the images in one pool.
func (c *Client) list(ctx context.Context, pool string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()

	out, err := c.run(ctx, c.bin, c.args(pool, "ls"))
	if err != nil {
		return 0, fmt.Errorf("ceph: pool %q could not be listed as client.%s: %w", pool, c.cfg.User, err)
	}

	var names []string
	if err := json.Unmarshal(out, &names); err != nil {
		// The OUTPUT IS NOT RENDERED. rbd writes its diagnostics to stderr and its
		// data to stdout, so unparseable stdout means billet is talking to something
		// that is not the rbd it expects, and echoing whatever that was onto a
		// terminal is how an unrelated program's output becomes billet's error.
		return 0, fmt.Errorf("ceph: %s did not answer with a json image list for pool %q; is it "+
			"the rbd command?", c.bin, pool)
	}

	return len(names), nil
}

// args builds one rbd invocation.
//
// EVERY OPTIONAL PATH IS OMITTED WHEN EMPTY rather than passed as "". Ceph's own
// search path is what finds /etc/ceph/ceph.conf and the matching keyring, and
// passing an empty --conf overrides that search with a file that does not exist.
func (c *Client) args(pool string, command ...string) []string {
	args := append(c.identity(), "--format", "json", "-p", pool)

	return append(args, command...)
}

// identity is the half of an invocation that says who billet is, shared by both
// commands so they cannot come to authenticate as different clients.
func (c *Client) identity() []string {
	args := []string{"--id", c.cfg.User}

	if c.cfg.ConfPath != "" {
		args = append(args, "--conf", c.cfg.ConfPath)
	}

	if c.cfg.KeyringPath != "" {
		args = append(args, "--keyring", c.cfg.KeyringPath)
	}

	return args
}

// waitDelay bounds how long the pipes may outlive the process.
//
// KILLING THE PROCESS IS NOT THE SAME AS THE CALL RETURNING. exec.CommandContext
// kills the direct child when the deadline passes, but Output reads through pipes
// and Wait blocks until they reach EOF — so a descendant holding the write end
// keeps the call open after the process billet started is already dead. WaitDelay
// closes them anyway; without it "this call is bounded" is true of the process and
// false of the function.
const waitDelay = 2 * time.Second

// rbdCommand is the process execRunner starts: killed when ctx ends, with its
// pipes closed waitDelay after that. Built apart from the run so a test can read
// what it was given, which a measured duration cannot tell to the second.
func rbdCommand(ctx context.Context, bin string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = waitDelay

	return cmd
}

// execRunner runs rbd and returns its standard output.
//
// STDERR IS DROPPED INTO THE ERROR, not into the result. librados logs to stderr
// on every connection — a successful listing is routinely accompanied by warnings
// — so folding the two together makes valid JSON unparseable.
func execRunner(ctx context.Context, bin string, args []string) ([]byte, error) {
	cmd := rbdCommand(ctx, bin, args)

	// BOUNDED AS IT ARRIVES, not capped afterwards. A strings.Builder here would
	// bound the TIME an invocation may take and not the MEMORY, so a wrong or broken
	// executable could allocate for the whole timeout. Note that no test can observe
	// the difference — lastLine caps the rendered result either way — so this
	// wiring is covered by review rather than by an assertion.
	stderr := &tailWriter{Limit: maxDiagnostic}
	cmd.Stderr = stderr

	// STDOUT IS NOT BOUNDED, and that is a decision. Its size is proportional to how
	// many images the pool holds — billet's own data — so a cap would turn a large
	// site into a failure, and truncating a JSON array yields something that does
	// not parse rather than something partial. What is unbounded is therefore the
	// memory a WRONG executable at this path could make billet allocate inside one
	// timeout, which is a narrower risk than it first reads: c.bin is either what
	// exec.LookPath found for "rbd" or a path a caller passed deliberately.
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}

	// WHAT THE PROCESS SAID WINS OVER WHAT THE CLOCK SAYS, and the order here is
	// the whole point. A process the context killed comes back as `signal: killed`,
	// which has no exit code — but a process that EXITED on its own has one, and
	// the context can still expire afterwards while WaitDelay drains a pipe a
	// descendant is holding. Consulting the clock first would replace `(2) No such
	// file or directory` with a timeout, throwing away the sentence this whole
	// function exists to carry.
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() >= 0 {
		if msg := stderr.String(); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, lastLine(msg))
		}

		return nil, err
	}

	// THE SUCCESSFUL HALF OF THE SAME RACE. A process that exits ZERO with a
	// descendant still holding the pipe never produces an ExitError at all — Wait
	// returns ErrWaitDelay — so the branch above cannot see it, and it would fall
	// through to be reported as a timeout with its output discarded. rbd had
	// already written the listing and said it was fine; the only thing that went
	// wrong is that something else kept a file descriptor. If the bytes are short,
	// the caller's json.Unmarshal says so in a sentence naming the pool.
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
		return out, nil
	}

	// THE DEADLINE IS REPORTED AS THE DEADLINE. Without this a caller asking
	// errors.Is(err, context.DeadlineExceeded) — the only way to tell "the cluster
	// never answered" from "rbd said no" — gets false for the one condition it
	// exists to name.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("%s did not answer: %w", filepath.Base(bin), ctxErr)
	}

	if msg := stderr.String(); msg != "" {
		return nil, fmt.Errorf("%w: %s", err, lastLine(msg))
	}

	return nil, err
}

// tailWriter keeps the last limit bytes written to it and discards the rest.
//
// STDERR IS ANOTHER PROGRAM'S OUTPUT AND ITS SIZE IS ITS OWN CHOICE. Collecting it
// into a strings.Builder bounds the time an invocation may take and not the memory
// it may take, so a wrong or broken executable can allocate for the whole timeout.
// Keeping the TAIL rather than the head is what makes the bound compatible with
// lastLine: librados prints its connection logging first and the sentence that
// matters last.
type tailWriter = blockfs.TailWriter

// maxDiagnostic bounds how much of rbd's output reaches a terminal or a log.
const maxDiagnostic = blockfs.MaxDiagnostic

// lastLine keeps the line rbd ended on, bounded.
//
// librados prints a paragraph of connection logging in front of the sentence that
// says what went wrong, and that last line is the one an operator can act on:
// `rbd: listing images failed: (2) No such file or directory` is the difference
// between a mistyped pool and `exit status 2`. Dropping it costs most of what the
// preflight is for.
//
// RENDERING ANOTHER PROGRAM'S OUTPUT IS A CREDENTIAL RISK, so what makes it
// admissible is a measurement rather than an argument. Probed against Ceph 20.2.3:
// an unparseable keyring, a syntactically valid keyring holding the wrong key, and
// a corrupt ceph.conf each produce a structural diagnostic, and none of them
// echoes the file's contents. The residual is that this is one version's behaviour
// — which is why only the final line survives, and why it is capped.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])

	if len(line) > maxDiagnostic {
		return sanitize(line[:maxDiagnostic]) + "…"
	}

	// UNCONDITIONALLY, NOT ONLY WHEN THIS FUNCTION TRUNCATES. tailWriter has
	// already cut the tail to exactly maxDiagnostic bytes by the time this runs, so
	// the branch above is FALSE on the real path and a repair that lived only there
	// would never execute — the input arrives already split mid-rune. Found by
	// review after the first fix, which was correct and unreachable.
	return sanitize(line)
}

// sanitize drops the bytes that are not text.
//
// rbd's diagnostics are not guaranteed to be ASCII — a pool name is whatever the
// operator typed — and a byte-level truncation anywhere upstream can leave half a
// rune, which then reaches an error string that is printed, logged and marshalled.
// Dropping is right rather than replacing: the replacement character would be
// billet adding a glyph to somebody else's message.
func sanitize(s string) string { return blockfs.Sanitize(s) }
