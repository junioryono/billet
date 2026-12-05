package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	storecontract "github.com/junioryono/billet/internal/store"
)

type cacheFake struct {
	calls     [][]string
	images    map[string]bool
	snapshots map[string]bool
	parents   map[string]string
	depths    map[string]int
	trash     map[string]string
	// trashFailures makes `trash rm` of a handle answer its error.
	trashFailures map[string]error
	// onMetaRemove, when set, is asked before every `image-meta remove` of the
	// cache index, and an error it returns is the removal's.
	onMetaRemove func(key string) error
	// trashTakenFirst are handles another purge deletes just before this one's
	// `trash rm` of it, which then answers ENOENT by its exit status alone, as the
	// runner reports rbd's last line, its progress line (#951).
	trashTakenFirst map[string]bool
	// trashListFailsFrom makes the nth `trash list` and every later one fail, and
	// trashLists counts them.
	trashListFailsFrom int
	trashLists         int
	// trashMoving are trash entries, by id, whose move into the trash was
	// interrupted: `trash rm` refuses them with EUCLEAN, and `trash mv` of their
	// name, which the pool no longer holds, finishes the move (Ceph v20.2.0).
	trashMoving map[string]bool
	// infoFailures makes `rbd info` of an image answer its error, and imageIDs is the
	// id `rbd info` reports for an image, by handle.
	infoFailures        map[string]error
	imageIDs            map[string]string
	metadata            map[string]map[string]string
	mappings            map[string]string
	lockCookie          string
	locker              string
	heartbeat           func() string
	heartbeatErr        error
	lockAdds            int
	lockAddErr          error
	lockAddErrOn        int
	cancelLockAddOn     int
	cancelLockAdd       context.CancelFunc
	committedLockAddErr error
	// lateLockAddOn makes that add answer lateLockAddErr without taking the lock,
	// and the cluster commit it at the first lock command after the attempt's
	// own listing: an add whose answer was lost and which landed afterwards.
	lateLockAddOn        int
	lateLockAddErr       error
	pendingCookie        string
	pendingAfterLists    int
	lockLists            int
	lockListCanceledErr  error
	releaseAfterLockList int
	releaseOn            int
	lockRemoves          int
	lockRemoveErrOn      int
	lockRemoveErr        error
	onLockList           func()
	nextDevice           int
	failMeta             string
	failRemove           bool
	failFlatten          error
	// duringFlatten runs inside a flatten, which is how a test ends the caller's
	// context there.
	duringFlatten func()
	// flattenBudget is what the flatten's context had left when it was asked.
	flattenBudget time.Duration
	// slowRemoval is how long `rbd rm` of a cache image takes, as it does while a
	// killed client's watcher lingers (about half a minute, measured 2026-11-04): a
	// removal with less left on its context is cut short and removes nothing.
	slowRemoval time.Duration
	// lastBudget is what the command being run had left on its context.
	lastBudget    time.Duration
	missingImages map[string]bool
	onMetaList    func()
	metaListErr   error
	// removeLocked records, per metadata key, whether the cache index lock was
	// held at the instant `image-meta remove` ran for it.
	removeLocked map[string]bool
	// trashRemovedLocked lists the `trash rm` calls that ran while the cache index
	// lock was held.
	trashRemovedLocked []string
	// halfRemoved holds images an interrupted `rbd rm` left behind: `rbd ls`
	// still lists them, nothing can open them, and `rbd rm` finishes them.
	halfRemoved map[string]bool
	// watchers counts the clients `rbd status` reports holding an image open.
	watchers map[string]int
	// trashSnapshots are snapshots in the trash namespace, which a generation's
	// clone keeps; `rbd snap ls` shows them only with --all.
	trashSnapshots map[string]bool
	// created is when the cluster created an image, which `rbd info` reports
	// only for an image listed here.
	created map[string]time.Time
	// inSession are the image names the node's cache sessions hold, and
	// sessionsErr what reading them answers instead.
	inSession   map[string]bool
	sessionsErr error
	// dfOut is what `ceph df --format json` answers, "" for a cache pool at
	// poolFill; dfErr is its failure instead.
	poolFill float64
	dfOut    string
	dfErr    error
	// dfAnswer, when set, is what `ceph df` answers instead, asked each time; osdDump
	// is what `ceph osd dump` answers, "" for an error.
	dfAnswer func() string
	osdDump  string
	// osdTree and osdMetadata are what `ceph osd tree` and `ceph osd metadata` answer,
	// "" for a refusal.
	osdTree     string
	osdMetadata string
	// cephStatus is what `ceph status` answers, "" for a refusal.
	cephStatus string
}

type cacheExitError struct {
	code    int
	message string
}

func (e cacheExitError) Error() string { return e.message }
func (e cacheExitError) ExitCode() int { return e.code }

func newCacheFake() *cacheFake {
	return &cacheFake{
		images:    map[string]bool{},
		snapshots: map[string]bool{},
		parents:   map[string]string{},
		depths:    map[string]int{},
		trash:     map[string]string{},
		metadata:  map[string]map[string]string{},
		mappings:  map[string]string{},
		locker:    "client.1234",

		removeLocked: map[string]bool{},
		halfRemoved:  map[string]bool{},
		watchers:     map[string]int{},

		trashSnapshots: map[string]bool{},
		created:        map[string]time.Time{},
		inSession:      map[string]bool{},
	}
}

func (f *cacheFake) run(ctx context.Context, _ string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.calls = append(f.calls, slices.Clone(args))

	// THE CEPH COMMAND ANSWERS JSON ONLY WHEN IT IS ASKED FOR, and plain text otherwise.
	if (slices.Contains(args, "df") || slices.Contains(args, "dump")) && !slices.Contains(args, "json") {
		return []byte("--- RAW STORAGE ---\nCLASS  SIZE  AVAIL\n"), nil
	}

	if len(args) > 0 && args[len(args)-1] == "status" {
		if !slices.Contains(args, "json") {
			return []byte("  cluster:\n    health: HEALTH_OK\n"), nil
		}
		if f.cephStatus == "" {
			return nil, cacheExitError{code: 13, message: "Error EACCES: access denied"}
		}

		return []byte(f.cephStatus), nil
	}

	if slices.Contains(args, "osd") && (slices.Contains(args, "tree") || slices.Contains(args, "metadata")) {
		if !slices.Contains(args, "json") {
			return []byte("ID  CLASS  WEIGHT\n"), nil
		}

		answer := f.osdTree
		if slices.Contains(args, "metadata") {
			answer = f.osdMetadata
		}
		if answer == "" {
			return nil, cacheExitError{code: 13, message: "Error EACCES: access denied"}
		}

		return []byte(answer), nil
	}

	if slices.Contains(args, "osd") && slices.Contains(args, "dump") {
		if f.osdDump == "" {
			return nil, cacheExitError{code: 13, message: "Error EACCES: access denied"}
		}

		return []byte(f.osdDump), nil
	}

	// `ceph df`, the one ceph command a cache pass asks: the cache pool at poolFill.
	if slices.Contains(args, "df") {
		if f.dfErr != nil {
			return nil, f.dfErr
		}
		if f.dfAnswer != nil {
			return []byte(f.dfAnswer()), nil
		}
		if f.dfOut != "" {
			return []byte(f.dfOut), nil
		}

		return fmt.Appendf(nil, `{"pools":[{"name":"billet-images","stats":{"percent_used":0.1}},`+
			`{"name":"billet-cache","stats":{"percent_used":%v}}]}`, f.poolFill), nil
	}

	f.lastBudget = 0
	if deadline, ok := ctx.Deadline(); ok {
		f.lastBudget = time.Until(deadline)
	}
	if slices.Contains(args, "flatten") {
		f.flattenBudget = f.lastBudget
	}

	if i := slices.Index(args, "lock"); i >= 0 {
		return f.lock(ctx, args[i+1:])
	}

	if i := slices.Index(args, "image-meta"); i >= 0 {
		return f.imageMeta(args[i+1:], slices.Contains(args[:i], "json"))
	}

	if i := slices.Index(args, "device"); i >= 0 {
		return f.device(args[i+1:])
	}

	if i := slices.Index(args, "snap"); i >= 0 {
		return f.snap(args[i+1:])
	}

	if i := slices.Index(args, "trash"); i >= 0 {
		return f.trashCommand(args[i+1:])
	}

	if i := slices.Index(args, "status"); i >= 0 {
		return f.status(args[i+1])
	}

	// NO `cp`: a copy of a snapshot of an object-map clone loses what its parents
	// hold (compactCacheImage), so a call to it is refused here as unknown.
	for _, verb := range []string{"create", "clone", "flatten", "info", "rm", "ls"} {
		if i := slices.Index(args, verb); i >= 0 {
			return f.image(verb, args[i+1:], args)
		}
	}

	return nil, fmt.Errorf("fake does not understand %v", args)
}

func (f *cacheFake) trashCommand(args []string) ([]byte, error) {
	switch args[0] {
	case "mv":
		if f.failRemove {
			return nil, errors.New("injected remove failure")
		}

		image := args[1]
		if !f.images[image] {
			// LIBRBD FINISHES AN INTERRUPTED MOVE OF A NAME ITS DIRECTORY NO LONGER
			// HOLDS, found by the trash entry's name and moving state.
			_, name, _ := strings.Cut(image, "/")
			for id := range f.trashMoving {
				if f.trash[id] == name {
					delete(f.trashMoving, id)

					return nil, nil
				}
			}

			return nil, errors.New("rbd: (2) No such file or directory")
		}

		_, name, _ := strings.Cut(image, "/")
		// AND ONE INTERRUPTED BEFORE IT TOOK THE NAME OUT OF THE DIRECTORY, whose name
		// still resolves to the entry's own id (measured 2026-11-15, Ceph 20.2.0).
		for id := range f.trashMoving {
			if f.trash[id] == name && f.imageIDs[image] == id {
				delete(f.trashMoving, id)
				delete(f.images, image)

				return nil, nil
			}
		}
		id := "id-" + name
		f.trash[id] = name
		delete(f.images, image)

		return nil, nil
	case "list":
		f.trashLists++
		if f.trashListFailsFrom > 0 && f.trashLists >= f.trashListFailsFrom {
			return nil, errors.New("rbd: couldn't connect to the cluster!")
		}

		type entry struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}

		entries := make([]entry, 0, len(f.trash))
		for id, name := range f.trash {
			entries = append(entries, entry{ID: id, Name: name})
		}
		slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.ID, b.ID) })

		return json.Marshal(entries)
	case "rm":
		if f.lockCookie != "" {
			f.trashRemovedLocked = append(f.trashRemovedLocked, args[1])
		}
		if err, ok := f.trashFailures[args[1]]; ok {
			return nil, err
		}
		if f.trashTakenFirst[args[1]] {
			_, id, _ := strings.Cut(args[1], "/")
			delete(f.trash, id)

			return nil, fmt.Errorf("exit status 2: %w", cacheExitError{
				code: 2, message: "Removing image: 0% complete...failed.",
			})
		}

		_, id, _ := strings.Cut(args[1], "/")
		name, ok := f.trash[id]
		if !ok {
			return nil, errors.New("rbd: (2) No such file or directory")
		}
		if f.trashMoving[id] {
			// As the runner reported ubuntu-01's rbd on 2026-11-15: the last line of
			// what it printed, which was its progress line, not librbd's words.
			return nil, errorf117()
		}

		image := "billet-cache/" + name
		for snapshot := range f.snapshots {
			if strings.HasPrefix(snapshot, image+"@") {
				return nil, fmt.Errorf("exit status 39: %w", cacheExitError{
					code: 39, message: "rbd: image has snapshots - not removing",
				})
			}
		}
		for _, parent := range f.parents {
			if strings.HasPrefix(parent, image+"@") {
				return nil, fmt.Errorf("exit status 39: %w", cacheExitError{
					code: 39,
					message: "rbd: image has snapshots - these must be deleted with 'rbd snap purge' " +
						"before the image can be removed",
				})
			}
		}

		delete(f.trash, id)
		delete(f.parents, image)
		delete(f.depths, image)

		return nil, nil
	default:
		return nil, fmt.Errorf("unknown trash verb %q", args[0])
	}
}

func (f *cacheFake) lock(ctx context.Context, args []string) ([]byte, error) {
	if f.pendingCookie != "" && f.lockLists >= f.pendingAfterLists && f.lockCookie == "" {
		f.lockCookie = f.pendingCookie
		f.pendingCookie = ""
	}
	switch args[0] {
	case "add":
		f.lockAdds++
		if f.lockAddErr != nil && (f.lockAddErrOn == 0 || f.lockAdds == f.lockAddErrOn) {
			return nil, f.lockAddErr
		}
		if f.lockAdds == f.lateLockAddOn {
			f.pendingCookie = args[2]
			f.pendingAfterLists = f.lockLists + 1

			return nil, f.lateLockAddErr
		}
		if f.lockAdds == f.releaseOn {
			f.lockCookie = ""
		}
		if f.lockCookie != "" {
			return nil, cacheExitError{code: 16, message: "exit status 16"}
		}

		f.lockCookie = args[2]
		if f.lockAdds == f.cancelLockAddOn && f.cancelLockAdd != nil {
			f.cancelLockAdd()
			if f.committedLockAddErr != nil {
				return nil, f.committedLockAddErr
			}

			return nil, ctx.Err()
		}

		return nil, nil
	case "ls":
		f.lockLists++
		if f.onLockList != nil {
			hook := f.onLockList
			f.onLockList = nil
			hook()
		}
		if err := ctx.Err(); err != nil {
			if f.lockListCanceledErr != nil {
				return nil, f.lockListCanceledErr
			}

			return nil, err
		}
		if f.lockCookie == "" {
			return []byte("[]"), nil
		}

		out, err := json.Marshal([]lockEntry{{ID: f.lockCookie, Locker: f.locker}})
		if f.lockLists == f.releaseAfterLockList {
			f.lockCookie = ""
		}

		return out, err
	case "rm":
		f.lockRemoves++
		if f.lockRemoves == f.lockRemoveErrOn && f.lockRemoveErr != nil {
			return nil, f.lockRemoveErr
		}
		if f.lockCookie == "" {
			return nil, cacheExitError{code: 2, message: "exit status 2"}
		}
		if args[2] != f.lockCookie || args[3] != f.locker {
			return nil, errors.New("wrong lock owner")
		}

		f.lockCookie = ""

		return nil, nil
	default:
		return nil, fmt.Errorf("unknown lock verb %q", args[0])
	}
}

func (f *cacheFake) imageMeta(args []string, asJSON bool) ([]byte, error) {
	verb, image := args[0], args[1]
	// A cold site has no cache-index image yet, so rbd answers ENOENT to any
	// image-meta command against it. Model that when the test asks for it, so a
	// cold-index lookup exercises the real "no such image" path rather than the
	// convenience empty map below.
	if f.missingImages[image] {
		return nil, errors.New("rbd: (2) No such file or directory")
	}
	if f.metadata[image] == nil {
		f.metadata[image] = map[string]string{}
	}

	switch verb {
	case "set":
		if args[2] == f.failMeta {
			return nil, errors.New("injected metadata failure")
		}

		f.metadata[image][args[2]] = args[3]

		return nil, nil
	case "get":
		if f.heartbeatErr != nil && strings.HasPrefix(args[2], "billet.heartbeat.") {
			return nil, f.heartbeatErr
		}
		if f.heartbeat != nil && strings.HasPrefix(args[2], "billet.heartbeat.") {
			value := f.heartbeat()
			if f.heartbeatErr != nil {
				return nil, f.heartbeatErr
			}

			return []byte(value + "\n"), nil
		}
		value, ok := f.metadata[image][args[2]]
		if !ok {
			return nil, errors.New("rbd: (2) No such file or directory")
		}

		return []byte(value + "\n"), nil
	case "remove":
		if f.onMetaRemove != nil && strings.HasSuffix(image, cacheIndexName) {
			if err := f.onMetaRemove(args[2]); err != nil {
				return nil, err
			}
		}
		f.removeLocked[args[2]] = f.lockCookie != ""
		delete(f.metadata[image], args[2])

		return nil, nil
	case "list":
		if f.metaListErr != nil {
			return nil, f.metaListErr
		}
		// As json rbd prints one object, or nothing at all for an image with no
		// metadata (do_metadata_list, Ceph v19.2.2).
		if asJSON {
			if len(f.metadata[image]) == 0 {
				return nil, nil
			}

			return json.Marshal(f.metadata[image])
		}
		var lines []string
		for key, value := range f.metadata[image] {
			lines = append(lines, key+" "+value)
		}

		slices.Sort(lines)

		// Models a reap that lands mid-list: rbd pages image-meta, so a pointer
		// captured in the returned view may already be gone by the time a caller
		// acts on it. The hook fires AFTER the view is built, so a later get of
		// the same key misses — exactly the torn-read the confirm guards against.
		if f.onMetaList != nil {
			hook := f.onMetaList
			f.onMetaList = nil
			hook()
		}

		return []byte(strings.Join(lines, "\n")), nil
	default:
		return nil, fmt.Errorf("unknown image-meta verb %q", verb)
	}
}

func (f *cacheFake) device(args []string) ([]byte, error) {
	switch args[0] {
	case "map":
		image := args[len(args)-1]
		// A snapshot maps only read-only, as rbd maps one whatever it is asked.
		readOnly := slices.Contains(args, "--read-only")
		if !f.images[image] && (!readOnly || !f.snapshots[image]) {
			return nil, errors.New("rbd: (2) No such file or directory")
		}

		device := fmt.Sprintf("/dev/rbd%d", f.nextDevice)
		f.nextDevice++
		f.mappings[device] = image

		return []byte(device + "\n"), nil
	case "list":
		type mapping struct {
			Pool   string `json:"pool"`
			Name   string `json:"name"`
			Snap   string `json:"snap"`
			Device string `json:"device"`
		}

		var out []mapping
		for device, image := range f.mappings {
			pool, name, _ := strings.Cut(image, "/")
			// A mapped snapshot is listed under its image's name, its snapshot in
			// a field of its own, which an image's head answers with "-".
			name, snap, found := strings.Cut(name, "@")
			if !found {
				snap = "-"
			}
			out = append(out, mapping{Pool: pool, Name: name, Snap: snap, Device: device})
		}

		if out == nil {
			out = []mapping{}
		}

		return json.Marshal(out)
	case "unmap":
		delete(f.mappings, args[1])

		return nil, nil
	default:
		return nil, fmt.Errorf("unknown device verb %q", args[0])
	}
}

// status answers `rbd status` the way rbd does: ENOENT for an image nothing can
// open, otherwise the watchers array, empty when no client holds it.
func (f *cacheFake) status(image string) ([]byte, error) {
	if !f.images[image] {
		return nil, errors.New("rbd: (2) No such file or directory")
	}

	type watcher struct {
		Address string `json:"address"`
		Client  int    `json:"client"`
		Cookie  int    `json:"cookie"`
	}

	watchers := []watcher{}
	for i := range f.watchers[image] {
		watchers = append(watchers, watcher{Address: "watcher-" + strconv.Itoa(i), Client: 4100 + i, Cookie: i})
	}

	return json.Marshal(map[string]any{"watchers": watchers})
}

func (f *cacheFake) snap(args []string) ([]byte, error) {
	switch args[0] {
	case "ls":
		image := args[len(args)-1]
		if !f.images[image] {
			return nil, errors.New("rbd: (2) No such file or directory")
		}

		type entry struct {
			Name string `json:"name"`
		}

		listed := []map[string]bool{f.snapshots}
		if slices.Contains(args, "--all") {
			listed = append(listed, f.trashSnapshots)
		}

		snapshots := []entry{}
		for _, set := range listed {
			for snapshot := range set {
				if name, ok := strings.CutPrefix(snapshot, image+"@"); ok {
					snapshots = append(snapshots, entry{Name: name})
				}
			}
		}

		return json.Marshal(snapshots)
	case "create":
		f.snapshots[args[1]] = true

		return nil, nil
	case "rm":
		delete(f.snapshots, args[1])

		return nil, nil
	case "purge":
		prefix := args[1] + "@"
		for snapshot := range f.snapshots {
			if strings.HasPrefix(snapshot, prefix) {
				delete(f.snapshots, snapshot)
			}
		}

		return nil, nil
	default:
		return nil, fmt.Errorf("unknown snap verb %q", args[0])
	}
}

func (f *cacheFake) image(verb string, tail, all []string) ([]byte, error) {
	switch verb {
	case "create":
		f.images[tail[0]] = true
		f.depths[tail[0]] = 0

		return nil, nil
	case "clone":
		if !f.snapshots[tail[0]] {
			return nil, errors.New("rbd: (2) No such file or directory")
		}

		parent := strings.SplitN(tail[0], "@", 2)[0]
		depth := f.depths[parent] + 1
		// ONE LEVEL PAST THE LIMIT, which a compaction's clone reaches before its
		// flatten; what keeps a chain from growing is the lineage rule, and each
		// test of a compaction reads the depth that is left.
		if depth > maxCacheCloneDepth+1 {
			return nil, fmt.Errorf("fake: clone depth %d exceeds %d", depth, maxCacheCloneDepth+1)
		}

		f.images[tail[1]] = true
		f.parents[tail[1]] = tail[0]
		f.depths[tail[1]] = depth

		return nil, nil
	case "flatten":
		if !f.images[tail[0]] {
			return nil, errors.New("rbd: (2) No such file or directory")
		}
		if f.duringFlatten != nil {
			f.duringFlatten()
		}
		if f.failFlatten != nil {
			return nil, f.failFlatten
		}

		delete(f.parents, tail[0])
		f.depths[tail[0]] = 0

		return nil, nil
	case "info":
		if err, ok := f.infoFailures[tail[0]]; ok {
			return nil, err
		}
		if !f.images[tail[0]] && !f.snapshots[tail[0]] {
			return nil, errors.New("rbd: (2) No such file or directory")
		}

		info := map[string]any{"size": 1073741824}
		if created, ok := f.created[tail[0]]; ok {
			// ctime in the rbd process's zone, as rbd info prints it.
			info["create_timestamp"] = created.In(time.Local).Format(time.ANSIC)
		}
		if id, ok := f.imageIDs[tail[0]]; ok {
			info["id"] = id
		}
		// rbd answers in prose unless asked for json, as a caller that forgot to ask
		// would read it.
		if !slices.Contains(all, "json") {
			return fmt.Appendf(nil, "rbd image '%s':\n\tsize 1 GiB\n\tid: %v\n", tail[0], info["id"]), nil
		}

		return json.Marshal(info)
	case "rm":
		if f.failRemove {
			return nil, errors.New("injected remove failure")
		}
		if f.slowRemoval > 0 && f.images[tail[0]] && f.lastBudget < f.slowRemoval {
			return nil, fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
		}
		if f.halfRemoved[tail[0]] {
			delete(f.halfRemoved, tail[0])

			return nil, nil
		}
		// rbd rm refuses an image a client holds open before it deletes anything
		// (PreRemoveRequest, EBUSY); `rbd trash mv` makes no such refusal.
		if f.watchers[tail[0]] > 0 {
			return nil, fmt.Errorf("exit status 16: %w", cacheExitError{
				code: 16, message: "rbd: error: image still has watchers",
			})
		}
		for _, parent := range f.parents {
			if strings.HasPrefix(parent, tail[0]+"@") {
				return nil, fmt.Errorf("exit status 39: %w", cacheExitError{
					code:    39,
					message: "rbd: image has snapshots with linked clones",
				})
			}
		}

		delete(f.images, tail[0])
		delete(f.parents, tail[0])
		delete(f.depths, tail[0])

		return nil, nil
	case "ls":
		pool := valueAfter(all, "-p")
		// rbd ls --format json answers an empty pool with [], not null; billet
		// rejects a null list, so the fake must return a non-nil empty slice.
		names := []string{}
		for _, listed := range []map[string]bool{f.images, f.halfRemoved} {
			for image := range listed {
				imagePool, name, _ := strings.Cut(image, "/")
				if imagePool == pool {
					names = append(names, name)
				}
			}
		}

		slices.Sort(names)

		return json.Marshal(names)
	default:
		return nil, fmt.Errorf("unknown image verb %q", verb)
	}
}

func valueAfter(args []string, key string) string {
	for i := range len(args) - 1 {
		if args[i] == key {
			return args[i+1]
		}
	}

	return ""
}

func cacheClient(t *testing.T, f *cacheFake, opts ...Option) *Client {
	t.Helper()

	c, err := New(valid(), append([]Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
		withRunner(f.run), withFilesystemVerifier(func(context.Context, string) (storecontract.Filesystem, error) {
			return storecontract.Filesystem{
				Type: "ext4", UUID: "dcab7af5-4ae7-4cc1-8ddb-1db18956c389", Clean: true,
			}, nil
		}), WithCacheSessions(f.readSessions)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// readSessions answers the node's cache sessions for Evict: the names in
// inSession, or sessionsErr.
func (f *cacheFake) readSessions() (func(string) bool, error) {
	if f.sessionsErr != nil {
		return nil, f.sessionsErr
	}

	return func(name string) bool { return f.inSession[name] }, nil
}

func (f *cacheFake) ranWith(fragments ...string) bool {
	for _, call := range f.calls {
		if slices.ContainsFunc(fragments, func(fragment string) bool {
			return !slices.Contains(call, fragment)
		}) {
			continue
		}

		return true
	}

	return false
}

func TestCacheLockStaleAfterIsTenMinutes(t *testing.T) {
	t.Parallel()

	if CacheLockStaleAfter != 10*time.Minute {
		t.Fatalf("cache-index recovery begins after %s, want the documented ten-minute bound",
			CacheLockStaleAfter)
	}
}

func TestCacheIndexLockWaitIncludesRecoveryMargin(t *testing.T) {
	t.Parallel()

	const minimumRecoveryGap = 30 * time.Second
	wantMinimum := CacheLockStaleAfter + HeartbeatObservation + minimumRecoveryGap
	if cacheLockRecoveryGap < minimumRecoveryGap || cacheLockWaitLimit < wantMinimum {
		t.Fatalf("cache-index wait limit %s does not include the %s recovery margin after %s",
			cacheLockWaitLimit, minimumRecoveryGap, CacheLockStaleAfter+HeartbeatObservation)
	}
}

func TestCacheIndexLockReleasesAnInitialAddCommittedAsItsCallerCancels(t *testing.T) {
	t.Parallel()

	addErr := errors.New("lock add response was lost")
	ctx, cancel := context.WithCancel(t.Context())
	f := newCacheFake()
	f.cancelLockAddOn = 1
	f.cancelLockAdd = cancel
	f.committedLockAddErr = addErr
	c := cacheClient(t, f)

	ran := false
	err := c.withCacheLock(ctx, time.Now(), func(time.Time) error {
		ran = true

		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ambiguously acknowledged canceled acquisition returned %v, want cancellation", err)
	}
	if !errors.Is(err, addErr) {
		t.Fatalf("ambiguously acknowledged canceled acquisition lost the add failure: %v", err)
	}
	if ran {
		t.Fatal("cache work ran after its caller canceled during lock acquisition")
	}
	if f.lockCookie != "" {
		t.Fatalf("canceled acquisition stranded cache-index lock %q", f.lockCookie)
	}
}

func TestCacheIndexLockReleasesAPostBreakAddCommittedAsItsCallerCancels(t *testing.T) {
	t.Parallel()

	addErr := errors.New("reacquisition response was lost")
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-deadhost-7-deadbeefdeadbeef-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	ctx, cancel := context.WithCancel(t.Context())
	f := newCacheFake()
	f.lockCookie = holder
	f.cancelLockAddOn = 2
	f.cancelLockAdd = cancel
	f.committedLockAddErr = addErr
	c := cacheClient(t, f)
	c.observation = time.Millisecond

	ran := false
	err := c.withCacheLock(ctx, now, func(time.Time) error {
		ran = true

		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ambiguously acknowledged canceled reacquisition returned %v, want cancellation", err)
	}
	if !errors.Is(err, addErr) {
		t.Fatalf("ambiguously acknowledged canceled reacquisition lost the add failure: %v", err)
	}
	if ran {
		t.Fatal("cache work ran after its caller canceled during stale-lock reacquisition")
	}
	if f.lockCookie != "" {
		t.Fatalf("canceled reacquisition stranded cache-index lock %q", f.lockCookie)
	}
	if !f.ranWith("lock", "rm", holder) {
		t.Fatal("the stale holder was not removed before the canceled reacquisition")
	}
	requireLockRemovalsBlocklistNobody(t, f.calls)
}

func TestCacheIndexLockPreservesReleaseFailureAfterCanceledAmbiguousAdds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		holder          string
		cancelLockAddOn int
		lockRemoveErrOn int
	}{
		{name: "initial add", cancelLockAddOn: 1, lockRemoveErrOn: 1},
		{
			name: "post-break add",
			holder: fmt.Sprintf("billet-import-deadhost-7-acdeacdeacdeacde-%d",
				now.Add(-100*CacheLockStaleAfter).Unix()),
			cancelLockAddOn: 2,
			lockRemoveErrOn: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			addErr := errors.New("lock add response was lost")
			releaseErr := errors.New("lock release response was lost")
			ctx, cancel := context.WithCancel(t.Context())
			f := newCacheFake()
			f.lockCookie = tc.holder
			f.cancelLockAddOn = tc.cancelLockAddOn
			f.cancelLockAdd = cancel
			f.committedLockAddErr = addErr
			f.lockRemoveErrOn = tc.lockRemoveErrOn
			f.lockRemoveErr = releaseErr
			c := cacheClient(t, f)
			c.observation = time.Millisecond

			err := c.withCacheLock(ctx, now, func(time.Time) error {
				t.Fatal("cache work ran after cancellation during ambiguous lock acquisition")

				return nil
			})
			for name, want := range map[string]error{
				"add": addErr, "cancellation": context.Canceled, "release": releaseErr,
			} {
				if !errors.Is(err, want) {
					t.Errorf("canceled ambiguous acquisition lost its %s failure: %v", name, err)
				}
			}
		})
	}
}

// AN ADD THAT LANDED AFTER ITS ATTEMPT GAVE UP IS TAKEN BACK BY THE NEXT ONE.
// Measured 2026-10-03: a cache-index `lock add` killed at the rbd bound was
// committed afterwards, nothing owned it, and every cache operation on the site
// waited out the ten-minute stale bound. Each case bounds the second caller well
// below that, so a regression fails here instead of waiting.
func TestACacheIndexLockThisProcessAbandonedIsRemovedByItsNextAttempt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(*cacheFake)
		// firstFails says the first caller's own call fails; a lost release still
		// runs the work.
		firstFails bool
	}{
		{
			name: "an add whose answer was lost and which landed afterwards",
			setup: func(f *cacheFake) {
				f.lateLockAddOn = 1
				f.lateLockAddErr = fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
			},
			firstFails: true,
		},
		{
			name: "a release whose removal did not answer",
			setup: func(f *cacheFake) {
				f.lockRemoveErrOn = 1
				f.lockRemoveErr = fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
			},
			firstFails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			tc.setup(f)
			c := cacheClient(t, f)
			c.cacheLockRetry = time.Millisecond

			err := c.withCacheLock(t.Context(), time.Now(), func(time.Time) error { return nil })
			if tc.firstFails && err == nil {
				t.Fatal("the first caller reported success although its lock was left behind")
			}
			var first string
			for _, call := range f.calls {
				if i := slices.Index(call, "add"); i >= 0 && slices.Contains(call, "lock") {
					first = call[i+2]

					break
				}
			}
			if first == "" {
				t.Fatal("the first caller never added a lock")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ran := false
			if err := c.withCacheLock(ctx, time.Now(), func(time.Time) error {
				ran = true

				return nil
			}); err != nil {
				t.Fatalf("the next caller could not take the lock the first abandoned: %v", err)
			}
			if !ran {
				t.Fatal("the next caller's work did not run")
			}
			if !f.ranWith("lock", "rm", first) {
				t.Fatalf("the abandoned lock %q was never removed", first)
			}
			requireLockRemovalsBlocklistNobody(t, f.calls)
			if f.lockCookie != "" || f.pendingCookie != "" {
				t.Fatalf("a lock is still held after both callers finished: %q %q",
					f.lockCookie, f.pendingCookie)
			}
		})
	}
}

// A YOUNG LOCK THIS PROCESS NEVER ABANDONED IS ANOTHER HOLDER'S, and is waited
// for rather than removed.
func TestACacheIndexLockHeldUnderAnotherCookieIsNotRemoved(t *testing.T) {
	t.Parallel()

	now := time.Now()
	holder := fmt.Sprintf("billet-import-otherhost-9-0123456789abcdef-%d", now.Unix())
	f := newCacheFake()
	f.lockCookie = holder
	c := cacheClient(t, f)
	c.abandon(c.cacheIndex(), "billet-import-thishost-1-fedcba9876543210-1")

	lock, err := c.takeLock(t.Context(), c.cacheIndex(),
		"billet-import-thishost-1-0011223344556677-1", now, CacheLockStaleAfter)
	if lock != nil || !errors.Is(err, errLockContended) {
		t.Fatalf("taking a lock another holder holds returned %v, %v; want contention", lock, err)
	}
	if f.lockLists == 0 {
		t.Fatal("the holder was never listed, so the exclusion decision was not reached")
	}
	if f.ranWith("lock", "rm", holder) || f.lockCookie != holder {
		t.Fatal("another holder's young lock was removed")
	}
}

// A WAITER DOES NOT RE-CREATE AN INDEX IT HAS SEEN. Each retry used to start three
// rbd processes, one of them a create that could only fail, and under a restart's
// burst of attaches the waiters' processes slowed the holder they waited on.
func TestACacheLockWaiterCreatesTheIndexOnlyUntilItHasSeenIt(t *testing.T) {
	t.Parallel()

	now := time.Now()
	f := newCacheFake()
	f.lockCookie = fmt.Sprintf("billet-import-otherhost-7-0123456789abcdef-%d", now.Unix())
	f.releaseOn = 4
	c := cacheClient(t, f)
	c.cacheLockRetry = time.Millisecond

	creates := func() int {
		n := 0
		for _, call := range f.calls {
			if slices.Contains(call, "create") && slices.Contains(call, c.cacheIndex()) {
				n++
			}
		}

		return n
	}

	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err != nil {
		t.Fatalf("withCacheLock: %v", err)
	}

	if f.lockAdds != 4 {
		t.Fatalf("the lock was taken on attempt %d, want 4, so the waiting under test never happened",
			f.lockAdds)
	}
	if got := creates(); got != 1 {
		t.Errorf("a waiter ran `rbd create` on the index %d times over %d attempts, want once",
			got, f.lockAdds)
	}

	// AN INDEX THAT DISAPPEARS IS CREATED AGAIN, so remembering it cannot strand a
	// deployment whose index was removed.
	f.lockAddErr = cacheExitError{code: 2, message: "exit status 2"}
	f.lockAddErrOn = f.lockAdds + 1
	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err == nil {
		t.Fatal("withCacheLock succeeded although `lock add` answered ENOENT, so the index was never seen to go")
	}
	f.lockAddErr = nil

	before := creates()
	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err != nil {
		t.Fatalf("withCacheLock after the index went: %v", err)
	}
	if creates() != before+1 {
		t.Errorf("after `lock add` answered ENOENT the next attempt did not create the index again")
	}
}

func TestCacheIndexLockReclaimsAHolderThatWasFreshWhenWaitingBegan(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-deadhost-7-0123456789abcdef-%d", now.Unix())
	f := newCacheFake()
	f.lockCookie = holder
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockRetry = time.Millisecond
	elapsedCalls := 0
	c.cacheLockElapsed = func() time.Duration {
		elapsedCalls++
		if elapsedCalls == 1 {
			return CacheLockStaleAfter + time.Second
		}

		return CacheLockStaleAfter + c.observation + 2*time.Second
	}

	lockedAt := time.Time{}

	// GENEROUS ON THE WALL CLOCK, DETERMINISTIC ON THE PROPERTY.
	//
	// This carried 100ms, which is not a bound on anything the test asserts — it
	// is a bound on how long the machine takes to run two fake commands and a
	// 1ms timer. The happy path finishes in 0.00s, so 100ms reads like ample
	// headroom, and it is not: all it takes is the goroutine being descheduled
	// once, which a saturated `-race` run of the whole repository does regularly.
	// That is what made this test flake in CI.
	//
	// "Within one bounded wait" is a claim about the number of RETRIES, so it is
	// asserted as one below, off the controlled clock rather than the real one.
	// This deadline is now only a net against a genuine hang.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := c.withCacheLock(ctx, now, func(at time.Time) error {
		lockedAt = at

		return nil
	}); err != nil {
		t.Fatalf("fresh leaked cache-index lock was not reclaimed within one bounded wait: %v", err)
	}

	// EXACTLY ONE RETRY, which is what "one bounded wait" means and what the wall
	// clock was standing in for. withCacheLock reads the elapsed clock once per
	// retry to age its next attempt, and once more to stamp lockedAt — so two
	// calls is one wait, and a third would be a second wait.
	if elapsedCalls != 2 {
		t.Errorf("the lock was reclaimed after %d elapsed-clock reads, want 2 — one retry to "+
			"age the attempt past the holder's staleness, then the stamp. More than that is "+
			"more than one bounded wait", elapsedCalls)
	}
	if !f.ranWith("lock", "rm", holder) {
		t.Fatalf("the initially fresh leaked holder was not reclaimed; billet ran %v", f.calls)
	}
	requireLockRemovalsBlocklistNobody(t, f.calls)
	if !lockedAt.After(now.Add(CacheLockStaleAfter + c.observation)) {
		t.Fatalf("cache work began at %s, before the controlled stale recovery completed", lockedAt)
	}
}

func TestCacheIndexLockRecoversOnItsOwnStaleBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	staleCookie := fmt.Sprintf("billet-import-deadhost-7-deadbeefdeadbeef-%d",
		now.Add(-CacheLockStaleAfter-time.Minute).Unix())
	f := newCacheFake()
	f.lockCookie = staleCookie
	c := cacheClient(t, f)
	c.observation = time.Millisecond

	ran := false
	if err := c.withCacheLock(t.Context(), now, func(time.Time) error {
		ran = true

		return nil
	}); err != nil {
		t.Fatalf("a silent cache-index lock past its recovery bound was not reclaimed: %v", err)
	}
	if !ran {
		t.Fatal("the cache operation never resumed after reclaiming its stale lock")
	}
	if !f.ranWith("lock", "rm", staleCookie) {
		t.Fatalf("the stale cache-index holder was not removed; billet ran %v", f.calls)
	}
}

func TestCacheIndexLockKeepsASilentHolderInsideItsBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-feedfacefeedface-%d",
		now.Add(-CacheLockStaleAfter+time.Minute).Unix())
	f := newCacheFake()
	f.lockCookie = holder
	f.releaseOn = 2
	c := cacheClient(t, f)
	c.cacheLockRetry = time.Millisecond

	ran := false
	if err := c.withCacheLock(t.Context(), now, func(time.Time) error {
		ran = true

		return nil
	}); err != nil {
		t.Fatalf("cache work did not resume after a recent holder released the index: %v", err)
	}
	if !ran {
		t.Fatal("cache work never ran after the recent holder released the index")
	}
	if f.lockAdds != 2 {
		t.Fatalf("billet tried to take the cache-index lock %d times, want one wait and one retry", f.lockAdds)
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet removed a cache-index holder before its recovery bound")
	}
	if f.ranWith("image-meta", "get", heartbeatKey(holder)) {
		t.Fatal("billet waited through heartbeat observations for a holder too recent to break")
	}
}

func TestCacheIndexLockKeepsAnOldHolderWhoseHeartbeatMoves(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-abcd1234abcd1234-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	beats := 0
	f := newCacheFake()
	f.lockCookie = holder
	f.releaseOn = 2
	f.heartbeat = func() string {
		beats++

		return strconv.Itoa(beats)
	}
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockRetry = time.Millisecond

	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err != nil {
		t.Fatalf("cache work did not resume after the live old holder released the index: %v", err)
	}
	if beats != 2 {
		t.Fatalf("billet read %d heartbeats, want the two observations needed for liveness", beats)
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet removed a live cache-index holder because of its age")
	}
}

func TestCacheIndexLockRefusesToBreakWhenHeartbeatCannotBeRead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-aaaaaaaaaaaaaaaa-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	heartbeatErr := cacheExitError{code: 13, message: "rbd: permission denied"}
	f := newCacheFake()
	f.lockCookie = holder
	f.heartbeatErr = heartbeatErr
	c := cacheClient(t, f)
	c.observation = time.Millisecond

	ran := false
	err := c.withCacheLock(t.Context(), now, func(time.Time) error {
		ran = true

		return nil
	})
	if !errors.Is(err, heartbeatErr) {
		t.Fatalf("unreadable holder heartbeat returned %v, want the Ceph failure", err)
	}
	if ran {
		t.Fatal("cache work ran without proving the old holder was silent")
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet broke an old holder whose heartbeat could not be read")
	}
}

func TestCacheIndexLockRefusesToBreakOnAMalformedHeartbeat(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-bbbbbbbbbbbbbbbb-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	f := newCacheFake()
	f.lockCookie = holder
	f.heartbeat = func() string { return "not-a-counter" }
	c := cacheClient(t, f)
	c.observation = time.Millisecond

	ran := false
	err := c.withCacheLock(t.Context(), now, func(time.Time) error {
		ran = true

		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "invalid heartbeat counter") {
		t.Fatalf("malformed holder heartbeat returned %v, want a fail-closed diagnostic", err)
	}
	if ran {
		t.Fatal("cache work ran without a valid heartbeat observation")
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet broke an old holder whose heartbeat was malformed")
	}
}

func TestCacheIndexLockRetriesWhenAnOldHolderReleasesDuringObservation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-f1a15eedf1a15eed-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	reads := 0
	f := newCacheFake()
	f.lockCookie = holder
	f.heartbeat = func() string {
		reads++
		if reads == 2 {
			f.lockCookie = ""
			f.heartbeatErr = errors.New("rbd: (2) No such file or directory")

			return ""
		}

		return "1"
	}
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockRetry = time.Millisecond

	ran := false
	if err := c.withCacheLock(t.Context(), now, func(time.Time) error {
		ran = true

		return nil
	}); err != nil {
		t.Fatalf("cache work did not retry after the observed holder released normally: %v", err)
	}
	if !ran {
		t.Fatal("cache work never ran after the observed holder released")
	}
	if f.lockAdds != 2 {
		t.Fatalf("billet attempted the lock %d times, want the observed holder then one retry", f.lockAdds)
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet tried to remove a holder that had already released the index")
	}
}

func TestCacheIndexLockRetriesWhenAHolderReleasesAfterRevalidation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-f1a1ace0f1a1ace0-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	f := newCacheFake()
	f.lockCookie = holder
	f.releaseAfterLockList = 2
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockRetry = time.Millisecond

	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err != nil {
		t.Fatalf("cache work did not retry after the revalidated holder released: %v", err)
	}
	if f.lockAdds != 2 {
		t.Fatalf("billet attempted the lock %d times, want the raced holder then one retry", f.lockAdds)
	}
}

func TestCacheIndexLockRetriesWhenAReacquisitionWinnerAlreadyReleased(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-deadhost-7-decafbaddecafbad-%d",
		now.Add(-100*CacheLockStaleAfter).Unix())
	f := newCacheFake()
	f.lockCookie = holder
	f.lockAddErr = cacheExitError{code: 16, message: "exit status 16"}
	f.lockAddErrOn = 2
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockRetry = time.Millisecond

	if err := c.withCacheLock(t.Context(), now, func(time.Time) error { return nil }); err != nil {
		t.Fatalf("cache work did not retry after the reacquisition winner released: %v", err)
	}
	if f.lockAdds != 3 {
		t.Fatalf("billet attempted the lock %d times, want stale holder, lost race, and retry", f.lockAdds)
	}
}

func TestCacheIndexLockStopsWaitingWhenItsCallerCancels(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-ca11ed00ca11ed00-%d",
		now.Add(-time.Minute).Unix())
	readErr := fmt.Errorf("lock listing observed cancellation: %w", context.Canceled)
	ctx, cancel := context.WithCancel(t.Context())
	f := newCacheFake()
	f.lockCookie = holder
	f.onLockList = cancel
	f.lockListCanceledErr = readErr
	c := cacheClient(t, f)
	c.cacheLockRetry = time.Hour

	ran := false
	err := c.withCacheLock(ctx, now, func(time.Time) error {
		ran = true

		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cache-index wait returned %v, want context.Canceled", err)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("exit-16 reconciliation did not preserve caller cancellation at the lock read: %v", err)
	}
	if ran {
		t.Fatal("cache work ran without acquiring the index after cancellation")
	}
	if f.lockAdds != 1 {
		t.Fatalf("billet attempted the lock %d times after cancellation, want one", f.lockAdds)
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet removed a live cache-index holder when its own caller cancelled")
	}
}

func TestCacheIndexLockRefusesAnUnknownHolderWithoutRetrying(t *testing.T) {
	t.Parallel()

	for _, holder := range []string{
		"somebody-elses-tool-1234567890",
		"billet-import-external-tool-1234567890",
		"billet-build-external-tool-1234567890",
	} {
		t.Run(holder, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.lockCookie = holder
			c := cacheClient(t, f)
			c.observation = time.Millisecond
			c.cacheLockRetry = time.Millisecond

			err := c.withCacheLock(t.Context(), time.Now(), func(time.Time) error { return nil })
			if err == nil || !strings.Contains(err.Error(), "age cannot be established") {
				t.Fatalf("unknown cache-index holder returned %v, want a dated fail-closed refusal", err)
			}
			if f.lockAdds != 1 {
				t.Fatalf("billet attempted an unknown cache-index holder %d times, want one", f.lockAdds)
			}
			if f.ranWith("lock", "rm") {
				t.Fatal("billet removed a cache-index holder whose age it could not establish")
			}
		})
	}
}

func TestCacheIndexLockDoesNotRetryNonContentionAddFailures(t *testing.T) {
	t.Parallel()

	for _, holder := range []string{
		"",
		"billet-import-otherhost-7-beadbeadbeadbead-1234567890",
	} {
		t.Run(map[bool]string{true: "empty listing", false: "populated listing"}[holder == ""],
			func(t *testing.T) {
				t.Parallel()

				permissionErr := cacheExitError{code: 13, message: "rbd: permission denied"}
				f := newCacheFake()
				f.lockCookie = holder
				f.lockAddErr = permissionErr
				c := cacheClient(t, f)
				c.cacheLockRetry = time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()

				err := c.withCacheLock(ctx, time.Now(), func(time.Time) error { return nil })
				if !errors.Is(err, permissionErr) {
					t.Fatalf("non-contention lock-add failure returned %v, want the original error", err)
				}
				if f.lockAdds != 1 {
					t.Fatalf("non-contention lock-add failure was attempted %d times, want one", f.lockAdds)
				}
				if f.ranWith("lock", "rm") {
					t.Fatal("billet removed a holder after a non-contention lock-add failure")
				}
			})
	}
}

func TestAcquireWriterStartsItsLifetimeAfterCacheIndexContention(t *testing.T) {
	t.Parallel()

	now := time.Now()
	ttl := time.Minute
	f := newCacheFake()
	f.lockCookie = fmt.Sprintf("billet-import-livehost-7-de1a9ed0de1a9ed0-%d",
		now.Add(-time.Minute).Unix())
	f.releaseOn = 2
	c := cacheClient(t, f)
	c.cacheLockRetry = 20 * time.Millisecond

	lease, _, err := c.acquireWriterAt(t.Context(), "acme/api/npm", "job-1", ttl, now)
	if err != nil {
		t.Fatalf("AcquireWriter after contention: %v", err)
	}
	if extension := lease.Expires.Sub(now.Add(ttl)); extension < 10*time.Millisecond {
		t.Fatalf("writer lifetime began before the cache-index wait; extension = %s, want at least 10ms", extension)
	}
}

func TestAcquireWriterStartsItsLifetimeAfterStaleLockObservation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	ttl := time.Minute
	f := newCacheFake()
	f.lockCookie = fmt.Sprintf("billet-import-deadhost-7-0b5e7ed00b5e7ed0-%d",
		now.Add(-CacheLockStaleAfter-time.Minute).Unix())
	c := cacheClient(t, f)
	c.observation = time.Millisecond
	c.cacheLockElapsed = func() time.Duration { return 2 * time.Minute }

	lease, _, err := c.acquireWriterAt(t.Context(), "acme/api/npm", "job-1", ttl, now)
	if err != nil {
		t.Fatalf("AcquireWriter after stale-lock observation: %v", err)
	}
	if want := now.Add(2*time.Minute + ttl); !lease.Expires.Equal(want) {
		t.Fatalf("writer expires at %s, want post-acquisition time %s", lease.Expires, want)
	}
}

func TestPublishLockDoesNotInheritTheCacheRecoveryBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	holder := fmt.Sprintf("billet-import-livehost-7-cafebabecafebabe-%d",
		now.Add(-CacheLockStaleAfter-time.Minute).Unix())
	f := newCacheFake()
	f.lockCookie = holder
	c := cacheClient(t, f)
	c.observation = time.Millisecond

	if _, err := c.TakePublishLock(t.Context(), now); err == nil {
		t.Fatal("the golden-image publish lock inherited the shorter cache recovery bound")
	}
	if f.ranWith("lock", "rm", holder) {
		t.Fatal("billet removed a live golden-image publisher at the cache recovery bound")
	}
}

func TestCacheMatchUsesExactThenNewestWithinTheFirstRestorePrefix(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	pointers := []cachePointer{
		{Key: "scope/npm-linux-old", Generation: "g-old", PublishedAt: now.Add(-time.Hour)},
		{Key: "scope/npm-linux-new", Generation: "g-new", PublishedAt: now},
		{Key: "scope/npm-other", Generation: "g-other", PublishedAt: now.Add(time.Hour)},
	}
	f.metadata[c.cacheIndex()] = map[string]string{}
	for _, pointer := range pointers {
		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatalf("marshal pointer: %v", err)
		}
		f.metadata[c.cacheIndex()][pointerKey(pointer.Key)] = string(encoded)
	}

	key, generation, err := c.Match(t.Context(), "scope/missing",
		[]string{"scope/npm-linux-", "scope/npm-"})
	if err != nil || key != "scope/npm-linux-new" || generation != "g-new" {
		t.Fatalf("restore match = %q %q, %v", key, generation, err)
	}
	key, generation, err = c.Match(t.Context(), "scope/npm-linux-old", []string{"scope/npm-"})
	if err != nil || key != "scope/npm-linux-old" || generation != "g-old" {
		t.Fatalf("exact match = %q %q, %v", key, generation, err)
	}
}

// TestCacheLookupsNeverTakeTheIndexLock proves Match and Current read lock-free.
// A crashed holder that keeps heartbeating holds the cache-index lock past any
// stale-break, so a reader that took the lock would stall every job's every
// cache step for the full 12-minute recovery bound. The lookups must not touch
// the lock at all. The sentinel lockAddErr gives the assertion teeth: if a
// lookup ever attempts `lock add`, it fails fast with this error rather than
// returning the pointer, so reverting either lookup to withCacheLock turns the
// hits below into errors instead of a 12-minute hang.
func TestCacheLookupsNeverTakeTheIndexLock(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.lockCookie = "held-by-a-crashed-writer"
	f.locker = "client.9999"
	f.lockAddErr = errors.New("a cache lookup must not take the cache-index lock")

	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	pointer := cachePointer{Key: "scope/npm", Generation: "g1", PublishedAt: now}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey("scope/npm"): string(encoded)}

	key, generation, err := c.Match(t.Context(), "scope/npm", nil)
	if err != nil || key != "scope/npm" || generation != "g1" {
		t.Fatalf("exact Match behind a held lock = %q %q, %v; want a lock-free hit", key, generation, err)
	}
	key, generation, err = c.Match(t.Context(), "scope/absent", []string{"scope/"})
	if err != nil || key != "scope/npm" || generation != "g1" {
		t.Fatalf("prefix Match behind a held lock = %q %q, %v; want a lock-free hit", key, generation, err)
	}
	generation, err = c.Current(t.Context(), "scope/npm")
	if err != nil || generation != "g1" {
		t.Fatalf("Current behind a held lock = %q, %v; want a lock-free hit", generation, err)
	}

	if f.lockAdds != 0 {
		t.Fatalf("cache lookups took the index lock %d time(s); reads must be lock-free", f.lockAdds)
	}
}

// TestCacheLookupsMissCleanlyIncludingAColdIndex proves the miss branches keep
// the wrapped ErrMiss identity the fail-open contract depends on, both against a
// populated index with no matching key and against a cold site whose
// .cache-index image does not exist yet — the case the removed lock used to
// paper over by lazily creating the image before every lookup.
func TestCacheLookupsMissCleanlyIncludingAColdIndex(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.metadata[c.cacheIndex()] = map[string]string{}

	if _, _, err := c.Match(t.Context(), "scope/absent", []string{"scope/"}); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Match with no entries = %v, want ErrMiss", err)
	}
	if _, err := c.Current(t.Context(), "scope/absent"); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Current with no entries = %v, want ErrMiss", err)
	}

	cold := newCacheFake()
	cc := cacheClient(t, cold)
	cold.missingImages = map[string]bool{cc.cacheIndex(): true}

	if _, _, err := cc.Match(t.Context(), "scope/absent", []string{"scope/"}); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Match on a cold index = %v, want ErrMiss", err)
	}
	if _, err := cc.Current(t.Context(), "scope/absent"); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Current on a cold index = %v, want ErrMiss", err)
	}
	// A lookup must observe the cold index, not create it: creating an RBD image
	// is a writer's job, and a read that did so would be a write side effect.
	if cold.ranWith("create") {
		t.Fatal("a cold-index lookup created the .cache-index image; reads must not create it")
	}
}

// TestCacheEvictFailsClosedWhenItCannotReadTheIndex proves the strict error
// handling in cacheIndexMetadata: if the index metadata list fails, Evict must
// surface the error, not proceed with an empty protected set and sweep every old
// unmapped cache image. (A merely-absent index is not this case — takeLock
// recreates it before the list — so the realistic failure is a metadata list
// error, e.g. a transient cluster fault.)
func TestCacheEvictFailsClosedWhenItCannotReadTheIndex(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.metaListErr = errors.New("rbd: error listing image metadata: (108) Cannot send after transport endpoint shutdown")
	// An old, unmapped generation image with no pointer or lease protecting it.
	// If the metadata error were softened to an empty view, Evict would compute
	// an empty protected set and delete this — so seeding it gives the no-removal
	// assertion something real to protect.
	f.images[c.cfg.CachePool+"/cache-g-1000000000-0123456789abcdef01234567"] = true

	err := c.Evict(t.Context(), 7*24*time.Hour)
	if err == nil {
		t.Fatal("Evict returned nil when it could not read the index; it must fail closed")
	}
	// An image removal is `rbd rm <handle>` or `rbd trash mv <handle>`; the
	// lock-release `lock rm` is not one, so match the verb specifically rather
	// than any call containing "rm".
	for _, call := range f.calls {
		if slices.Contains(call, "lock") {
			continue
		}
		if slices.Contains(call, "rm") || (slices.Contains(call, "trash") && slices.Contains(call, "mv")) {
			t.Fatalf("Evict removed an image (%v) while it could not read the index", call)
		}
	}
}

// TestCacheMatchReturnsTheRepublishedGenerationNotTheScanned proves Match hands
// back the CONFIRMED pointer's generation, not the one captured in the torn
// list. The hook rewrites the pointer to a new generation under the same key
// after the list is taken, so a fix that returned the scanned (now superseded)
// generation would be the exact spurious-hit this guards against.
func TestCacheMatchReturnsTheRepublishedGenerationNotTheScanned(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	scanned := cachePointer{Key: "scope/npm", Generation: "g-old", PublishedAt: now}
	encoded, err := json.Marshal(scanned)
	if err != nil {
		t.Fatalf("marshal scanned: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey("scope/npm"): string(encoded)}
	f.onMetaList = func() {
		republished := cachePointer{Key: "scope/npm", Generation: "g-republished", PublishedAt: now}
		enc, mErr := json.Marshal(republished)
		if mErr != nil {
			t.Errorf("marshal republished: %v", mErr)

			return
		}
		f.metadata[c.cacheIndex()][pointerKey("scope/npm")] = string(enc)
	}

	key, generation, err := c.Match(t.Context(), "scope/absent", []string{"scope/"})
	if err != nil || key != "scope/npm" || generation != "g-republished" {
		t.Fatalf("Match after a republish = %q %q, %v; want the confirmed g-republished", key, generation, err)
	}

	// The republished generation must come from a single atomic point-read, not
	// a second (still torn) list: prove there was exactly one image-meta list and
	// a get of the candidate's pointer key.
	lists := 0
	for _, call := range f.calls {
		if slices.Contains(call, "image-meta") && slices.Contains(call, "list") {
			lists++
		}
	}
	if lists != 1 {
		t.Fatalf("Match issued %d image-meta list calls; the confirm must be a point-read, not a re-list", lists)
	}
	if !f.ranWith("image-meta", "get", pointerKey("scope/npm")) {
		t.Fatal("Match did not point-read the candidate's pointer key to confirm it")
	}
}

// TestCacheMatchDoesNotFallToALowerPrefixWhenTheFirstWasReaped pins the
// restore-prefix priority under the torn-list race: the first prefix matched a
// pointer in the listed view, so even though that pointer is reaped before the
// confirm, Match must miss rather than silently return a lower-priority prefix's
// cache the atomic read would never have chosen.
func TestCacheMatchDoesNotFallToALowerPrefixWhenTheFirstWasReaped(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	specific := cachePointer{Key: "scope/npm-linux-1", Generation: "g-specific", PublishedAt: now}
	broad := cachePointer{Key: "scope/npm-2", Generation: "g-broad", PublishedAt: now}
	for _, pointer := range []cachePointer{specific, broad} {
		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if f.metadata[c.cacheIndex()] == nil {
			f.metadata[c.cacheIndex()] = map[string]string{}
		}
		f.metadata[c.cacheIndex()][pointerKey(pointer.Key)] = string(encoded)
	}
	f.onMetaList = func() {
		delete(f.metadata[c.cacheIndex()], pointerKey("scope/npm-linux-1"))
	}

	key, generation, err := c.Match(t.Context(), "scope/absent",
		[]string{"scope/npm-linux-", "scope/npm-"})
	if !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Match = %q %q, %v; a reaped first-prefix candidate must miss, "+
			"not fall to the broader prefix's g-broad", key, generation, err)
	}
}

// TestCacheMatchConfirmsAPrefixCandidateAgainstAReapDuringTheList proves the
// prefix scan never returns a hit for a generation reaped while the paged
// image-meta list was being read. The hook deletes the candidate pointer after
// the list captured it, so the confirming point-read misses; Match must fall to
// ErrMiss rather than hand back a pointer to a generation that no longer exists
// (a spurious hit is the one direction the cache contract cannot take).
func TestCacheMatchConfirmsAPrefixCandidateAgainstAReapDuringTheList(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	pointer := cachePointer{Key: "scope/npm", Generation: "g-reaped", PublishedAt: now}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey("scope/npm"): string(encoded)}
	f.onMetaList = func() {
		delete(f.metadata[c.cacheIndex()], pointerKey("scope/npm"))
	}

	key, generation, err := c.Match(t.Context(), "scope/absent", []string{"scope/"})
	if !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("Match with a candidate reaped mid-list = %q %q, %v; want ErrMiss, "+
			"not a hit on a gone generation", key, generation, err)
	}
}

func TestACachePointerPublishesOnlyACompleteImmutableCandidate(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now()

	volume, err := c.Create(t.Context(), "acme/api/npm", 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	lease, fence, err := c.acquireWriterAt(t.Context(), "acme/api/npm", "lease-17", time.Minute, now)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	candidate, err := c.snapshotAt(t.Context(), volume, now)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if err := c.publishCASAt(t.Context(), "acme/api/npm", "", candidate, lease, fence, now); err != nil {
		t.Fatalf("PublishCAS: %v", err)
	}
	if err := c.publishCASAt(t.Context(), "acme/api/npm", "", candidate, lease, fence, now); err != nil {
		t.Fatalf("an ambiguously acknowledged PublishCAS could not be retried: %v", err)
	}

	clone, err := c.Clone(t.Context(), "acme/api/npm", "")
	if err != nil {
		t.Fatalf("Clone current: %v", err)
	}

	if clone.Generation != candidate.Generation {
		t.Errorf("clone generation = %q, want %q", clone.Generation, candidate.Generation)
	}

	if clone.Device == "" || clone.Lease.ID == "" {
		t.Errorf("clone is not a mapped, eviction-protected volume: %+v", clone)
	}

	if f.images[volume.Handle] {
		t.Error("the writable source clone survived after its immutable candidate was made")
	}
}

func TestPublishCASRefusesAStaleExpectedGenerationAndFence(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now()
	key := "acme/api/go"

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	lease, fence, err := c.acquireWriterAt(t.Context(), key, "lease-1", time.Minute, now)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	candidate, err := c.snapshotAt(t.Context(), volume, now)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	err = c.publishCASAt(t.Context(), key, "generation-that-was-never-current", candidate, lease, fence, now)
	moved, ok := errors.AsType[*storecontract.PointerMovedError](err)
	if !errors.Is(err, storecontract.ErrConflict) || !ok || moved.Expected != "generation-that-was-never-current" {
		t.Fatalf("stale expected generation returned %v, want a PointerMovedError", err)
	}

	err = c.publishCASAt(t.Context(), key, "", candidate, lease, fence+1, now)
	if !errors.Is(err, storecontract.ErrConflict) {
		t.Fatalf("unissued fence returned %v, want ErrConflict", err)
	}
	// AN UNISSUED FENCE IS NOT A MOVED POINTER, though both are conflicts.
	if moved, ok := errors.AsType[*storecontract.PointerMovedError](err); ok {
		t.Fatalf("an unissued fence's refusal reads as a moved pointer: %v", moved)
	}

	if _, err := c.Clone(t.Context(), key, ""); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("a refused publication changed the pointer: %v", err)
	}
}

func TestAnUntrustedCallerCanDiscardWithoutPublishing(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	volume, err := c.Create(t.Context(), "acme/api/pr", 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	if _, err := c.Clone(t.Context(), volume.Key, ""); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("discarding a PR write published something: %v", err)
	}
}

func TestDiscardResolvesTheCurrentMappingInsteadOfTrustingAStoredDevice(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	const (
		handle        = "billet-cache/cache-v-1790048184-0123456789abcdef01234567"
		currentDevice = "/dev/rbd8"
		reusedDevice  = "/dev/rbd7"
	)
	f.images[handle] = true
	f.mappings[currentDevice] = handle
	f.mappings[reusedDevice] = "billet-cache/cache-v-another-job"

	volume := storecontract.Volume{Handle: handle, Device: reusedDevice}
	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	if _, ok := f.mappings[currentDevice]; ok {
		t.Fatal("Discard left the volume's current mapping in place")
	}
	if got := f.mappings[reusedDevice]; got != "billet-cache/cache-v-another-job" {
		t.Fatalf("Discard touched a reused device: mapping = %q", got)
	}
	if f.images[handle] {
		t.Fatal("Discard left the cache image in place")
	}

	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("idempotent Discard: %v", err)
	}
}

func TestAPointerWriteFailureLeavesThePreviousPointerUntouched(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now()
	key := "acme/api/cargo"

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	lease, fence, err := c.acquireWriterAt(t.Context(), key, "lease-1", time.Minute, now)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	candidate, err := c.snapshotAt(t.Context(), volume, now)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	f.failMeta = pointerKey(key)
	if err := c.publishCASAt(t.Context(), key, "", candidate, lease, fence, now); err == nil {
		t.Fatal("PublishCAS succeeded although the pointer write failed")
	}

	if _, err := c.Clone(t.Context(), key, ""); !errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("the failed pointer became visible: %v", err)
	}

	if !f.images[candidate.Handle] {
		t.Error("the failed publication did not leave an orphan candidate for GC")
	}
}

func TestAGenerationRecordFailureLeavesThePreviousPointerUntouched(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now()
	key := "acme/api/cargo"

	firstVolume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	firstLease, firstFence, err := c.acquireWriterAt(
		t.Context(), key, "lease-1", time.Minute, now,
	)
	if err != nil {
		t.Fatalf("AcquireWriter first: %v", err)
	}
	first, err := c.snapshotAt(t.Context(), firstVolume, now)
	if err != nil {
		t.Fatalf("Snapshot first: %v", err)
	}
	if err := c.publishCASAt(
		t.Context(), key, "", first, firstLease, firstFence, now,
	); err != nil {
		t.Fatalf("PublishCAS first: %v", err)
	}

	secondVolume, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone first: %v", err)
	}
	secondNow := now.Add(time.Second)
	secondLease, secondFence, err := c.acquireWriterAt(
		t.Context(), key, "lease-2", time.Minute, secondNow,
	)
	if err != nil {
		t.Fatalf("AcquireWriter second: %v", err)
	}
	second, err := c.snapshotAt(t.Context(), secondVolume, secondNow)
	if err != nil {
		t.Fatalf("Snapshot second: %v", err)
	}

	f.failMeta = generationKey(key, second.Generation)
	if err := c.publishCASAt(
		t.Context(), key, first.Generation, second, secondLease, secondFence, secondNow,
	); err == nil {
		t.Fatal("PublishCAS succeeded although the generation record write failed")
	}

	current, err := c.Current(t.Context(), key)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if current != first.Generation {
		t.Fatalf("current generation = %q, want previous %q", current, first.Generation)
	}
	if !f.images[second.Handle] {
		t.Error("the failed publication did not leave an orphan candidate for GC")
	}
}

func TestEvictionPreservesAnOldGenerationWhileACloneLeaseIsLive(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	handle := fmt.Sprintf("billet-cache/cache-g-%d-0123456789abcdef01234567", now.Add(-8*24*time.Hour).Unix())
	f.images[handle] = true
	f.metadata[handle] = map[string]string{
		cacheMetaPrefix + "used_at": now.Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano),
	}
	active := cacheActive{
		Key: "acme/api/npm", Handle: handle, Generation: "g1", Expires: now.Add(time.Hour),
	}
	encoded, err := json.Marshal(active)
	if err != nil {
		t.Fatalf("marshal active lease: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{activeKey("lease-1"): string(encoded)}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict with a live clone: %v", err)
	}

	if !f.images[handle] {
		t.Fatal("eviction removed a generation a live clone lease still names")
	}

	active.Expires = now.Add(-time.Hour)
	encoded, err = json.Marshal(active)
	if err != nil {
		t.Fatalf("marshal expired lease: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-1")] = string(encoded)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict after the clone expired: %v", err)
	}

	if f.images[handle] {
		t.Fatal("eviction kept an inactive generation beyond its retention window")
	}
}

func TestALiveClonePreservesItsOldPointerThroughPublication(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	key := "acme/api/long-publication"

	firstVolume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	firstLease, firstFence, err := c.acquireWriterAt(t.Context(), key, "first", time.Hour, old)
	if err != nil {
		t.Fatalf("AcquireWriter first: %v", err)
	}
	first, err := c.snapshotAt(t.Context(), firstVolume, old)
	if err != nil {
		t.Fatalf("Snapshot first: %v", err)
	}
	if err := c.publishCASAt(t.Context(), key, "", first, firstLease, firstFence, old); err != nil {
		t.Fatalf("PublishCAS first: %v", err)
	}

	writable, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone first: %v", err)
	}
	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &pointer); err != nil {
		t.Fatalf("decode pointer: %v", err)
	}
	pointer.UsedAt = old
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("encode old pointer: %v", err)
	}
	f.metadata[c.cacheIndex()][pointerKey(key)] = string(encoded)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict while clone is live: %v", err)
	}
	if current, err := c.Current(t.Context(), key); err != nil || current != first.Generation {
		t.Fatalf("Current after eviction = %q, %v; want %q", current, err, first.Generation)
	}

	secondLease, secondFence, err := c.acquireWriterAt(t.Context(), key, "second", time.Hour, now)
	if err != nil {
		t.Fatalf("AcquireWriter second: %v", err)
	}
	second, err := c.snapshotAt(t.Context(), writable, now)
	if err != nil {
		t.Fatalf("Snapshot second: %v", err)
	}
	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict between snapshot and publication: %v", err)
	}
	if current, err := c.Current(t.Context(), key); err != nil || current != first.Generation {
		t.Fatalf("Current during publication handoff = %q, %v; want %q", current, err, first.Generation)
	}
	if err := c.publishCASAt(
		t.Context(), key, first.Generation, second, secondLease, secondFence, now,
	); err != nil {
		t.Fatalf("PublishCAS second after eviction: %v", err)
	}
}

func TestEvictionReclaimsTheRetiredWriterAfterItsGeneration(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	key := "acme/api/npm"

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease, fence, err := c.acquireWriterAt(t.Context(), key, "lease-1", time.Minute, now)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}
	candidate, err := c.snapshotAt(t.Context(), volume, now)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(f.trash) != 1 {
		t.Fatalf("retired writer count = %d, want 1", len(f.trash))
	}
	if err := c.publishCASAt(t.Context(), key, "", candidate, lease, fence, now); err != nil {
		t.Fatalf("PublishCAS: %v", err)
	}
	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict with a live candidate: %v", err)
	}
	if !f.images[candidate.Handle] || len(f.trash) != 1 {
		t.Fatal("eviction removed a current generation or its retired copy-on-write parent")
	}
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash with a live candidate: %v", err)
	}
	if len(f.trash) != 1 {
		t.Fatal("the purge deleted a retired writer its live generation still reads")
	}

	old := now.Add(-8 * 24 * time.Hour)
	var pointer cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &pointer); err != nil {
		t.Fatalf("decode current pointer: %v", err)
	}
	pointer.UsedAt = old
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("encode expired pointer: %v", err)
	}
	f.metadata[c.cacheIndex()][pointerKey(key)] = string(encoded)
	f.metadata[c.cacheIndex()][generationKey(key, candidate.Generation)] = string(encoded)
	f.metadata[candidate.Handle][cacheMetaPrefix+"used_at"] = old.Format(time.RFC3339Nano)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if f.images[candidate.Handle] {
		t.Fatal("eviction kept the expired generation")
	}
	// THE WRITER GOES IN THE SAME PASS, by the purge between eviction's rounds, and
	// never under the lock every writer waits on: a discarded volume takes minutes
	// to delete.
	if len(f.trash) != 0 {
		t.Fatalf("the pass left %d retired writers after their children were removed", len(f.trash))
	}
	if call := trashDeletedUnderLock(f); call != "" {
		t.Fatalf("eviction ran %q under the cache lock", call)
	}
}

// reclaim alternates eviction and the purge until a round changes nothing, as
// the node's eviction and sweep loops do, and fails the test on either's error.
func reclaim(t *testing.T, c *Client, f *cacheFake) {
	t.Helper()

	for range 16 {
		before := len(f.images) + len(f.trash)

		if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
			t.Fatalf("Evict: %v", err)
		}
		if _, err := c.PurgeTrash(t.Context()); err != nil {
			t.Fatalf("PurgeTrash: %v", err)
		}

		if len(f.images)+len(f.trash) == before {
			return
		}
	}

	t.Fatal("eviction and the purge were still making progress after 16 rounds")
}

func TestEvictionEventuallyReclaimsAMultiGenerationCloneChain(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	key := "acme/api/npm-chain"

	firstVolume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	firstLease, firstFence, err := c.acquireWriterAt(
		t.Context(), key, "lease-1", time.Minute, now,
	)
	if err != nil {
		t.Fatalf("AcquireWriter first: %v", err)
	}
	first, err := c.snapshotAt(t.Context(), firstVolume, now)
	if err != nil {
		t.Fatalf("Snapshot first: %v", err)
	}
	if err := c.publishCASAt(
		t.Context(), key, "", first, firstLease, firstFence, now,
	); err != nil {
		t.Fatalf("PublishCAS first: %v", err)
	}

	secondVolume, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone first: %v", err)
	}
	secondNow := now.Add(time.Second)
	secondLease, secondFence, err := c.acquireWriterAt(
		t.Context(), key, "lease-2", time.Minute, secondNow,
	)
	if err != nil {
		t.Fatalf("AcquireWriter second: %v", err)
	}
	second, err := c.snapshotAt(t.Context(), secondVolume, secondNow)
	if err != nil {
		t.Fatalf("Snapshot second: %v", err)
	}
	if err := c.publishCASAt(
		t.Context(), key, first.Generation, second, secondLease, secondFence, secondNow,
	); err != nil {
		t.Fatalf("PublishCAS second: %v", err)
	}

	for _, candidate := range []storecontract.Candidate{first, second} {
		f.metadata[candidate.Handle][cacheMetaPrefix+"used_at"] = old.Format(time.RFC3339Nano)
	}
	for metadataKey, value := range f.metadata[c.cacheIndex()] {
		if !strings.HasPrefix(metadataKey, cacheMetaPrefix+"pointer.") &&
			!strings.HasPrefix(metadataKey, cacheMetaPrefix+"generation.") {
			continue
		}

		var pointer cachePointer
		if err := json.Unmarshal([]byte(value), &pointer); err != nil {
			t.Fatalf("decode %s: %v", metadataKey, err)
		}
		pointer.UsedAt = old
		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatalf("encode %s: %v", metadataKey, err)
		}
		f.metadata[c.cacheIndex()][metadataKey] = string(encoded)
	}

	reclaim(t, c, f)
	for image := range f.images {
		if strings.Contains(image, "/cache-g-") || strings.Contains(image, "/cache-v-") {
			t.Fatalf("eviction left a cache image after the clone chain expired: %s", image)
		}
	}
	if len(f.trash) != 0 {
		t.Fatalf("eviction left retired writers after the clone chain expired: %v", f.trash)
	}
	if _, ok := f.metadata[c.cacheIndex()][generationKey(key, first.Generation)]; ok {
		t.Fatal("eviction left metadata for the reclaimed parent generation")
	}
}

func TestLineageCompactionLetsEvictionReclaimHistoryBehindAnActiveCache(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	key := "acme/api/active-chain"
	var previous string
	var generations []storecontract.Candidate

	for i := range 5 {
		var volume storecontract.Volume
		var err error
		if i == 0 {
			volume, err = c.Create(t.Context(), key, 1<<30)
		} else {
			volume, err = c.Clone(t.Context(), key, "")
		}
		if err != nil {
			t.Fatalf("generation %d volume: %v", i+1, err)
		}

		commitTime := now.Add(time.Duration(i) * time.Second)
		lease, fence, err := c.acquireWriterAt(
			t.Context(), key, fmt.Sprintf("lease-%d", i+1), time.Minute, commitTime,
		)
		if err != nil {
			t.Fatalf("generation %d AcquireWriter: %v", i+1, err)
		}
		candidate, err := c.snapshotAt(t.Context(), volume, commitTime)
		if err != nil {
			t.Fatalf("generation %d Snapshot: %v", i+1, err)
		}
		if err := c.publishCASAt(
			t.Context(), key, previous, candidate, lease, fence, commitTime,
		); err != nil {
			t.Fatalf("generation %d PublishCAS: %v", i+1, err)
		}
		generations = append(generations, candidate)
		previous = candidate.Generation
	}

	current := generations[len(generations)-1]
	if parent := f.parents[current.Handle]; parent != "" {
		t.Fatalf("the compacted current generation still has parent %q", parent)
	}
	if got := f.metadata[current.Handle][cacheMetaPrefix+"lineage"]; got != "0" {
		t.Fatalf("compacted lineage depth = %q, want 0", got)
	}
	if flattens := f.countCalls("flatten"); flattens != 1 {
		t.Fatalf("flatten count = %d, want one bounded compaction", flattens)
	}
	// ON THE COMPACTION'S OWN BOUND: at the ordinary one a large image's flatten
	// would be killed, every time, the way a large volume's `rbd rm` was.
	if f.flattenBudget <= DefaultTimeout || f.flattenBudget > cacheCompactionLimit {
		t.Fatalf("the flatten had %s, want the compaction's bound of %s", f.flattenBudget, cacheCompactionLimit)
	}

	for _, candidate := range generations[:len(generations)-1] {
		f.metadata[candidate.Handle][cacheMetaPrefix+"used_at"] = old.Format(time.RFC3339Nano)
	}
	for metadataKey, value := range f.metadata[c.cacheIndex()] {
		if !strings.HasPrefix(metadataKey, cacheMetaPrefix+"generation.") {
			continue
		}

		var pointer cachePointer
		if err := json.Unmarshal([]byte(value), &pointer); err != nil {
			t.Fatalf("decode %s: %v", metadataKey, err)
		}
		if pointer.Generation == current.Generation {
			continue
		}
		pointer.UsedAt = old
		encoded, err := json.Marshal(pointer)
		if err != nil {
			t.Fatalf("encode %s: %v", metadataKey, err)
		}
		f.metadata[c.cacheIndex()][metadataKey] = string(encoded)
	}

	reclaim(t, c, f)
	if !f.images[current.Handle] {
		t.Fatal("eviction removed the active current generation")
	}
	for _, candidate := range generations[:len(generations)-1] {
		if f.images[candidate.Handle] {
			t.Fatalf("eviction kept expired ancestor %s behind an independent current generation",
				candidate.Handle)
		}
	}
	if len(f.trash) != 0 {
		t.Fatalf("eviction left retired writers behind the active cache: %v", f.trash)
	}

	requireCacheImageRules(t, f.calls, "flatten")
}

func TestCloningALegacyGenerationDoesNotCrossTheDepthLimit(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/legacy-depth"
	source := "billet-cache/cache-g-1-legacy"
	pointer := cachePointer{
		Generation: "g1", Handle: source, UsedAt: time.Now().UTC(), RetentionHours: 7 * 24,
	}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.images[source] = true
	f.snapshots[source+"@g1"] = true
	f.depths[source] = maxCacheCloneDepth
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey(key): string(encoded)}

	volume, err := c.Clone(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Clone legacy generation: %v", err)
	}
	if parent := f.parents[volume.Handle]; parent != "" {
		t.Fatalf("legacy writable clone still has parent %q", parent)
	}
	if got := f.depths[volume.Handle]; got != 0 {
		t.Fatalf("legacy writable clone depth = %d, want independent depth 0", got)
	}
	if got := f.metadata[volume.Handle][cacheMetaPrefix+"lineage"]; got != "0" {
		t.Fatalf("legacy writable lineage metadata = %q, want 0", got)
	}
	if flattens := f.countCalls("flatten"); flattens != 1 {
		t.Fatalf("legacy flatten count = %d, want 1", flattens)
	}
}

// A COMPACTION THAT CANNOT FLATTEN PUBLISHES NOTHING AND LEAVES NOTHING. The clone
// it stopped at still depends on the chain it was to replace, and handing it on
// would look compacted and be one level deeper.
func TestACompactionThatCannotFlattenLeavesNoCandidate(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/flatten-fails"
	source := "billet-cache/cache-g-1-legacy"
	pointer := cachePointer{
		Generation: "g1", Handle: source, UsedAt: time.Now().UTC(), RetentionHours: 7 * 24,
	}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.images[source] = true
	f.snapshots[source+"@g1"] = true
	f.depths[source] = maxCacheCloneDepth
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey(key): string(encoded)}
	f.failFlatten = errors.New("injected flatten failure")

	if _, err := c.Clone(t.Context(), key, ""); err == nil ||
		!strings.Contains(err.Error(), "injected flatten failure") {
		t.Fatalf("Clone = %v, want the flatten's failure", err)
	}
	for image := range f.images {
		if strings.Contains(image, "cache-v-") {
			t.Errorf("the failed compaction left %s behind", image)
		}
	}
}

// A FLATTEN CUT SHORT HAS ITS PARTIAL IMAGE REMOVED, THOUGH ITS CALLER HAS GONE. The
// caller's context is what usually ends one, and a partial image left behind keeps
// its parents in the trash for days. Driven through Snapshot, the path every key at
// the lineage limit takes.
func TestAFlattenCutShortHasItsPartialImageRemoved(t *testing.T) {
	t.Parallel()

	v := &verifiedSpecs{verdict: clean}
	f := newCacheFake()
	v.f = f
	c := verifyingClient(t, f, v)
	volume := candidateVolume(t, c, f, true)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.duringFlatten = cancel
	f.failFlatten = context.Canceled
	// Longer than the ordinary command's bound, which the caller's cleanup runs at,
	// so only the compaction's own removal can finish it.
	f.slowRemoval = DefaultTimeout + 15*time.Second

	// Anything named cache-g- from here on is this compaction's: the generation
	// published before it stays, and its parent is its own.
	published := map[string]bool{}
	for image := range f.images {
		published[image] = true
	}
	if _, err := c.Snapshot(ctx, volume); !errors.Is(err, context.Canceled) {
		t.Fatalf("Snapshot = %v, want the flatten's cancellation", err)
	}
	if flattens := f.countCalls("flatten"); flattens != 1 {
		t.Fatalf("flatten count = %d, so this did not cut one short", flattens)
	}
	// THE REMOVAL ITSELF MAY NOT BLOCKLIST THE HOST, whose one kernel client every
	// other job's disk shares, if it breaks the dead flatten's lock.
	requireCacheImageRules(t, f.calls, "flatten", "rm")
	for image := range f.images {
		if strings.Contains(image, "cache-g-") && !published[image] {
			t.Errorf("the flatten left the partial %s behind, holding %s", image, f.parents[image])
		}
	}
}

func TestCanceledCloneCleanupRemovesThePartialImage(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	handle := "billet-cache/cache-v-1790048184-0123456789abcdef01234567"
	leaseID := "cache-a-1-active"
	f.images[handle] = true
	f.mappings["/dev/rbd9"] = handle
	f.metadata[c.cacheIndex()] = map[string]string{activeKey(leaseID): `{"key":"legacy"}`}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	primary := errors.New("compaction canceled")

	err := c.cleanupCloneFailure(ctx, leaseID, handle, primary)
	if !errors.Is(err, primary) {
		t.Fatalf("cleanup error = %v, want the primary failure", err)
	}
	if f.images[handle] {
		t.Fatal("canceled clone cleanup left the partial image")
	}
	if _, ok := f.mappings["/dev/rbd9"]; ok {
		t.Fatal("canceled clone cleanup left the partial image mapped")
	}
	if _, ok := f.metadata[c.cacheIndex()][activeKey(leaseID)]; ok {
		t.Fatal("canceled clone cleanup left the active-clone record")
	}
}

func TestSnapshotRefreshesALongLivedWritableCloneBeforeUnmapping(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	now := time.Now().UTC()
	handle := fmt.Sprintf("billet-cache/cache-v-%d-0123456789abcdef01234567", old.Unix())
	f.images[handle] = true
	f.depths[handle] = 0
	f.mappings["/dev/rbd7"] = handle
	f.metadata[handle] = map[string]string{
		cacheMetaPrefix + "used_at": old.Format(time.RFC3339Nano),
	}
	volume := storecontract.Volume{
		Key: "acme/api/long-job", Handle: handle, Device: "/dev/rbd7",
	}

	if _, err := c.snapshotAt(t.Context(), volume, now); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	finished := time.Now().UTC()
	refreshed, err := time.Parse(time.RFC3339Nano, f.metadata[handle][cacheMetaPrefix+"used_at"])
	if err != nil {
		t.Fatalf("parse refreshed use time: %v", err)
	}
	if refreshed.Before(now) || refreshed.After(finished) {
		t.Fatalf("writable use time = %s, want a post-lock time between %s and %s",
			refreshed, now, finished)
	}

	refreshCall := -1
	unmapCall := -1
	for i, call := range f.calls {
		if slices.Contains(call, "image-meta") && slices.Contains(call, handle) &&
			strings.Contains(strings.Join(call, "\x00"), cacheMetaPrefix+"used_at") {
			refreshCall = i
		}
		if slices.Contains(call, "unmap") {
			unmapCall = i
		}
	}
	if refreshCall < 0 || unmapCall < 0 || refreshCall >= unmapCall {
		t.Fatalf("writable refresh call %d did not precede unmap call %d", refreshCall, unmapCall)
	}
}

func TestCleanupFailureDoesNotRemainClassifiedAsAColdMiss(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	key := "acme/api/missing-with-orphan"
	source := "billet-cache/cache-g-1-missing"
	pointer := cachePointer{
		Generation: "g1", Handle: source, UsedAt: time.Now().UTC(), RetentionHours: 7 * 24,
	}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey(key): string(encoded)}
	f.metadata[source] = map[string]string{cacheMetaPrefix + "lineage": "0"}
	f.images[source] = true
	f.snapshots[source+"@g1"] = true
	f.failRemove = true
	// THE GENERATION GOES AFTER THE LOCK SAW IT, so the clone, not the check under
	// the lock, finds it missing, and its cleanup runs.
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "clone") {
			f.calls = append(f.calls, slices.Clone(args))

			return nil, errors.New("rbd: error opening image cache-g-1-missing: (2) No such file or directory")
		}

		return f.run(ctx, bin, args)
	}

	_, err = c.Clone(t.Context(), key, "")
	if err == nil {
		t.Fatal("Clone succeeded after source and cleanup failures")
	}
	if errors.Is(err, storecontract.ErrMiss) {
		t.Fatalf("cleanup failure remained classified as a replaceable cache miss: %v", err)
	}
	if !strings.Contains(err.Error(), "injected remove failure") {
		t.Fatalf("cleanup failure was lost: %v", err)
	}
}

func TestEvictionExpiresAnInactiveCurrentPointer(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	now := time.Now().UTC()
	handle := fmt.Sprintf("billet-cache/cache-g-%d-0123456789abcdef01234567", now.Add(-8*24*time.Hour).Unix())
	f.images[handle] = true
	pointer := cachePointer{
		Generation: "g1", Handle: handle, UsedAt: now.Add(-8 * 24 * time.Hour),
		RetentionHours: 7 * 24,
	}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{
		pointerKey("acme/api/npm"):          string(encoded),
		generationKey("acme/api/npm", "g1"): string(encoded),
	}
	f.metadata[handle] = map[string]string{
		cacheMetaPrefix + "used_at": now.Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano),
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if f.images[handle] {
		t.Fatal("eviction kept an inactive current generation forever")
	}
	if _, present := f.metadata[c.cacheIndex()][pointerKey("acme/api/npm")]; present {
		t.Fatal("eviction left a pointer to the generation it removed")
	}
	if _, present := f.metadata[c.cacheIndex()][generationKey("acme/api/npm", "g1")]; present {
		t.Fatal("eviction left generation metadata for the image it removed")
	}
}

func TestCloningRefreshesTheCurrentPointersLastUse(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	handle := fmt.Sprintf("billet-cache/cache-g-%d-0123456789abcdef01234567", old.Unix())
	f.images[handle] = true
	f.snapshots[handle+"@g1"] = true
	pointer := cachePointer{Generation: "g1", Handle: handle, UsedAt: old, RetentionHours: 7 * 24}
	encoded, err := json.Marshal(pointer)
	if err != nil {
		t.Fatalf("marshal pointer: %v", err)
	}
	f.metadata[c.cacheIndex()] = map[string]string{pointerKey("acme/api/npm"): string(encoded)}
	f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": old.Format(time.RFC3339Nano)}

	volume, err := c.Clone(t.Context(), "acme/api/npm", "")
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	var refreshed cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey("acme/api/npm")]),
		&refreshed); err != nil {
		t.Fatalf("decode refreshed pointer: %v", err)
	}
	if !refreshed.UsedAt.After(old) {
		t.Errorf("pointer use stayed at %s", refreshed.UsedAt)
	}
}

// THE PURGE DELETES THE ROOT DISKS AND CACHE VOLUMES DISCARDS MOVED TO THE TRASH,
// AND NOTHING ELSE.
//
// A per-job root clone is billet-<lease>, a writable cache volume
// cache-v-<second>-<nonce>. A generation never belongs in the trash, and a name
// billet did not give, even one that looks like a cache volume, is somebody
// else's. A parent a copy-on-write child still reads answers ENOTEMPTY and
// waits; one image that fails for another reason is reported without stopping
// the rest. Each deletion runs under a bound of about thirty minutes rather than
// the fifteen-second command bound that left removals half-done.
func TestPurgeTrashDeletesDiscardedRootDisksAndCacheVolumesUnderItsOwnBound(t *testing.T) {
	t.Parallel()

	f := newCacheFake()

	var bounds []time.Duration

	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "trash") && slices.Contains(args, "rm") {
			// A root disk's lock left behind by an interrupted unmap is broken here,
			// and breaking it must not blocklist the host's kernel client.
			if i := slices.Index(args, "--rbd_blocklist_on_break_lock"); i < 0 || i+1 >= len(args) ||
				args[i+1] != "false" {
				t.Errorf("a trash removal could blocklist the host's kernel client: %v", args)
			}

			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("a trash removal ran with no deadline at all")
			} else {
				bounds = append(bounds, time.Until(deadline))
			}

			if slices.Contains(args, "billet-cache/id-0refused") || slices.Contains(args, "billet-cache/id-1refused") {
				return nil, errors.New("exit status 1: rbd: error: (5) Input/output error")
			}
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// The fake lists the trash sorted by id, so the refused image comes first and
	// the ones after it are what a pass that stopped at it would never reach.
	f.trash["id-0refused"] = "billet-0refused"
	f.trash["id-1refused"] = "billet-1refused"
	f.trash["id-b-root"] = "billet-624131f5"
	f.trash["id-c-parent"] = "billet-parent"
	f.trash["id-d-cache"] = "cache-v-1790048184-0123456789abcdef01234567"
	f.trash["id-e-other"] = "somebody-elses-image"
	f.trash["id-f-generation"] = "cache-g-1790048184-0123456789abcdef01234567"
	f.trash["id-g-lookalike"] = "cache-v-1790048184-by-hand"
	f.trash["id-h-padded"] = "cache-v-01790048184-0123456789abcdef01234567"
	f.parents["billet-cache/child"] = "billet-cache/billet-parent@g1"

	n, err := c.PurgeTrash(t.Context())
	for _, refused := range []string{"billet-0refused", "billet-1refused"} {
		if err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("%s was not reported, and every failure must be: %v", refused, err)
		}
	}

	if n != 2 {
		t.Errorf("purged %d, want the root disk and the cache volume that could be deleted", n)
	}

	if _, ok := f.trash["id-b-root"]; ok {
		t.Error("a root disk behind a refused one was never reached")
	}

	if _, ok := f.trash["id-d-cache"]; ok {
		t.Error("a discarded cache volume was left in the trash")
	}

	for id, why := range map[string]string{
		"id-c-parent":     "a parent a child still reads",
		"id-e-other":      "an image that is not billet's",
		"id-f-generation": "a cache generation, which the purge never deletes",
		"id-g-lookalike":  "a name shaped like a cache volume that billet did not give",
		"id-h-padded":     "a zero-padded second, which billet never prints",
		"id-0refused":     "the first refused image",
		"id-1refused":     "the second refused image",
	} {
		if _, ok := f.trash[id]; !ok {
			t.Errorf("%s was deleted from the trash", why)
		}
	}

	if len(bounds) == 0 {
		t.Fatal("no trash removal was run")
	}

	for _, b := range bounds {
		if b < 29*time.Minute || b > 31*time.Minute {
			t.Errorf("a trash removal ran under %s, want about thirty minutes", b)
		}
	}
}

// A PARENT A CHILD STILL READS IS NOT A FAILURE: it waits for a later purge, and
// a pass that met nothing else answers no error at all.
func TestPurgeTrashLeavesAReferencedParentWithoutAnError(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-parent"] = "billet-parent"
	f.parents["billet-cache/child"] = "billet-cache/billet-parent@g1"

	n, err := c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("a parent still read by a child was reported as a failure: %v", err)
	}

	if n != 0 {
		t.Errorf("purged %d, want 0", n)
	}

	if _, ok := f.trash["id-parent"]; !ok {
		t.Error("a parent a child still reads was deleted")
	}
}

// isRemoval reports whether an rbd call deletes an image's data: `rbd rm` or
// `rbd trash rm`, never the cache index lock's `lock rm` or a snapshot's.
func isRemoval(call []string) bool {
	return slices.Contains(call, "rm") && !slices.Contains(call, "lock") &&
		!slices.Contains(call, "snap")
}

// A DISCARDED CACHE VOLUME GOES TO THE TRASH AND IS NEVER DELETED IN LINE.
//
// `rbd rm` deletes every data object before it returns, and under the command's
// bound it was killed partway for most jobs, leaving about 1,260 half-removed
// volumes in the reference deployment's cache pool (#292). The discard moves the
// volume to the trash, which is metadata only; PurgeTrash deletes it.
func TestADiscardedCacheVolumeGoesToTheTrashAndIsNeverRemovedInLine(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	volume, err := c.Create(t.Context(), "acme/api/pr", 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	f.calls = nil

	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	if !f.ranWith("trash", "mv", volume.Handle) {
		t.Fatal("the discard did not move the volume to the trash")
	}

	for _, call := range f.calls {
		if isRemoval(call) {
			t.Errorf("a discard deleted the data on the command path: %v", call)
		}
	}

	if n, err := c.PurgeTrash(t.Context()); err != nil || n != 1 || len(f.trash) != 0 {
		t.Fatalf("PurgeTrash = %d, %v, trash %v; want the discarded volume deleted", n, err, f.trash)
	}
}

// ONLY A WRITABLE VOLUME BILLET NAMED GOES TO THE TRASH. A generation must go
// through `rbd rm`, which refuses a parent a clone still reads before it deletes
// anything; the trash would take it and refuse nothing. A name billet did not
// give, or a spec that addresses something else behind a volume-shaped prefix,
// is not billet's to move.
func TestTheTrashTakesOnlyAWritableVolumeBilletNamed(t *testing.T) {
	t.Parallel()

	for _, handle := range []string{
		"billet-cache/cache-g-1790048184-0123456789abcdef01234567",
		"billet-cache/cache-v-1790048184-by-hand",
		"billet-cache/cache-v-01790048184-0123456789abcdef01234567",
		"billet-cache/cache-v-ns/cache-g-1790048184-0123456789abcdef01234567",
		"billet-cache/cache-v-1790048184-0123456789abcdef01234567@g1",
		"other-pool/cache-v-1790048184-0123456789abcdef01234567",
	} {
		f := newCacheFake()
		c := cacheClient(t, f)
		f.images[handle] = true

		if err := c.discardCacheVolume(t.Context(), handle); err == nil {
			t.Errorf("%s was accepted for the trash", handle)
		}

		if err := c.Discard(t.Context(), storecontract.Volume{Handle: handle}); err == nil {
			t.Errorf("Discard accepted %s", handle)
		}

		if len(f.calls) != 0 || !f.images[handle] {
			t.Errorf("refusing %s still ran %v", handle, f.calls)
		}
	}
}

// A VOLUME GIVEN UP BY A FAILED CREATE OR SNAPSHOT GOES TO THE TRASH TOO, and the
// snapshot's unpublished candidate generation still goes through `rbd rm`.
// A MAP THAT TIMED OUT CAN STILL HAVE MAPPED. On 2026-10-03 `rbd device map`
// passed its bound, the kernel finished the mapping afterwards, and the failed
// create trashed a volume the host still mapped, which no purge could delete. The
// discard now unmaps whatever this host maps before the trash.
func TestAFailedCreateUnmapsAMappingTheTimedOutMapLeftBeforeTheTrash(t *testing.T) {
	t.Parallel()

	f := newCacheFake()

	// THE CALLER'S DEADLINE IS WHAT ENDED THE MAP, so it is cancelled there, and
	// the fake refuses every later command on it as rbd would: the discard has to
	// run on a context of its own.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	run := func(runCtx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "device") && slices.Contains(args, "map") {
			if _, err := f.run(runCtx, bin, args); err != nil {
				return nil, err
			}
			cancel()

			return nil, fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
		}

		return f.run(runCtx, bin, args)
	}
	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.Create(ctx, "acme/api/npm", 1<<30); err == nil {
		t.Fatal("Create succeeded although the map did not answer")
	}

	if len(f.mappings) != 0 {
		t.Fatalf("the mapping the timed-out map left is still there: %v", f.mappings)
	}
	if len(f.trash) != 1 || len(f.images) != 0 {
		t.Fatalf("the failed volume was not moved to the trash: images %v, trash %v", f.images, f.trash)
	}

	unmapped, trashed := -1, -1
	for i, call := range f.calls {
		switch {
		case slices.Contains(call, "unmap") && unmapped < 0:
			unmapped = i
		case slices.Contains(call, "trash") && slices.Contains(call, "mv") && trashed < 0:
			trashed = i
		}
	}
	if unmapped < 0 || trashed < 0 || unmapped > trashed {
		t.Fatalf("unmap at call %d, trash at call %d; want the unmap first: %v", unmapped, trashed, f.calls)
	}
}

// A DEVICE SOMETHING STILL HOLDS IS NOT TRASHED UNDER IT, on the failed create's
// path, which discarded without unmapping before. The unmap refuses, and the
// volume stays listed rather than going where nothing can delete it.
func TestAFailedCreateLeavesListedAVolumeItCannotUnmap(t *testing.T) {
	t.Parallel()

	busy := errors.New("exit status 16: rbd: sysfs write failed\nrbd: unmap failed: (16) Device or resource busy")

	f := newCacheFake()

	var unmaps []string

	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "device") && slices.Contains(args, "map"):
			if _, err := f.run(ctx, bin, args); err != nil {
				return nil, err
			}

			return nil, fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
		case slices.Contains(args, "device") && slices.Contains(args, "unmap"):
			unmaps = append(unmaps, args[len(args)-1])
			f.calls = append(f.calls, slices.Clone(args))

			return nil, busy
		}

		return f.run(ctx, bin, args)
	}
	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.Create(t.Context(), "acme/api/npm", 1<<30)
	if !errors.Is(err, busy) {
		t.Fatalf("Create = %v, want the refused unmap reported", err)
	}

	if len(unmaps) == 0 || unmaps[0] != "/dev/rbd0" {
		t.Fatalf("unmap attempts %v, want /dev/rbd0, the device the timed-out map left", unmaps)
	}

	for _, call := range f.calls {
		if slices.Contains(call, "trash") || (slices.Contains(call, "snap") && slices.Contains(call, "purge")) {
			t.Fatalf("a volume this host still maps was touched after the unmap refused: %v", call)
		}
	}

	if len(f.trash) != 0 || len(f.images) != 1 {
		t.Fatalf("a volume this host still maps went to the trash: images %v, trash %v", f.images, f.trash)
	}
}

// A MAPPING TABLE THAT CANNOT BE READ IS COULD-NOT-TELL, and the volume stays
// listed rather than being trashed on the assumption nothing maps it.
func TestAFailedCreateLeavesListedAVolumeWhoseMappingsCannotBeRead(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "device") && slices.Contains(args, "map"):
			return nil, errors.New("exit status 5: rbd: map failed: (5) Input/output error")
		case slices.Contains(args, "device") && slices.Contains(args, "list"):
			return []byte("null"), nil
		}

		return f.run(ctx, bin, args)
	}
	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.Create(t.Context(), "acme/api/npm", 1<<30); err == nil {
		t.Fatal("Create succeeded although the map failed")
	}

	if len(f.trash) != 0 || len(f.images) != 1 {
		t.Fatalf("a volume whose mappings could not be read went to the trash: images %v, trash %v",
			f.images, f.trash)
	}
}

func TestFailedCreateAndSnapshotCleanupTrashTheVolumeAndRemoveTheCandidate(t *testing.T) {
	t.Parallel()

	t.Run("create", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if slices.Contains(args, "device") && slices.Contains(args, "map") {
				return nil, errors.New("exit status 5: rbd: map failed: (5) Input/output error")
			}

			return f.run(ctx, bin, args)
		}
		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		if _, err := c.Create(t.Context(), "acme/api/npm", 1<<30); err == nil {
			t.Fatal("Create succeeded although the map failed")
		}

		if len(f.trash) != 1 || len(f.images) != 0 {
			t.Fatalf("the failed volume was not moved to the trash: images %v, trash %v", f.images, f.trash)
		}

		for _, call := range f.calls {
			if isRemoval(call) {
				t.Errorf("a failed create deleted its volume in line: %v", call)
			}
		}
	})

	t.Run("snapshot", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if slices.Contains(args, "snap") && slices.Contains(args, "create") &&
				slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, "/cache-g-") }) {
				return nil, errors.New("exit status 5: rbd: failed to create snapshot: (5) Input/output error")
			}

			return f.run(ctx, bin, args)
		}
		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run),
			withFilesystemVerifier(func(context.Context, string) (storecontract.Filesystem, error) {
				return storecontract.Filesystem{
					Type: "ext4", UUID: "dcab7af5-4ae7-4cc1-8ddb-1db18956c389", Clean: true,
				}, nil
			}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		volume, err := c.Create(t.Context(), "acme/api/npm", 1<<30)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		if _, err := c.Snapshot(t.Context(), volume); err == nil {
			t.Fatal("Snapshot succeeded although freezing the candidate failed")
		}

		if !f.ranWith("trash", "mv", volume.Handle) || f.ranWith("rm", volume.Handle) {
			t.Error("the snapshot's cleanup did not move its volume to the trash")
		}

		candidates := 0
		for _, call := range f.calls {
			for _, arg := range call {
				if !strings.HasPrefix(arg, "billet-cache/cache-g-") || strings.Contains(arg, "@") {
					continue
				}

				if slices.Contains(call, "trash") {
					t.Errorf("the candidate generation went to the trash: %v", call)
				}

				if slices.Contains(call, "rm") {
					candidates++
				}
			}
		}

		if candidates != 1 {
			t.Errorf("the candidate generation was removed with rbd rm %d times, want 1", candidates)
		}

		for snapshot := range f.snapshots {
			if strings.HasPrefix(snapshot, volume.Handle+"@") {
				t.Errorf("the volume went to the trash still carrying %s", snapshot)
			}
		}

		if n, err := c.PurgeTrash(t.Context()); err != nil || n != 1 || len(f.trash) != 0 {
			t.Errorf("PurgeTrash = %d, %v, trash %v; want the volume deleted", n, err, f.trash)
		}

		requireCacheImageRules(t, f.calls, "snap purge", "trash mv")
	})

	// A VOLUME WHOSE STAGING SNAPSHOT COULD NOT BE REMOVED STAYS LISTED, through
	// the snapshot's own cleanup and any later Discard. In the trash the snapshot
	// would make every `trash rm` answer ENOTEMPTY, which the purge waits on
	// forever; listed, the next discard that can purge the snapshot trashes it.
	t.Run("staging snapshot kept", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		refuseSnapshots := true
		run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if slices.Contains(args, "snap") && slices.ContainsFunc(args, func(arg string) bool {
				return strings.Contains(arg, "/cache-g-")
			}) && slices.Contains(args, "create") {
				return nil, errors.New("exit status 5: rbd: failed to create snapshot: (5) Input/output error")
			}

			if refuseSnapshots && slices.Contains(args, "snap") && slices.ContainsFunc(args,
				func(arg string) bool { return strings.Contains(arg, "/cache-v-") }) &&
				(slices.Contains(args, "rm") || slices.Contains(args, "purge")) {
				return nil, errors.New("exit status 5: rbd: failed to remove snapshot: (5) Input/output error")
			}

			return f.run(ctx, bin, args)
		}
		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run),
			withFilesystemVerifier(func(context.Context, string) (storecontract.Filesystem, error) {
				return storecontract.Filesystem{
					Type: "ext4", UUID: "dcab7af5-4ae7-4cc1-8ddb-1db18956c389", Clean: true,
				}, nil
			}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		volume, err := c.Create(t.Context(), "acme/api/npm", 1<<30)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		if _, err := c.Snapshot(t.Context(), volume); err == nil ||
			!strings.Contains(err.Error(), "failed to remove snapshot") {
			t.Fatalf("Snapshot = %v, want the staging snapshot's failure reported", err)
		}

		if !f.images[volume.Handle] || f.ranWith("trash", "mv", volume.Handle) {
			t.Fatal("a volume still carrying its staging snapshot went to the trash")
		}

		// The node's session cleanup discards the attachment the failed snapshot left.
		if err := c.Discard(t.Context(), volume); err == nil {
			t.Error("a Discard that could not purge the staging snapshot reported success")
		}

		if !f.images[volume.Handle] || f.ranWith("trash", "mv", volume.Handle) {
			t.Fatal("a later Discard moved a volume still carrying its staging snapshot to the trash")
		}

		refuseSnapshots = false

		if err := c.Discard(t.Context(), volume); err != nil {
			t.Fatalf("Discard once the snapshot could be purged: %v", err)
		}

		if n, err := c.PurgeTrash(t.Context()); err != nil || n != 1 || len(f.trash) != 0 {
			t.Errorf("PurgeTrash = %d, %v, trash %v; want the volume deleted", n, err, f.trash)
		}
	})
}

// THE PURGE FINISHES WHAT AN INTERRUPTED `rbd rm` LEFT, AND ONLY THAT.
//
// A removal cut short leaves the name listed while nothing can open it, and `rbd
// rm` again finishes it (measured 2026-09-29). An image nobody can open is one no
// job or generation can use, and rbd refused to start removing a parent with a
// child. It must be a name billet gave a cache image, named long enough ago and
// found unopenable by an earlier pass long enough ago on this node's own clock
// that it is not an image another node is creating, and it is deleted under the
// purge's own bound rather than the fifteen-second one that cut it short.
func TestThePurgeFinishesHalfRemovedCacheImages(t *testing.T) {
	t.Parallel()

	f := newCacheFake()

	var bounds []time.Duration

	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if isRemoval(args) && !slices.Contains(args, "trash") {
			if deadline, ok := ctx.Deadline(); ok {
				bounds = append(bounds, time.Until(deadline))
			} else {
				t.Error("a removal ran with no deadline at all")
			}
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	old := time.Now().Add(-2 * time.Hour).Unix()
	fresh := time.Now().Unix()
	halfVolume := fmt.Sprintf("billet-cache/cache-v-%d-0123456789abcdef01234567", old)
	halfGeneration := fmt.Sprintf("billet-cache/cache-g-%d-0123456789abcdef01234567", old)
	creating := fmt.Sprintf("billet-cache/cache-v-%d-fedcba9876543210fedcba98", fresh)
	lookalike := fmt.Sprintf("billet-cache/cache-v-%d-by-hand", old)
	root := "billet-cache/billet-624131f5"
	whole := fmt.Sprintf("billet-cache/cache-v-%d-fedcba9876543210fedcba98", old)
	// Unopenable on the first pass and whole by the second: an old name on a node
	// whose clock is behind, caught between its directory entry and its header.
	appearing := fmt.Sprintf("billet-cache/cache-g-%d-fedcba9876543210fedcba98", old)

	for _, image := range []string{halfVolume, halfGeneration, creating, lookalike, root, appearing} {
		f.halfRemoved[image] = true
	}
	f.images[whole] = true

	// THE FIRST SIGHTING ONLY RECORDS, and so does one too soon after it.
	clock := time.Now()
	c.clock = func() time.Time { return clock }

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 0 || len(bounds) != 0 {
		t.Fatalf("a first sighting removed something: PurgeTrash = %d, %v, %d removals", n, err, len(bounds))
	}

	clock = clock.Add(halfRemovedRecheck / 2)

	if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil || len(bounds) != 0 {
		t.Fatalf("a second sighting too soon removed something: %d, %v", n, err)
	}

	delete(f.halfRemoved, appearing)
	f.images[appearing] = true

	clock = clock.Add(2 * halfRemovedRecheck)

	n, err = c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}

	if !f.images[appearing] || f.ranWith("rm", appearing) {
		t.Error("an image that became whole between sightings was removed")
	}

	if n != 2 || f.halfRemoved[halfVolume] || f.halfRemoved[halfGeneration] {
		t.Errorf("finished %d, left %v; want both half-removed cache images finished", n, f.halfRemoved)
	}

	for image, why := range map[string]string{
		creating:  "an image named moments ago, which may be one being created",
		lookalike: "a name billet did not give",
		root:      "a name that is not a cache image's",
	} {
		if !f.halfRemoved[image] {
			t.Errorf("the purge removed %s", why)
		}
	}

	if !f.images[whole] || f.ranWith("rm", whole) {
		t.Error("the purge removed a whole image that can still be opened")
	}

	if len(bounds) != 2 {
		t.Fatalf("ran %d removals, want 2", len(bounds))
	}

	for _, b := range bounds {
		if b < 29*time.Minute || b > 31*time.Minute {
			t.Errorf("a half-removed image was finished under %s, want about thirty minutes", b)
		}
	}

	requireCacheImageRules(t, f.calls, "rm")
}

// COULD NOT TELL IS NOT HALF-REMOVED. An `rbd info` that fails for any reason but
// ENOENT keeps the image and reports it, and one image that cannot be finished
// does not stop the rest.
func TestAHalfRemovedCheckThatCannotTellKeepsTheImage(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	old := time.Now().Add(-2 * time.Hour).Unix()
	unreadable := fmt.Sprintf("billet-cache/cache-v-%d-000000000000000000000000", old)
	refused := fmt.Sprintf("billet-cache/cache-v-%d-111111111111111111111111", old)
	finishable := fmt.Sprintf("billet-cache/cache-v-%d-222222222222222222222222", old)

	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "info") && slices.Contains(args, unreadable) {
			return nil, errors.New("exit status 108: rbd: error: (108) Cannot send after transport endpoint shutdown")
		}

		if isRemoval(args) && slices.Contains(args, refused) {
			return nil, errors.New("exit status 5: rbd: error: (5) Input/output error")
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, image := range []string{unreadable, refused, finishable} {
		f.halfRemoved[image] = true
	}

	clock := time.Now()
	c.clock = func() time.Time { return clock }

	if _, err := c.PurgeTrash(t.Context()); err == nil || !strings.Contains(err.Error(), unreadable) {
		t.Errorf("%s was not reported on the first sighting: %v", unreadable, err)
	}

	clock = clock.Add(2 * halfRemovedRecheck)

	n, err := c.PurgeTrash(t.Context())
	for _, image := range []string{unreadable, refused} {
		if err == nil || !strings.Contains(err.Error(), image) {
			t.Errorf("%s was not reported: %v", image, err)
		}
	}

	if n != 1 || f.halfRemoved[finishable] {
		t.Errorf("finished %d; an image after the failures was never reached", n)
	}

	if !f.halfRemoved[unreadable] || f.ranWith("rm", unreadable) {
		t.Error("an image whose state could not be read was removed")
	}
}

// A BACKLOG OF HALF-REMOVED IMAGES DOES NOT HOLD THE TRASH BACK. Each finish takes
// tens of seconds, and on 2026-10-03 1,256 of them held one pass for hours while
// the trash, deleted at the start of each pass, grew until the pool was nearfull.
// A pass stops finishing at halfRemovedBudget, and the next deletes the trash
// first and resumes the finishing where the last one stopped.
func TestAHalfRemovedBacklogIsBudgetedSoTheTrashIsPurgedEveryPass(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	clock := time.Now()

	// EVERY FINISH TAKES FOUR MINUTES of the purge's clock, so the budget is
	// spent after three of them.
	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if isRemoval(args) && !slices.Contains(args, "trash") {
			clock = clock.Add(4 * time.Minute)
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.clock = func() time.Time { return clock }

	old := clock.Add(-2 * time.Hour).Unix()
	var half []string
	for i := range 5 {
		image := fmt.Sprintf("billet-cache/cache-v-%d-%024d", old, i)
		half = append(half, image)
		f.halfRemoved[image] = true
	}

	// The first pass only sights them.
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	clock = clock.Add(2 * halfRemovedRecheck)

	n, err := c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if n != 3 {
		t.Fatalf("the second pass finished %d half-removed image(s), want 3 within %s at four minutes each",
			n, halfRemovedBudget)
	}

	// A discard lands in the trash while the backlog remains.
	f.trash["id-root"] = "billet-624131f5"

	n, err = c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("third pass: %v", err)
	}
	if _, kept := f.trash["id-root"]; kept {
		t.Fatal("the trash was not purged while half-removed images were still waiting")
	}
	if n != 3 {
		t.Fatalf("the third pass deleted %d, want the trashed root disk and the last two half-removed images", n)
	}
	for _, image := range half {
		if f.halfRemoved[image] {
			t.Errorf("%s was never finished: the pass did not resume where the last stopped", image)
		}
	}
}

// IMAGES THAT FAIL SLOWLY AT THE FRONT DO NOT STARVE THE REST. Without the resume
// every pass would spend its budget on the same two failures and never reach the
// images after them.
func TestHalfRemovedFailuresAtTheFrontDoNotStarveTheRest(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	clock := time.Now()
	old := clock.Add(-2 * time.Hour).Unix()

	var half []string
	for i := range 4 {
		image := fmt.Sprintf("billet-cache/cache-v-%d-%024d", old, i)
		half = append(half, image)
		f.halfRemoved[image] = true
	}
	failing := half[:2]

	// A failing finish takes six minutes and a successful one one.
	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if isRemoval(args) && !slices.Contains(args, "trash") {
			for _, image := range failing {
				if slices.Contains(args, image) {
					clock = clock.Add(6 * time.Minute)

					return nil, errors.New("exit status 5: rbd: error: (5) Input/output error")
				}
			}
			clock = clock.Add(time.Minute)
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.clock = func() time.Time { return clock }

	// The first pass only dates the half-removed images.
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("the first pass: %v", err)
	}
	clock = clock.Add(2 * halfRemovedRecheck)

	// The two failures at the front spend the second pass's budget, and are
	// reported rather than swallowed.
	n, err := c.PurgeTrash(t.Context())
	if err == nil || !strings.Contains(err.Error(), failing[0]) {
		t.Fatalf("the second pass reported %v, want the failure finishing %s", err, failing[0])
	}
	if n != 0 {
		t.Fatalf("the second pass finished %d, want 0: the two failures spend its budget", n)
	}

	n, err = c.PurgeTrash(t.Context())
	if err == nil || !strings.Contains(err.Error(), failing[0]) {
		t.Fatalf("the third pass reported %v, want the failure finishing %s again", err, failing[0])
	}
	if n != 2 {
		t.Fatalf("the third pass finished %d, want the 2 images after the failures", n)
	}
	for _, image := range half[2:] {
		if f.halfRemoved[image] {
			t.Errorf("%s was starved behind the failures at the front", image)
		}
	}
}

// THE RECHECK OUTLASTS EVERY COMMAND THAT CREATES A CACHE IMAGE. An image is
// listed before its header exists for as long as the command creating it runs,
// and the slowest, a lineage's compaction, may run for cacheCompactionLimit.
func TestTheHalfRemovedRecheckOutlastsEveryCreation(t *testing.T) {
	t.Parallel()

	for name, bound := range map[string]time.Duration{
		"a lineage's compaction": cacheCompactionLimit,
		"an rbd command":         DefaultTimeout,
	} {
		if halfRemovedRecheck <= bound {
			t.Errorf("the recheck, %s, does not outlast %s, bounded at %s", halfRemovedRecheck, name, bound)
		}
	}
}

// THE RECHECK IS BETWEEN SIGHTINGS, NOT BETWEEN PASSES. A pass can spend half an
// hour on the removals before it reaches an image; timed from the pass's start,
// that image's first sighting would be backdated and a sweep seconds later would
// take it for confirmed.
func TestAHalfRemovedSightingIsTimedWhenItIsMade(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	old := time.Now().Add(-2 * time.Hour).Unix()
	slow := fmt.Sprintf("billet-cache/cache-v-%d-000000000000000000000000", old)
	late := fmt.Sprintf("billet-cache/cache-v-%d-111111111111111111111111", old)

	clock := time.Now()
	slowAnswer := true
	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// The first image's answer takes most of the recheck interval to arrive.
		if slowAnswer && slices.Contains(args, "info") && slices.Contains(args, slow) {
			clock = clock.Add(halfRemovedRecheck * 3 / 4)
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.clock = func() time.Time { return clock }

	f.halfRemoved[slow] = true
	f.halfRemoved[late] = true

	if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil {
		t.Fatalf("first pass = %d, %v", n, err)
	}

	slowAnswer = false
	clock = clock.Add(halfRemovedRecheck / 2)

	if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil || !f.halfRemoved[slow] || !f.halfRemoved[late] {
		t.Fatalf("a pass %s after the pass began, and %s after the sightings, removed %d: %v",
			halfRemovedRecheck*5/4, halfRemovedRecheck/2, n, err)
	}
}

// EVERY DESTRUCTIVE CACHE PATH ACTS ONLY ON THE EXACT NAMES BILLET GIVES. A name
// shaped like one, or a spec that addresses something else behind one, is not
// billet's: eviction leaves it untouched, and Snapshot and retirement refuse it
// before any storage call.
func TestEvictionSnapshotAndRetirementTouchOnlyNamesBilletGave(t *testing.T) {
	t.Parallel()

	t.Run("eviction", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		c := cacheClient(t, f)
		old := time.Now().Add(-8 * 24 * time.Hour).Unix()
		expired := fmt.Sprintf("billet-cache/cache-g-%d-0123456789abcdef01234567", old)
		lookalikes := []string{
			fmt.Sprintf("billet-cache/cache-v-%d-by-hand", old),
			fmt.Sprintf("billet-cache/cache-g-%d-by-hand", old),
		}
		f.images[expired] = true
		for _, image := range lookalikes {
			f.images[image] = true
		}

		if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
			t.Fatalf("Evict: %v", err)
		}

		if f.images[expired] {
			t.Fatal("eviction kept an expired generation billet named, so it proves nothing here")
		}

		for _, image := range lookalikes {
			if !f.images[image] || f.ranWith(image) {
				t.Errorf("eviction touched %s, a name billet did not give", image)
			}
		}
	})

	for _, handle := range []string{
		"billet-cache/cache-v-1790048184-by-hand",
		"billet-cache/cache-v-ns/cache-g-1790048184-0123456789abcdef01234567",
		"billet-cache/cache-g-1790048184-0123456789abcdef01234567",
	} {
		t.Run(handle, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			c := cacheClient(t, f)
			f.images[handle] = true

			volume := storecontract.Volume{Key: "acme/api/npm", Handle: handle, Device: "/dev/rbd0"}
			if _, err := c.Snapshot(t.Context(), volume); err == nil {
				t.Error("Snapshot accepted it")
			}

			if err := c.retireCacheImage(t.Context(), handle); err == nil {
				t.Error("retirement accepted it")
			}

			if len(f.calls) != 0 || !f.images[handle] {
				t.Errorf("refusing it still ran %v", f.calls)
			}
		})
	}
}
