package ceph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// importFake answers the commands an import issues, keyed on subcommand rather
// than on call order — the same rule the clone fake follows, for the same reason.
//
// THE DEVICE IT HANDS BACK IS A REAL FILE, which is what makes this test worth
// having: the write is exercised for real, so a test can assert the bytes that
// landed rather than merely that some command was issued.
type importFake struct {
	calls [][]string

	// children is what `rbd children` answers for a generation, by its spec, and
	// otherLocks the holders of locks on images other than the publish lock's.
	children    map[string]string
	childrenFor func(spec string) string
	// poolImages is what the image pool's listing answers, as json; none when empty.
	poolImages string
	// failOtherLockLs fails every listing of a lock other than the publish lock's, and
	// waiting answers each read of a publication's waiting token in turn, "" for none.
	failOtherLockLs bool
	waiting         []string
	otherLocks      map[string]string

	// deadlines is parallel to calls: deadlines[i] is the bound the context of
	// calls[i] carried, zero when it carried none. APPENDED IN THE ONE PLACE
	// calls IS, which is the only reason two slices are safe here.
	//
	// It exists because success cannot tell a FRESH bound from an INHERITED one.
	// context.WithTimeout on an already-bounded parent keeps the parent's
	// deadline, so cleanup derived from an exhausted context and cleanup derived
	// from a live one differ only in whether the runner happened to be quick --
	// which is a race in CI and a comparison here.
	deadlines []time.Time

	device   string // what `rbd device map` prints; a temp file here
	infoJSON string // what `rbd info` answers, or "" for an absent image
	failOn   string
	failErr  error
	// failMetaSetKey applies the image-meta set for this exact key and then
	// returns an error. A remote command can commit before its client observes a
	// timeout, so rollback cannot treat an error as proof the write did not land.
	failMetaSetKey   string
	cancelMetaSetKey string
	// failSnapCreate refuses `snap create` before it applies; failSnapCreateApplied
	// applies it and then returns an error, and failSnapListAfterCreate also fails
	// every snapshot listing after that. snapListENOENT answers every listing with
	// ENOENT, which rbd does when a snapshot is removed while it lists, and
	// enoentListAfterCreate turns it on once a create has applied.
	failSnapCreate          bool
	failSnapCreateApplied   bool
	failSnapListAfterCreate bool
	snapListFails           bool
	snapListENOENT          bool
	enoentListAfterCreate   bool
	failMetaRemove          bool
	failSnapRemove          bool
	failSnapRemoveApplied   bool
	snapRemoveTimesOut      bool
	appliedMetadata         map[string]bool

	// lockHeld is what `rbd lock ls` reports. Empty means the fake tracks the
	// lock itself: `lock add` succeeds and the listing then names this cookie,
	// which is what lets Release find and remove it.
	lockHeld         string
	lockTaken        string
	lockAddErr       error
	lockAddAmbiguous bool
	// lockRmErr is what `lock rm` answers, leaving the lock where it was.
	lockRmErr   error
	unmapErr    error
	poolMissing bool

	// onSnapRemove fires once, when a withdrawal issues its `snap rm`. It is how a
	// test marks that instant from INSIDE the call, which is the only place the
	// ordering of what comes after it can be observed.
	onSnapRemove func()

	// cancelOn fires the stored cancel when that subcommand is issued, which is how
	// a test reproduces the case that matters: a deadline expiring PARTWAY through
	// the import, after the lock has been taken. A context cancelled before the
	// import begins proves nothing -- the lock is never taken, so a leak and a
	// clean run look identical.
	cancelOn string
	cancel   context.CancelFunc

	// snapshots is what `rbd snap ls` reports. Empty means the image has none,
	// which is a real answer and not a broken one -- the existence check depends
	// on telling those apart.
	snapshots []string
	metadata  string
	contract  string

	// snapIDs, when set, is the id `rbd snap ls` gives each snapshot, which
	// otherwise is its place in the list; a snapshot made again under a name keeps
	// the name and not the id.
	snapIDs map[string]int

	// onMetaSet runs inside every `image-meta set`, with its key, so a test can
	// see what was true at the instant of the write (the publish lock held).
	onMetaSet func(key string)

	// heartbeat, if non-nil, is what `image-meta get` answers for a liveness key,
	// and it is called once per read so a test can make the counter move.
	heartbeat func() (string, bool)
}

func (f *importFake) run(ctx context.Context, _ string, args []string) ([]byte, error) {
	f.calls = append(f.calls, args)

	deadline, _ := ctx.Deadline()
	f.deadlines = append(f.deadlines, deadline)

	// THE CONTEXT IS HONOURED, because a real exec.CommandContext is. A fake that
	// ignores it makes every cancellation test vacuous: the first version of the
	// leaked-lock test passed a cancelled context, watched the whole import
	// succeed, and proved nothing about the code under test.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if f.cancelOn != "" && f.cancelOn == subcommandOf(args) && f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}

	sub := subcommandOf(args)
	if sub == "snap" && slices.Contains(args, "rm") {
		if f.failSnapRemove {
			return nil, errors.New("snapshot removal failed")
		}

		_, generation, _ := strings.Cut(args[len(args)-1], "@")
		f.snapshots = slices.DeleteFunc(f.snapshots, func(name string) bool {
			return name == generation
		})

		if f.onSnapRemove != nil {
			f.onSnapRemove()
			f.onSnapRemove = nil
		}
		if f.failSnapRemoveApplied {
			return nil, errors.New("snapshot removal response was lost")
		}
		if f.snapRemoveTimesOut {
			// WHAT execRunner RETURNS WHEN A COMMAND CONSUMES ITS WHOLE DEADLINE,
			// returned WITHOUT waiting that deadline out. Waiting was the earlier
			// shape and it is what made the test flaky: c.wait had to be small
			// enough that the test did not sit on it, and the confirmation and
			// metadata cleanup that follow are bounded by that same small value --
			// so one descheduling on a loaded runner expired a window the test
			// needed to survive. What the caller must get right is which BOUND the
			// cleanup runs on, and that is asserted directly.
			return nil, fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
		}
	}
	if sub == "image-meta" && len(args) >= 2 {
		key := args[len(args)-2]
		if slices.Contains(args, "set") {
			if f.onMetaSet != nil {
				f.onMetaSet(key)
			}

			if f.appliedMetadata == nil {
				f.appliedMetadata = make(map[string]bool)
			}
			f.appliedMetadata[key] = true

			if key == f.cancelMetaSetKey && f.cancel != nil {
				f.cancel()
				f.cancel = nil

				return nil, ctx.Err()
			}
			if key == f.failMetaSetKey {
				return nil, errors.New("metadata set failed after applying the write")
			}
		}
		if slices.Contains(args, "remove") {
			if f.failMetaRemove {
				return nil, errors.New("metadata removal failed")
			}
			delete(f.appliedMetadata, args[len(args)-1])
		}
	}

	if f.failOn != "" && f.failOn == sub {
		err := f.failErr
		if err == nil {
			err = errors.New("exit status 1")
		}

		return nil, err
	}

	switch sub {
	case "children":
		if f.childrenFor != nil {
			return []byte(f.childrenFor(args[len(args)-1])), nil
		}

		if out, ok := f.children[args[len(args)-1]]; ok {
			return []byte(out), nil
		}

		return []byte("[]"), nil
	case "lock":
		return f.lock(args)
	case "device unmap":
		if f.unmapErr != nil {
			return nil, f.unmapErr
		}

		return []byte(""), nil
	case "info":
		if f.infoJSON == "" {
			// What rbd says for an image that is not there, which the importer must
			// read as "first run" and not as a broken cluster.
			return nil, errors.New("rbd: error opening image nope: (2) No such file or directory")
		}

		return []byte(f.infoJSON), nil
	case "device map":
		return []byte(f.device + "\n"), nil
	case "device list":
		return []byte("[]"), nil
	case "ls":
		// The pool listing, which the importer uses to tell an absent IMAGE from an
		// absent POOL -- rbd answers ENOENT for both.
		if f.poolMissing {
			return nil, errors.New("rbd: error opening pool 'billet-images': (2) No such file or directory")
		}

		if f.poolImages != "" {
			return []byte(f.poolImages), nil
		}

		return []byte("[]"), nil
	case "image-meta":
		// A LIVENESS READ IS ANSWERED SEPARATELY from a write, because the break path
		// distinguishes "no counter" from "a counter that did not move" and a fake
		// that answered both with success would collapse the two.
		if len(args) > 2 && args[len(args)-2] != "" &&
			strings.Contains(args[len(args)-1], "billet.heartbeat.") {
			if f.heartbeat == nil {
				return nil, errors.New("rbd: (2) No such file or directory")
			}
			value, present := f.heartbeat()
			if !present {
				return nil, errors.New("rbd: (2) No such file or directory")
			}

			return []byte(value + "\n"), nil
		}

		if slices.Contains(args, "list") {
			return []byte(f.metadata), nil
		}
		if slices.Contains(args, "get") && args[len(args)-1] == "billet.waiting" {
			if len(f.waiting) == 0 || f.waiting[0] == "" {
				if len(f.waiting) > 0 {
					f.waiting = f.waiting[1:]
				}

				return nil, errors.New("rbd: failed to get metadata billet.waiting of image : (2) No such file or directory")
			}

			token := f.waiting[0]
			f.waiting = f.waiting[1:]

			return []byte(token + "\n"), nil
		}
		if slices.Contains(args, "get") && strings.Contains(args[len(args)-1], GuestContractKey+".") {
			if f.contract == "" {
				return nil, errors.New("rbd: (2) No such file or directory")
			}

			return []byte(f.contract + "\n"), nil
		}
		// AN ARCHITECTURE IS READ FROM THE TABLE a listing answers, so one fixture
		// says the same thing to `get` and to `list`.
		if slices.Contains(args, "get") && strings.Contains(args[len(args)-1], ArchKey+".") {
			for line := range strings.SplitSeq(f.metadata, "\n") {
				if key, value, ok := strings.Cut(strings.TrimSpace(line), " "); ok && key == args[len(args)-1] {
					return []byte(strings.TrimSpace(value) + "\n"), nil
				}
			}

			return nil, errors.New("rbd: (2) No such file or directory")
		}

		return []byte(""), nil
	case "snap":
		// `snap ls` is asked for json; `snap create` and `snap rm` are not.
		if slices.Contains(args, "ls") {
			if f.snapListFails {
				return nil, errors.New("rbd did not answer the snapshot listing")
			}
			if f.snapListENOENT {
				return nil, errors.New("rbd: failed to list snapshots: (2) No such file or directory")
			}
			entries := make([]string, 0, len(f.snapshots))
			for i, name := range f.snapshots {
				id := i + 1
				if assigned, ok := f.snapIDs[name]; ok {
					id = assigned
				}

				entries = append(entries, fmt.Sprintf(`{"id":%d,"name":%q}`, id, name))
			}

			return []byte("[" + strings.Join(entries, ",") + "]"), nil
		}
		if slices.Contains(args, "create") {
			_, generation, _ := strings.Cut(args[len(args)-1], "@")
			if f.failSnapCreate {
				return nil, errors.New("snapshot creation refused")
			}
			f.snapshots = append(f.snapshots, generation)
			if f.failSnapCreateApplied {
				// THE CREATE COMMITTED AND ITS ANSWER WAS LOST, so what follows can see
				// a snapshot the caller was told was not made.
				if f.failSnapListAfterCreate {
					f.snapListFails = true
				}
				if f.enoentListAfterCreate {
					f.snapListENOENT = true
				}

				return nil, errors.New("snapshot creation response was lost")
			}
		}

		return []byte(""), nil
	case "create", "resize":
		return []byte(""), nil
	default:
		return []byte(""), nil
	}
}

// lock models the three lock verbs against a single in-memory holder, so a test
// can assert that a lock taken is a lock released rather than merely that some
// lock command was issued.
func (f *importFake) lock(args []string) ([]byte, error) {
	verb, image, cookie := "", "", ""

	for i, a := range args {
		if a != "lock" {
			continue
		}

		if i+1 < len(args) {
			verb = args[i+1]
		}

		if i+2 < len(args) {
			image = args[i+2]
		}

		if i+3 < len(args) {
			cookie = args[i+3]
		}

		break
	}

	// ANY OTHER IMAGE'S LOCK, such as the generation lock a reap takes beside the
	// publish lock, is held apart: one holder each, released by its own cookie.
	if image != "" && !strings.HasSuffix(image, "/"+LockImageName) {
		if f.otherLocks == nil {
			f.otherLocks = map[string]string{}
		}

		switch verb {
		case "add":
			if f.otherLocks[image] != "" {
				return nil, cacheExitError{code: 16, message: "exit status 16"}
			}

			f.otherLocks[image] = cookie

			return []byte(""), nil
		case "ls":
			if f.failOtherLockLs {
				return nil, errors.New("rbd: (110) Connection timed out")
			}

			if f.otherLocks[image] == "" {
				return []byte("[]"), nil
			}

			return fmt.Appendf(nil, `[{"id":%q,"locker":"client.4242"}]`, f.otherLocks[image]), nil
		case "rm":
			if f.otherLocks[image] == cookie {
				delete(f.otherLocks, image)
			}

			return []byte(""), nil
		}
	}

	switch verb {
	case "add":
		if f.lockAddAmbiguous && f.lockTaken == "" && f.lockHeld == "" {
			f.lockTaken = cookie

			return nil, errors.New("the successful lock response was lost")
		}
		if f.lockAddErr != nil {
			return nil, f.lockAddErr
		}

		if f.lockTaken != "" || f.lockHeld != "" {
			return nil, cacheExitError{code: 16, message: "exit status 16"}
		}

		f.lockTaken = cookie

		return []byte(""), nil
	case "ls":
		held := f.lockTaken
		if f.lockHeld != "" {
			held = f.lockHeld
		}

		if held == "" {
			return []byte("[]"), nil
		}

		return []byte(fmt.Sprintf(`[{"id":%q,"locker":"client.4242"}]`, held)), nil
	case "rm":
		if f.lockRmErr != nil {
			return nil, f.lockRmErr
		}

		if cookie == f.lockTaken {
			f.lockTaken = ""
		}

		if cookie == f.lockHeld {
			f.lockHeld = ""
		}

		return []byte(""), nil
	default:
		return []byte(""), nil
	}
}

// ranWith reports whether any invocation carried every fragment as a WHOLE
// ARGUMENT, or as a prefix of one.
//
// NOT strings.Contains OVER THE JOINED LINE, which is the trap the clone fake
// documents and which this helper walked straight into: "rm" is a substring of
// "--format", so every assertion that billet did NOT run `lock rm` passed
// against the `--format json` on the listing call and reported that a live
// holder's lock had been broken. Two tests failed for a reason that was entirely
// the test's.
//
// Prefix matching is kept for the one case that needs it -- naming a lock cookie
// by its stable leading portion, since the trailing timestamp is not knowable.
func (f *importFake) ranWith(fragments ...string) bool {
	for _, call := range f.calls {
		if matchesCall(call, fragments) {
			return true
		}
	}

	return false
}

// deadlineOf reports the bound the first invocation matching every fragment was
// given, matched exactly the way ranWith matches.
//
// The second result is false when nothing matched OR when what matched carried no
// deadline, because both answers mean the same thing to a caller asking which
// bound an operation ran under: there is no bound here to compare.
func (f *importFake) deadlineOf(fragments ...string) (time.Time, bool) {
	for i, call := range f.calls {
		if !matchesCall(call, fragments) {
			continue
		}

		if f.deadlines[i].IsZero() {
			return time.Time{}, false
		}

		return f.deadlines[i], true
	}

	return time.Time{}, false
}

// lastDeadlineOf is deadlineOf for the last invocation matching fragments, for a
// command an import issues before the step under test as well as in it (the
// snapshot listing its architecture check reads under the lock).
func (f *importFake) lastDeadlineOf(fragments ...string) (time.Time, bool) {
	for i := len(f.calls) - 1; i >= 0; i-- {
		if !matchesCall(f.calls[i], fragments) {
			continue
		}

		if f.deadlines[i].IsZero() {
			return time.Time{}, false
		}

		return f.deadlines[i], true
	}

	return time.Time{}, false
}

// matchesCall is the predicate ranWith and deadlineOf share, so the two cannot
// disagree about which invocation a test is naming.
func matchesCall(call, fragments []string) bool {
	for _, fragment := range fragments {
		found := false

		for _, arg := range call {
			if arg == fragment || strings.HasPrefix(arg, fragment) {
				found = true

				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

// stageRaw writes a stand-in filesystem image and the file the "device" maps to.
func stageRaw(t *testing.T, content string) (raw, device string) {
	t.Helper()

	dir := t.TempDir()

	raw = filepath.Join(dir, "rootfs.img")
	if err := os.WriteFile(raw, []byte(content), 0o600); err != nil {
		t.Fatalf("stage: %v", err)
	}

	device = filepath.Join(dir, "rbd0")

	// PRE-CREATED, because the real destination is a block device that already
	// exists — which is exactly why the importer opens it without O_CREATE.
	if err := os.WriteFile(device, nil, 0o600); err != nil {
		t.Fatalf("stage device: %v", err)
	}

	return raw, device
}

func importClient(t *testing.T, f *importFake) *Client {
	t.Helper()

	// THE LIVENESS WINDOW IS SHORTENED, NOT SKIPPED. Ninety seconds is right in
	// production and unusable here, but a decision that is only ever exercised with
	// the window stubbed to zero is one nobody has tested -- so this still waits,
	// briefly, and the fake still has to answer the two observations.
	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
		withRunner(f.run), withObservation(10*time.Millisecond))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

var importAt = time.Date(2026, 8, 15, 4, 17, 9, 0, time.UTC)

func TestALostLockResponseRecognisesTheCallersOwnCookie(t *testing.T) {
	f := &importFake{lockAddAmbiguous: true}
	lock, err := importClient(t, f).TakePublishLock(t.Context(), importAt)
	if err != nil {
		t.Fatalf("TakePublishLock: %v", err)
	}
	if f.lockTaken == "" {
		t.Fatal("the ambiguous lock was not recorded by the fake")
	}
	if err := lock.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestImportGenerationWritesTheImageAndPublishesIt(t *testing.T) {
	raw, device := stageRaw(t, "a filesystem, in spirit")

	f := &importFake{device: device}

	gen, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err != nil {
		t.Fatalf("import: %v", err)
	}

	if gen != "g20260815041709" {
		t.Errorf("generation = %q", gen)
	}

	// THE BYTES ACTUALLY LANDED, not merely that a command was issued.
	got, err := os.ReadFile(device)
	if err != nil {
		t.Fatalf("read device: %v", err)
	}

	if string(got) != "a filesystem, in spirit" {
		t.Errorf("device holds %q", got)
	}

	if !f.ranWith("snap", "create", "ubuntu-2404-x64@"+gen) {
		t.Errorf("no snapshot was taken; billet ran %v", f.calls)
	}

	if !f.ranWith("image-meta", "set", RunnerVersionKey+"."+gen, "2.336.0") {
		t.Errorf("the runner version was not recorded per generation; billet ran %v", f.calls)
	}

	if !f.ranWith("image-meta", "set", GuestContractKey+"."+gen, "7") {
		t.Errorf("the guest contract was not recorded per generation; billet ran %v", f.calls)
	}
}

// AN ABSENT HEAD IS THE FIRST RUN, and must be created rather than reported.
func TestImportGenerationCreatesTheHeadWhenItIsAbsent(t *testing.T) {
	raw, device := stageRaw(t, strings.Repeat("x", 3*1024*1024))

	f := &importFake{device: device} // infoJSON empty: rbd answers ENOENT

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("import: %v", err)
	}

	// THE HEAD, NOT THE LOCK IMAGE. The publish lock is also created with
	// `create --size`, so an assertion that does not name the image matches the
	// lock and passes even when the head was never created -- which is how the
	// first version of this test agreed with a bug.
	if !f.ranWith("create", "ubuntu-2404-x64", "--size", "515M", "--object-size", "4M") {
		t.Errorf("the head was not created at the image's size plus slack, with the object "+
			"size pinned; billet ran %v", f.calls)
	}
}

// A CLUSTER THAT CANNOT BE REACHED IS NOT AN ABSENT IMAGE. Treating every info
// failure as "first run" would answer an unreachable cluster with `rbd create`,
// which fails for a second reason and reports that one instead — so the operator
// is told the image could not be created rather than that the cluster is down.
func TestImportGenerationSeparatesAnAbsentImageFromABrokenCluster(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{
		device:  device,
		failOn:  "info",
		failErr: errors.New("rbd: couldn't connect to the cluster"),
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an unreachable cluster was treated as an absent image")
	}

	if f.ranWith("create", "ubuntu-2404-x64") {
		t.Error("billet tried to create the head against a cluster it could not reach")
	}
}

// GROWN, NEVER SHRUNK. Writing a larger filesystem into a head sized for the last
// one fails partway with ENOSPC — a corrupt image behind a successful-looking
// import, because the write is the only step that would have complained.
func TestImportGenerationGrowsAHeadThatIsTooSmall(t *testing.T) {
	raw, device := stageRaw(t, strings.Repeat("x", 5*1024*1024))

	f := &importFake{device: device, infoJSON: `{"size": 2097152}`} // 2 MiB

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("import: %v", err)
	}

	if !f.ranWith("resize", "--size", "517M") {
		t.Errorf("a head smaller than the image was not grown; billet ran %v", f.calls)
	}
}

// EXISTING SNAPSHOTS KEEP THEIR OWN SIZE, so shrinking reclaims nothing a
// generation still holds and would truncate the next write.
func TestImportGenerationLeavesALargerHeadAlone(t *testing.T) {
	raw, device := stageRaw(t, "small")

	f := &importFake{device: device, infoJSON: fmt.Sprintf(`{"size": %d}`, 8*1024*1024)}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("import: %v", err)
	}

	if f.ranWith("resize") {
		t.Errorf("a head larger than the image was resized; billet ran %v", f.calls)
	}
}

// UNMAPPED BEFORE THE SNAPSHOT. A mapped device can still hold dirty pages, so
// snapshotting first captures the image as of a moment nobody chose — and the
// generation boots, or does not, on timing that never reproduces.
func TestImportGenerationUnmapsBeforeItSnapshots(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("import: %v", err)
	}

	unmapAt, snapAt := -1, -1

	for i, call := range f.calls {
		joined := strings.Join(call, " ")

		if unmapAt < 0 && strings.Contains(joined, "device unmap") {
			unmapAt = i
		}

		if snapAt < 0 && strings.Contains(joined, "snap create") {
			snapAt = i
		}
	}

	if unmapAt < 0 {
		t.Fatalf("the head was never unmapped; billet ran %v", f.calls)
	}

	if snapAt < 0 {
		t.Fatalf("no snapshot was taken; billet ran %v", f.calls)
	}

	if unmapAt > snapAt {
		t.Errorf("billet snapshotted at step %d and unmapped at step %d; the snapshot can "+
			"capture pages the kernel has not written back", snapAt, unmapAt)
	}
}

// A HEAD LEFT MAPPED IS NOT UNTIDINESS. The next import maps it a SECOND time
// rather than failing, which is how a host accumulates a dozen mappings of one
// image.
func TestImportGenerationUnmapsEvenWhenTheWriteFails(t *testing.T) {
	raw, device := stageRaw(t, "content")

	// A directory cannot be opened for writing, so the write fails after the map.
	f := &importFake{device: filepath.Dir(device)}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err == nil {
		t.Fatal("writing to a directory was reported as a successful import")
	}

	if !f.ranWith("device", "unmap") {
		t.Errorf("the head was left mapped after a failed write; billet ran %v", f.calls)
	}
}

func TestImportGenerationRefusesAnEmptyImage(t *testing.T) {
	raw, device := stageRaw(t, "")

	f := &importFake{device: device}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an empty file was published as a generation")
	}

	if f.ranWith("snap", "create") {
		t.Error("a snapshot was taken of nothing")
	}
}

// AN EMPTY VERSION READS BACK AS AN ABSENT KEY, so recording one produces a
// generation that silently opts out of every staleness check.
func TestSetRunnerVersionRefusesAnEmptyVersion(t *testing.T) {
	f := &importFake{}

	err := importClient(t, f).SetRunnerVersion(
		t.Context(), "ubuntu-2404-x64", "g20260815041709", "  ")
	if err == nil {
		t.Fatal("an empty runner version was recorded")
	}

	if f.ranWith("image-meta", "set") {
		t.Error("billet wrote the empty value anyway")
	}
}

// THE IMAGE NAME IS HALF OF A POSITIONAL pool/image ARGUMENT, so a name carrying
// a separator or a leading dash addresses something else entirely.
func TestImportGenerationRefusesAnUnaddressableImageName(t *testing.T) {
	raw, device := stageRaw(t, "content")

	for _, name := range []string{"", "other-pool/image", "image@gen", "-rf", " leading"} {
		f := &importFake{device: device}

		if _, err := importClient(t, f).ImportGeneration(
			t.Context(), name, raw, "x86_64", "2.336.0", "", "7", importAt); err == nil {
			t.Errorf("%q was accepted as an image name", name)
		}
	}
}

// TWO PUBLISHERS WRITING ONE HEAD interleave their writes, and the first to
// finish unmaps and snapshots a filesystem that is half the other one. A
// same-second generation-name collision does not protect against this: the
// corruption happens before either `snap create`.
func TestImportGenerationStandsDownWhileAnotherPublisherHoldsTheLock(t *testing.T) {
	raw, device := stageRaw(t, "content")

	// Held by somebody else, taken one minute ago.
	f := &importFake{
		device:   device,
		lockHeld: fmt.Sprintf("billet-build-otherhost-123-%d", importAt.Add(-time.Minute).Unix()),
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an import proceeded while another publisher held the lock")
	}

	if !strings.Contains(err.Error(), "otherhost") {
		t.Errorf("the refusal does not name the holder: %v", err)
	}

	if f.ranWith("device", "map") {
		t.Error("billet mapped the head despite standing down; two writers would have been " +
			"on one image")
	}
}

// A LEAKED LOCK IS OTHERWISE PERMANENT: rbd locks are not leases, so a killed
// publisher holds one forever and every later publish on every node refuses.
func TestImportGenerationBreaksALockNoRunCouldStillBeHolding(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{
		device: device,
		lockHeld: fmt.Sprintf("billet-build-deadhost-9-%d",
			importAt.Add(-StaleLockAfter-time.Hour).Unix()),
	}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("a lock older than any run could be was not broken: %v", err)
	}

	if !f.ranWith("lock", "rm", "billet-build-deadhost-9") {
		t.Errorf("the stale lock was not broken; billet ran %v", f.calls)
	}
	requireLockRemovalsBlocklistNobody(t, f.calls)
}

// BREAKING A LIVE HOLDER'S LOCK PUTS TWO WRITERS ON ONE IMAGE, so the bound is
// deliberately far past any real run. This pins the boundary.
func TestImportGenerationDoesNotBreakALockJustUnderTheBound(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{
		device: device,
		lockHeld: fmt.Sprintf("billet-build-livehost-9-%d",
			importAt.Add(-StaleLockAfter+time.Minute).Unix()),
	}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err == nil {
		t.Fatal("a lock just inside the bound was broken")
	}

	if f.ranWith("lock", "rm") {
		t.Error("billet broke a lock whose holder could still be alive")
	}
}

// A COOKIE OF UNKNOWN SHAPE IS NEVER BROKEN. Something else took the lock, and
// breaking it because its name was unfamiliar is how two writers meet.
func TestImportGenerationNeverBreaksALockItCannotDate(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device, lockHeld: "somebody-elses-tool"}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err == nil {
		t.Fatal("a lock of unknown age was broken")
	}

	if f.ranWith("lock", "rm") {
		t.Error("billet broke a lock it could not date")
	}
}

// THE LOCK IS RELEASED ON THE WAY OUT, including when the import failed -- a held
// lock outlives the process, so leaking one blocks every later publish for six
// hours.
func TestImportGenerationReleasesTheLockOnBothPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wantErr bool
	}{
		{"success", "content", false},
		{"failure", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, device := stageRaw(t, tc.content)

			f := &importFake{device: device}

			_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)

			if tc.wantErr && err == nil {
				t.Fatal("expected a failure")
			}

			if !tc.wantErr && err != nil {
				t.Fatalf("import: %v", err)
			}

			if f.lockTaken != "" {
				t.Errorf("the publish lock was still held as %q after the import; every later "+
					"publish on every node would refuse for %s", f.lockTaken, StaleLockAfter)
			}
		})
	}
}

// A DEFERRED FUNCTION RUNS AFTER THE RETURN VALUE IS COMPUTED. An earlier version
// set a local in the deferred cleanup and read it at the return site, so it was
// always nil and the branch that looked like error handling was dead code.
func TestImportGenerationReportsAnUnmapThatFailedAfterAGoodWrite(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device, unmapErr: errors.New("exit status 16")}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an import whose head could not be unmapped was reported as a success; the " +
			"next import would map the same head a second time")
	}

	if !strings.Contains(err.Error(), "still mapped") {
		t.Errorf("the failure does not say the head is still mapped: %v", err)
	}

	if f.ranWith("snap", "create") {
		t.Error("a snapshot was taken of a head that was never unmapped, so it can capture " +
			"pages the kernel has not written back")
	}
}

// A SNAPSHOT WITH NO RECORDED RUNNER VERSION IS WORSE THAN NO SNAPSHOT:
// NewestGeneration finds it, so `billet images due` reports nothing needs
// rebuilding, while every staleness check reads its version as absent.
func TestImportGenerationWithdrawsASnapshotItCannotDescribe(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device, failMetaSetKey: RunnerVersionKey + ".g20260815041709"}

	gen, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("a generation whose runner version could not be recorded was published")
	}

	if gen != "" {
		t.Errorf("a withdrawn generation was still returned as %q", gen)
	}

	if !f.ranWith("snap", "rm", "ubuntu-2404-x64@g20260815041709") {
		t.Errorf("the snapshot was not withdrawn; billet ran %v", f.calls)
	}
}

// STATTED EARLY, OPENED LATER. If the file is truncated in between, io.Copy
// reports a clean EOF and a partial filesystem would be snapshotted as a
// published generation.
func TestWriteImageRefusesASourceThatShrankUnderIt(t *testing.T) {
	raw, device := stageRaw(t, "twelve bytes")

	err := writeImage(raw, device, 999, productionImportPace())
	if err == nil {
		t.Fatal("a short copy was reported as a complete write")
	}

	if !strings.Contains(err.Error(), "changed underneath") {
		t.Errorf("the failure does not explain what happened: %v", err)
	}
}

// rbd ANSWERS ENOENT FOR AN ABSENT POOL AND AN ABSENT IMAGE ALIKE, so reaching
// the create path proves only that one of the two is missing. Creating into a
// pool that is not there fails for a second reason, and that second reason is
// what the operator would otherwise be shown.
func TestImportGenerationSaysWhenItIsThePoolThatIsMissing(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device, poolMissing: true}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an import into a pool that does not exist reported success")
	}

	if !strings.Contains(err.Error(), "neither does the pool") {
		t.Errorf("the failure blames the image rather than the pool: %v", err)
	}

	if f.ranWith("create", "ubuntu-2404-x64") {
		t.Error("billet tried to create an image in a pool that does not exist")
	}
}

// THE SIZE IS ROUNDED UP TO WHOLE MEGABYTES. Rounding down truncates the end of
// the filesystem, which on ext4 is data rather than slack.
func TestImportGenerationRoundsUpToWholeMegabytes(t *testing.T) {
	for _, tc := range []struct {
		bytes int
		want  string
	}{
		{1, "513M"},                // a single byte still needs one megabyte
		{bytesPerMB, "513M"},       // exactly one
		{bytesPerMB + 1, "514M"},   // one byte over rounds up
		{3*bytesPerMB - 1, "515M"}, // just under three
		{3 * bytesPerMB, "515M"},   // exactly three
	} {
		t.Run(tc.want, func(t *testing.T) {
			raw, device := stageRaw(t, strings.Repeat("x", tc.bytes))

			f := &importFake{device: device}

			if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
				t.Fatalf("import: %v", err)
			}

			if !f.ranWith("create", "ubuntu-2404-x64", "--size", tc.want) {
				t.Errorf("%d bytes was not sized as %s; billet ran %v", tc.bytes, tc.want, f.calls)
			}
		})
	}
}

// TWO IMPORTS IN ONE SECOND PRODUCE ONE NAME. The publish lock makes this
// unreachable in practice, but the failure has to be safe rather than merely
// unlikely: the existing generation is immutable and must not be replaced, and
// its recorded runner version must not be overwritten with the new one.
func TestImportGenerationRefusesToRepublishAnExistingGenerationName(t *testing.T) {
	raw, device := stageRaw(t, "content")

	// THE SAME SECOND'S NAME, ALREADY TAKEN, and its generation's own architecture.
	f := &importFake{device: device, infoJSON: `{"size": 8388608}`,
		snapshots: []string{"g20260815041709"}, metadata: archMeta(ArchKey + ".g20260815041709  x86_64")}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Fatalf("a colliding generation name was answered %v, want the name refused", err)
	}

	if f.ranWith("image-meta", "set") || f.ranWith("device", "map") || f.ranWith("snap", "rm") {
		t.Errorf("a colliding name reached the existing generation; billet ran %v", f.calls)
	}
}

// AND A CREATE THAT MADE NOTHING TAKES BACK WHAT WAS RECORDED FOR IT, the
// architecture written before the snapshot, so no key describes a generation that
// does not exist; nothing else was written.
func TestARefusedCreateRemovesTheArchitectureRecordedBeforeIt(t *testing.T) {
	const generation = "g20260815041709"

	raw, device := stageRaw(t, "content")
	f := &importFake{device: device, failSnapCreate: true}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt); err == nil {
		t.Fatal("a generation whose create was refused was reported published")
	}

	if f.appliedMetadata[ArchKey+"."+generation] {
		t.Error("the architecture recorded before a create that made nothing was left behind")
	}

	for _, key := range []string{KernelKey, RunnerVersionKey, GuestContractKey} {
		if f.ranWith("image-meta", "set", "ubuntu-2404-x64", key+"."+generation) {
			t.Errorf("%s was recorded for a snapshot that was never made", key)
		}
	}
}

// AND ONE WHOSE ANSWER WAS LOST AFTER IT MADE THE SNAPSHOT WITHDRAWS IT: nothing but
// the architecture describes it, and a generation without its runner version is
// one `images due` counts as current.
func TestACreateThatMadeTheSnapshotThoughItFailedIsWithdrawn(t *testing.T) {
	const generation = "g20260815041709"

	raw, device := stageRaw(t, "content")
	f := &importFake{device: device, failSnapCreateApplied: true}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "", "7", importAt); err == nil {
		t.Fatal("a generation whose create answered an error was reported published")
	}

	if !f.ranWith("snap", "rm", "ubuntu-2404-x64@"+generation) || slices.Contains(f.snapshots, generation) {
		t.Errorf("the snapshot the failed create made is still there; billet ran %v", f.calls)
	}

	if f.appliedMetadata[ArchKey+"."+generation] {
		t.Error("the withdrawn generation's architecture was left behind")
	}
}

// THE HEAD IS UNMAPPED EVEN WHEN THE WRITE FAILED AND THE UNMAP ALSO FAILS, and
// the reported error is the write's -- a head left mapped is a consequence of the
// failure, not its cause, so substituting it sends an operator after the wrong
// thing.
func TestImportGenerationReportsTheWriteFailureNotTheCleanupFailure(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{
		device:   filepath.Dir(device), // a directory: the write fails
		unmapErr: errors.New("exit status 16"),
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("writing to a directory was reported as a successful import")
	}

	// THE WRITE'S FAILURE COMES FIRST. Opening a directory fails at OpenFile rather
	// than at the copy, so the message is "cannot write to" -- asserting on the
	// copy's wording instead made this test fail against correct behaviour.
	if !strings.HasPrefix(err.Error(), "ceph: cannot write to") {
		t.Errorf("the cleanup's failure replaced the real one: %v", err)
	}

	if !strings.Contains(err.Error(), "left mapped") {
		t.Errorf("the failed cleanup is not mentioned at all: %v", err)
	}
}

// THE KEY IS `billet.runner_version.<generation>`, so a malformed generation
// writes a key nothing reads -- every reader arrives holding a name that came
// from `rbd snap ls` and therefore parses -- and nothing reaps it, because
// reaping walks generations and a key whose suffix is not one is invisible.
func TestSetRunnerVersionRefusesAGenerationBilletDidNotPublish(t *testing.T) {
	for _, generation := range []string{
		"",
		"   ",
		"latest",
		"20260815041709", // no prefix
		"gnotatimestamp",
		"g2026",
	} {
		f := &importFake{}

		err := importClient(t, f).SetRunnerVersion(
			t.Context(), "ubuntu-2404-x64", generation, "2.336.0")
		if err == nil {
			t.Errorf("%q was accepted as a generation", generation)
		}

		if f.ranWith("image-meta", "set") {
			t.Errorf("a key was written against %q", generation)
		}
	}

	// And the shape billet actually publishes is accepted.
	f := &importFake{}

	if err := importClient(t, f).SetRunnerVersion(
		t.Context(), "ubuntu-2404-x64", "g20260815041709", "2.336.0"); err != nil {
		t.Errorf("a real generation was refused: %v", err)
	}
}

// A CANCELLED CONTEXT MUST NOT LEAK THE PUBLISH LOCK.
//
// The raw write is deliberately unbounded and moves gigabytes, so a caller's
// deadline can expire during it. Releasing on that dead context fails immediately
// and leaves the lock held -- and nothing reclaims an rbd lock, so every publisher
// on every node then refuses for StaleLockAfter. That is the outage the bound
// exists to CAP, not a state to arrive at routinely.
//
// The fake records the context each call ran with, so this asserts the release
// actually ran rather than that some error came back -- an implementation that
// skipped the release entirely would also "not error".
func TestImportGenerationReleasesTheLockEvenWhenTheContextIsDone(t *testing.T) {
	raw, device := stageRaw(t, "content")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// CANCELLED AFTER THE LOCK IS TAKEN AND THE HEAD IS MAPPED, which is where a
	// real deadline expires: during the multi-gigabyte write that follows.
	f := &importFake{device: device, cancelOn: "device map", cancel: cancel}

	_, err := importClient(t, f).ImportGeneration(ctx, "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an import whose context expired partway through reported success")
	}

	if f.lockTaken == "" && !f.ranWith("lock", "add") {
		t.Fatal("the lock was never taken, so this test proves nothing about releasing it")
	}

	if f.lockTaken != "" {
		t.Errorf("the publish lock is still held as %q after an import on a cancelled "+
			"context; nothing reclaims an rbd lock, so every publisher on every node "+
			"would refuse for %s", f.lockTaken, StaleLockAfter)
	}
}

// THE WHOLE POINT OF THE HEARTBEAT: a holder that is still counting keeps its lock
// no matter how old the lock looks.
//
// Age alone cannot tell an abandoned lock from a publish that is genuinely taking
// a long time, or from an observer whose clock is ahead. The raw write is
// unbounded and imports up to a terabyte, so an old-but-live holder is not
// hypothetical -- and breaking its lock puts two writers on one image.
func TestImportGenerationWillNotBreakALockWhoseHolderIsStillAlive(t *testing.T) {
	raw, device := stageRaw(t, "content")

	var reads int

	f := &importFake{
		device: device,
		// Held far longer than the bound -- under the old rule this was breakable on
		// sight.
		lockHeld: fmt.Sprintf("billet-build-slowhost-9-%d",
			importAt.Add(-100*StaleLockAfter).Unix()),
		heartbeat: func() (string, bool) {
			reads++

			// The counter moves between the two observations, which is what a live
			// holder looks like.
			return fmt.Sprintf("%d", reads), true
		},
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt)
	if err == nil {
		t.Fatal("an import broke the lock of a holder that was still heartbeating; that " +
			"puts two writers on one head image")
	}

	if !strings.Contains(err.Error(), "moved") {
		t.Errorf("the refusal does not name the evidence of life: %v", err)
	}

	if reads < 2 {
		t.Errorf("the heartbeat was read %d times; the decision needs two observations "+
			"separated by a window, and one reading cannot show movement", reads)
	}

	if f.ranWith("lock", "rm") {
		t.Error("billet broke a live holder's lock")
	}

	if f.ranWith("device", "map") {
		t.Error("billet mapped the head despite standing down")
	}
}

// A HOLDER THAT LETS GO DURING THE OBSERVATION IS NOTICED THEN, not at its end: the
// lock is free for a waiter to take at once. One heartbeat read, before the window,
// and none after it.
func TestALockReleasedDuringTheObservationIsNoticedAtOnce(t *testing.T) {
	// IN A BUBBLE, so the window's own clock, not the scheduler, orders the first poll
	// before the window's end; the real ninety seconds, which the bubble passes at once.
	synctest.Test(t, func(t *testing.T) {
		var reads int

		f := &importFake{
			lockHeld: fmt.Sprintf("billet-build-slowhost-9-%d", importAt.Add(-100*StaleLockAfter).Unix()),
		}
		f.heartbeat = func() (string, bool) {
			reads++

			// THE HOLDER LETS GO RIGHT AFTER IT IS FIRST OBSERVED.
			f.lockHeld = ""

			return "42", true
		}

		c := importClient(t, f)
		c.observation = HeartbeatObservation

		_, err := c.TakePublishLock(t.Context(), importAt)
		if err == nil || !strings.Contains(err.Error(), "released while its holder was observed") {
			t.Fatalf("a lock whose holder let go during the observation = %v, want it noticed then", err)
		}

		if reads != 1 {
			t.Errorf("the heartbeat was read %d times, want once: the release is noticed inside the window", reads)
		}

		if f.ranWith("lock", "rm", "billet-build-slowhost-9") {
			t.Error("billet broke a lock its holder had let go")
		}
	})
}

// AND A HOLDER THAT HAS STOPPED COUNTING, past the bound, is still reclaimable --
// otherwise a leaked lock is permanent and every publisher refuses forever.
func TestImportGenerationStillBreaksASilentLockPastTheBound(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{
		device: device,
		lockHeld: fmt.Sprintf("billet-build-deadhost-9-%d",
			importAt.Add(-StaleLockAfter-time.Hour).Unix()),
		heartbeat: func() (string, bool) { return "42", true }, // frozen: not counting
	}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("a silent lock past the bound was not reclaimed: %v", err)
	}

	if !f.ranWith("lock", "rm", "billet-build-deadhost-9") {
		t.Errorf("the silent lock was not broken; billet ran %v", f.calls)
	}
}

// VERIFICATION AND REAPING EXCLUDE EACH OTHER, and the exclusion has to be mutual
// or neither is safe.
//
// Verification proves a generation exists and then records against it; reaping
// removes generations. Without a shared lock a reap landing between those two
// steps leaves a generation VERIFIED BUT UNPAIRED -- every node takes it up
// through `@verified` and each boots it against its own kernel, which is the state
// the write order exists to prevent.
func TestRecordVerificationTakesThePublishLock(t *testing.T) {
	f := &importFake{}

	err := importClient(t, f).RecordVerification(t.Context(), "ubuntu-2404-x64",
		"g20260815033431", "vmlinux-6.1.155-ea1d42638d13", "7", false, false, importAt)

	// The fake has no snapshots, so this fails on the existence check -- which is
	// itself the point of the next assertion.
	if err == nil {
		t.Fatal("recorded a verification for a generation with no snapshot")
	}

	if !f.ranWith("lock", "add") {
		t.Errorf("recording did not take the publish lock, so a reap could remove the "+
			"generation between the existence check and the writes; billet ran %v", f.calls)
	}
}

func TestManualPromotionTakesThePublishLockAndProvesTheGenerationExists(t *testing.T) {
	f := &importFake{snapshots: []string{"g20260815033431"}, contract: "7"}

	if err := importClient(t, f).MarkVerified(t.Context(),
		"ubuntu-2404-x64@g20260815033431", "7", importAt); err != nil {
		t.Fatalf("manual promotion: %v", err)
	}

	lockAt, listAt, writeAt := -1, -1, -1
	for i, call := range f.calls {
		joined := strings.Join(call, " ")
		if lockAt < 0 && strings.Contains(joined, "lock add") {
			lockAt = i
		}
		if listAt < 0 && strings.Contains(joined, "snap ls") {
			listAt = i
		}
		if writeAt < 0 && strings.Contains(joined, VerifiedKey+".g20260815033431") {
			writeAt = i
		}
	}

	if lockAt < 0 || listAt < 0 || writeAt < 0 {
		t.Fatalf("promotion did not lock, prove existence, and write; billet ran %v", f.calls)
	}
	if lockAt > listAt || listAt > writeAt {
		t.Fatalf("promotion order lock=%d existence=%d write=%d; billet ran %v",
			lockAt, listAt, writeAt, f.calls)
	}
}

func TestManualPromotionRefusesAGenerationThatIsGone(t *testing.T) {
	f := &importFake{}

	err := importClient(t, f).MarkVerified(t.Context(),
		"ubuntu-2404-x64@g20260815033431", "7", importAt)
	if err == nil {
		t.Fatal("manual promotion recorded a generation that does not exist")
	}
	if f.ranWith("image-meta", "set") {
		t.Errorf("manual promotion wrote metadata for a missing generation; billet ran %v", f.calls)
	}
}

func TestManualPromotionRechecksTheGuestContractUnderThePublishLock(t *testing.T) {
	f := &importFake{snapshots: []string{"g20260815033431"}, contract: "6"}

	err := importClient(t, f).MarkVerified(t.Context(),
		"ubuntu-2404-x64@g20260815033431", "7", importAt)
	if err == nil {
		t.Fatal("manual promotion accepted a generation for another guest contract")
	}
	if f.ranWith("image-meta", "set") {
		t.Errorf("manual promotion wrote verification after the contract changed; billet ran %v", f.calls)
	}

	lockAt, contractAt := -1, -1
	for i, call := range f.calls {
		joined := strings.Join(call, " ")
		if lockAt < 0 && strings.Contains(joined, "lock add") {
			lockAt = i
		}
		if contractAt < 0 && strings.Contains(joined, GuestContractKey+".g20260815033431") {
			contractAt = i
		}
	}
	if lockAt < 0 || contractAt < 0 || lockAt > contractAt {
		t.Fatalf("contract was not rechecked under the publish lock; billet ran %v", f.calls)
	}
}

func TestManualUnpromotionTakesThePublishLock(t *testing.T) {
	f := &importFake{}

	if err := importClient(t, f).UnmarkVerified(t.Context(),
		"ubuntu-2404-x64@g20260815033431"); err != nil {
		t.Fatalf("manual unpromotion: %v", err)
	}

	lockAt, removeAt := -1, -1
	for i, call := range f.calls {
		joined := strings.Join(call, " ")
		if lockAt < 0 && strings.Contains(joined, "lock add") {
			lockAt = i
		}
		if removeAt < 0 && strings.Contains(joined, VerifiedKey+".g20260815033431") {
			removeAt = i
		}
	}

	if lockAt < 0 || removeAt < 0 || lockAt > removeAt {
		t.Fatalf("unpromotion did not remove under the publish lock; billet ran %v", f.calls)
	}
}

// AND IT PROVES THE GENERATION IS STILL THERE. Both writes validate only the NAME,
// so without this a reap that completed first left both keys recreated for a
// snapshot that no longer exists -- and `@verified` then names it.
func TestRecordVerificationRefusesAGenerationThatIsGone(t *testing.T) {
	f := &importFake{}

	err := importClient(t, f).RecordVerification(t.Context(), "ubuntu-2404-x64",
		"g20260815033431", "", "7", true, false, importAt)
	if err == nil {
		t.Fatal("recorded a verification against a generation with no snapshot")
	}

	if !strings.Contains(err.Error(), "no longer exists") {
		t.Errorf("the refusal does not say the generation is gone: %v", err)
	}

	if f.ranWith("image-meta", "set") {
		t.Error("metadata was written for a generation that does not exist")
	}
}

func TestRecordVerificationRecordsTheContractBeforePublishingTheVerification(t *testing.T) {
	f := &importFake{snapshots: []string{"g20260815033431"}}

	if err := importClient(t, f).RecordVerification(t.Context(), "ubuntu-2404-x64",
		"g20260815033431", "", "7", true, false, importAt); err != nil {
		t.Fatalf("record verification: %v", err)
	}

	contractAt, verifiedAt := -1, -1
	for i, call := range f.calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, GuestContractKey+".g20260815033431") {
			contractAt = i
		}
		if strings.Contains(joined, VerifiedKey+".g20260815033431") {
			verifiedAt = i
		}
	}

	if contractAt < 0 || verifiedAt < 0 {
		t.Fatalf("contract or verification metadata was not recorded; billet ran %v", f.calls)
	}
	if contractAt > verifiedAt {
		t.Errorf("the verification became visible before its compatibility contract: contract step %d, verification step %d",
			contractAt, verifiedAt)
	}
}

// REAPING TAKES THE SAME LOCK. One-sided exclusion is not exclusion.
func TestReapTakesThePublishLock(t *testing.T) {
	f := &importFake{}

	plan := []Reapable{{Generation: Generation{Name: "g20260814072427"}}}

	if _, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{}); err != nil {
		t.Fatalf("reap: %v", err)
	}

	if !f.ranWith("lock", "add") {
		t.Errorf("reaping did not take the publish lock, so it could remove a generation a "+
			"verification was in the middle of recording; billet ran %v", f.calls)
	}

	if f.lockTaken != "" {
		t.Errorf("the reap left the publish lock held as %q", f.lockTaken)
	}
}

// EVERYTHING THAT DESCRIBES A GENERATION IS WRITTEN UNDER THE LOCK THAT EXCLUDES
// REAPING.
//
// The kernel pairing used to be written by the caller after the import returned,
// which put it outside the lock: a reap could remove the generation between the
// publish and the pairing, leaving either a key describing nothing or a generation
// published with no pairing -- and an unpaired generation is taken up by every
// node and booted against whatever each is configured with.
func TestImportGenerationRecordsTheKernelBeforeReleasingTheLock(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device}

	gen, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if err != nil {
		t.Fatalf("import: %v", err)
	}

	kernelAt, releaseAt := -1, -1

	for i, call := range f.calls {
		joined := strings.Join(call, " ")

		if kernelAt < 0 && strings.Contains(joined, KernelKey+"."+gen) {
			kernelAt = i
		}

		if releaseAt < 0 && strings.Contains(joined, "lock rm") {
			releaseAt = i
		}
	}

	if kernelAt < 0 {
		t.Fatalf("the kernel pairing was never recorded; billet ran %v", f.calls)
	}

	if releaseAt < 0 {
		t.Fatalf("the publish lock was never released; billet ran %v", f.calls)
	}

	if kernelAt > releaseAt {
		t.Errorf("the kernel was recorded at step %d and the lock released at step %d, so a "+
			"reap could run between the publish and the pairing", kernelAt, releaseAt)
	}
}

// AN IMPORT WHOSE PAIRING CANNOT BE RECORDED WITHDRAWS THE SNAPSHOT, for the same
// reason it does when the runner version cannot be: a generation nothing can
// describe is worse than no generation, because `images due` counts it as recent
// while every check that reads its metadata declines to judge it.
func TestImportGenerationWithdrawsASnapshotWhoseKernelCannotBeRecorded(t *testing.T) {
	raw, device := stageRaw(t, "content")

	f := &importFake{device: device, failMetaSetKey: KernelKey + ".g20260815041709"}

	if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt); err == nil {
		t.Fatal("a generation whose kernel could not be recorded was published")
	}

	if !f.ranWith("snap", "rm") {
		t.Errorf("the snapshot was not withdrawn; billet ran %v", f.calls)
	}
}

// A WITHDRAWN GENERATION WILL NEVER BE REAPED, because the snapshot name is gone.
// Any generation-keyed metadata left behind is therefore permanent. Rollback
// removes every field attempted through the failing operation because the remote
// write may have committed before the client observed its error.
func TestImportGenerationRemovesMetadataForAWithdrawnSnapshot(t *testing.T) {
	const generation = "g20260815041709"

	for _, tc := range []struct {
		name       string
		failKey    string
		wantRemove []string
		wantKeep   []string
	}{
		{
			name:       "runner version fails after kernel",
			failKey:    RunnerVersionKey + "." + generation,
			wantRemove: []string{ArchKey, KernelKey, RunnerVersionKey},
			wantKeep:   []string{GuestContractKey},
		},
		{
			name:       "guest contract fails after kernel and runner version",
			failKey:    GuestContractKey + "." + generation,
			wantRemove: []string{ArchKey, KernelKey, RunnerVersionKey, GuestContractKey},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, device := stageRaw(t, "content")
			f := &importFake{device: device, failMetaSetKey: tc.failKey}

			if _, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64",
				raw, "x86_64", "2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt); err == nil {
				t.Fatal("an import whose generation metadata failed was reported as published")
			}
			if !f.ranWith("snap", "rm", "ubuntu-2404-x64@"+generation) {
				t.Fatalf("the incomplete snapshot was not withdrawn; billet ran %v", f.calls)
			}

			for _, key := range tc.wantRemove {
				if !f.ranWith("image-meta", "remove", key+"."+generation) {
					t.Errorf("the withdrawn generation retained %s; billet ran %v", key, f.calls)
				}
				if f.appliedMetadata[key+"."+generation] {
					t.Errorf("the withdrawn generation still has applied %s metadata", key)
				}
			}
			for _, key := range tc.wantKeep {
				if f.ranWith("image-meta", "remove", key+"."+generation) {
					t.Errorf("rollback removed %s even though its write never succeeded", key)
				}
			}
		})
	}
}

func TestImportGenerationKeepsMetadataWhenSnapshotWithdrawalFails(t *testing.T) {
	const generation = "g20260815041709"

	raw, device := stageRaw(t, "content")
	f := &importFake{
		device:         device,
		failMetaSetKey: GuestContractKey + "." + generation,
		failSnapRemove: true,
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if err == nil {
		t.Fatal("an import whose incomplete snapshot could not be withdrawn reported success")
	}
	if !strings.Contains(err.Error(), "could not be withdrawn") {
		t.Errorf("the failure does not say the snapshot still exists: %v", err)
	}
	for _, key := range []string{KernelKey, RunnerVersionKey, GuestContractKey} {
		if f.ranWith("image-meta", "remove", key+"."+generation) {
			t.Errorf("rollback removed %s from a generation that still exists", key)
		}
	}
}

func TestImportGenerationCleansMetadataWhenSnapshotRemovalResponseIsLost(t *testing.T) {
	const generation = "g20260815041709"

	raw, device := stageRaw(t, "content")
	f := &importFake{
		device:                device,
		failMetaSetKey:        GuestContractKey + "." + generation,
		failSnapRemoveApplied: true,
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if err == nil {
		t.Fatal("an import whose guest contract failed reported success")
	}
	if !strings.Contains(err.Error(), "snapshot has been withdrawn") {
		t.Fatalf("an ambiguously successful removal was reported as still present: %v", err)
	}
	for _, key := range []string{KernelKey, RunnerVersionKey, GuestContractKey} {
		if f.appliedMetadata[key+"."+generation] {
			t.Errorf("withdrawal retained applied %s metadata after confirming snapshot absence", key)
		}
	}
}

// widenedWait is what the fake sets the client's command budget to at the instant
// a withdrawal issues its `snap rm`.
//
// NOTHING EVER WAITS ON IT. It exists only to be compared: a context the
// withdrawal constructs AFTER the removal returns carries a deadline about an hour
// further out than one constructed before it, so the two are told apart by
// arithmetic rather than by whether a loaded runner got there in time.
//
// A PLAIN "LATER DEADLINE" TEST IS NOT ENOUGH, which is why this is here rather
// than a bare After. Three contexts all created up front from a live base ALSO
// have strictly increasing deadlines -- microseconds apart -- so that assertion
// passes while every one of them would be nearly exhausted by the time a real
// `snap rm` had burned its own. An hour of separation cannot be produced that way,
// and it also puts the comparison far beyond any question of clock granularity.
const widenedWait = time.Hour

// A withdrawal runs after the caller's context has been cancelled and after its
// own `snap rm` has reported a timeout, and the confirmation and EVERY metadata
// removal must run on a bound taken from cleanupBase once the removal returned.
//
// Inheriting either dead context is not a slower cleanup but no cleanup: the
// command fails before rbd is started, leaving a snapshot whose absence was never
// confirmed or permanent metadata keyed to a generation that no longer exists.
//
// THE PROOF IS ARITHMETIC ON DEADLINES RATHER THAN A WALL-CLOCK WAIT, and that is
// the whole reason this test was rewritten: it was a CI flake. The fake used to
// WAIT the removal's deadline out, which forced c.wait small enough that the test
// did not sit on it -- and the confirmation and the metadata cleanup are bounded
// by that same c.wait, so one descheduling under -race -covermode=atomic expired
// a window they needed. One knob cannot be calibrated between a deadline that
// must expire and deadlines that must not.
//
// So the fixture SIMULATES the removal timeout rather than living through one: rbd
// reports the deadline it consumed, and what is asserted is the LINEAGE of the
// bounds that follow, which is the property the production code has to get right
// either way.
func TestImportGenerationConfirmsRemovalAfterCallerAndRemovalDeadlinesExpire(t *testing.T) {
	const generation = "g20260815041709"

	ctx, cancel := context.WithCancel(t.Context())
	raw, device := stageRaw(t, "content")
	f := &importFake{
		device:             device,
		cancelMetaSetKey:   RunnerVersionKey + "." + generation,
		cancel:             cancel,
		snapRemoveTimesOut: true,
	}
	c := importClient(t, f)

	widened := false
	f.onSnapRemove = func() {
		c.wait = widenedWait
		widened = true
	}

	_, err := c.ImportGeneration(ctx, "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("metadata cancellation returned %v, want context cancellation", err)
	}
	if !strings.Contains(err.Error(), "snapshot has been withdrawn") {
		t.Fatalf("absence was not confirmed after both earlier contexts expired: %v", err)
	}
	if !f.ranWith("snap", "ls", "ubuntu-2404-x64") {
		t.Fatalf("rollback did not recheck the ambiguously removed snapshot; billet ran %v", f.calls)
	}
	for _, key := range []string{KernelKey, RunnerVersionKey} {
		if f.appliedMetadata[key+"."+generation] {
			t.Errorf("deadline recovery retained applied %s metadata", key)
		}
	}

	// THE FIXTURE PROVES ITSELF FIRST. Everything below reads a difference the
	// widening is what creates, so a widening that never happened would report
	// every phase as badly ordered and name the wrong culprit.
	if !widened {
		t.Fatal("the fake never widened the command budget, so a bound taken before the " +
			"removal and one taken after it are indistinguishable and nothing below proves anything")
	}

	removeAt, ok := f.deadlineOf("snap", "rm")
	if !ok {
		t.Fatalf("the withdrawal ran no bounded `snap rm`, so there is no removal deadline for "+
			"the rest of it to be compared against; billet ran %v", f.calls)
	}

	// EVERY ATTEMPTED FIELD, NAMED. Asking for the first `image-meta remove` would
	// let a rollback take a fresh bound for the kernel and the removal's for the
	// runner version, which is a cleanup that stops halfway in production and looks
	// complete here.
	for _, step := range []struct {
		what      string
		fragments []string
	}{
		{"the absence check", []string{"snap", "ls", "ubuntu-2404-x64"}},
		{"the " + KernelKey + " removal", []string{"image-meta", "remove", KernelKey + "." + generation}},
		{
			"the " + RunnerVersionKey + " removal",
			[]string{"image-meta", "remove", RunnerVersionKey + "." + generation},
		},
	} {
		at, ok := f.lastDeadlineOf(step.fragments...)
		if !ok {
			t.Errorf("%s never ran under a deadline of any kind; billet ran %v", step.what, f.calls)

			continue
		}

		if !at.After(removeAt.Add(widenedWait / 2)) {
			t.Errorf("%s ran on a bound taken no later than the removal's: its deadline is %s "+
				"past the removal's, where one constructed after the removal returned would be "+
				"close to %s past it", step.what, at.Sub(removeAt), widenedWait)
		}
	}
}

func TestImportGenerationMetadataCleanupIsBestEffortAfterWithdrawal(t *testing.T) {
	const generation = "g20260815041709"

	raw, device := stageRaw(t, "content")
	f := &importFake{
		device:         device,
		failMetaSetKey: RunnerVersionKey + "." + generation,
		failMetaRemove: true,
	}

	_, err := importClient(t, f).ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if err == nil {
		t.Fatal("an import with no runner version reported success")
	}
	if !strings.Contains(err.Error(), "runner version could not be recorded") ||
		!strings.Contains(err.Error(), "snapshot has been withdrawn") {
		t.Errorf("best-effort cleanup replaced the publication failure: %v", err)
	}
	if !f.ranWith("image-meta", "remove", KernelKey+"."+generation) {
		t.Errorf("rollback never attempted the best-effort metadata cleanup; billet ran %v", f.calls)
	}
}

func TestImportGenerationWithdrawsAfterMetadataCancellation(t *testing.T) {
	const generation = "g20260815041709"

	ctx, cancel := context.WithCancel(t.Context())
	raw, device := stageRaw(t, "content")
	f := &importFake{
		device:           device,
		cancelMetaSetKey: RunnerVersionKey + "." + generation,
		cancel:           cancel,
	}

	_, err := importClient(t, f).ImportGeneration(ctx, "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "vmlinux-6.1.155-ea1d42638d13", "7", importAt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("metadata cancellation returned %v, want context cancellation", err)
	}
	if !f.ranWith("snap", "rm", "ubuntu-2404-x64@"+generation) {
		t.Fatalf("the cancelled import did not withdraw its snapshot; billet ran %v", f.calls)
	}
	for _, key := range []string{KernelKey, RunnerVersionKey} {
		if f.appliedMetadata[key+"."+generation] {
			t.Errorf("the cancelled import retained applied %s metadata", key)
		}
	}
}
