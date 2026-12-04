package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// claimFake is rbd as the reference node's Ceph 20.2.0 answered the trash claim's commands
// (measured 2026-12-03): a trash entry carrying a snapshot refused by `trash rm` with 39; a
// restore by id that succeeds once (a second exits 2, onto a name the pool holds exits 17) and
// keeps the id, as a move back does; and `snap rm` of a snapshot a child reads moving it to the
// trash namespace with exit 0.
type claimFake struct {
	calls    [][]string
	trash    map[string]string            // id -> name
	pool     map[string]string            // name -> id
	snaps    map[string]map[string]string // id -> snapshot -> namespace
	children map[string]int               // id@snapshot -> children
	// taken are trash ids another restore takes first.
	taken map[string]bool
	// infoID overrides the id `rbd info` answers for a name.
	infoID map[string]string
	// trashedChildren are children in the trash, which `children` lists only with --all.
	trashedChildren map[string]int
	// childrenErrs answers that many `children` calls with an error first.
	childrenErrs int
	// snapRmErr answers every `snap rm` with it, removing nothing.
	snapRmErr error
	// meta is each image's metadata, by its id.
	meta map[string]map[string]string
	// infoUnread answers that many `info` calls with something that is not json.
	infoUnread int
	// markLostAnswers makes that many `image-meta set` calls land and then answer an error.
	markLostAnswers int
	// markFailures makes that many `image-meta set` calls answer an error without landing.
	markFailures int
	// markKilled answers a mark that fails, or lands and loses its answer, as execRunner does an rbd
	// killed at its bound: no exit status, the deadline.
	markKilled bool
	// markFailureLeaves is a mark's value a failed `image-meta set` leaves on the image: another
	// write's, landing meanwhile.
	markFailureLeaves string
	// metaListFailures makes that many `image-meta list` calls answer an error.
	metaListFailures int
	// snapsUnread is a pool name, or an id, whose `snap ls` cannot be read.
	snapsUnread string
}

func newClaimFake() *claimFake {
	return &claimFake{
		trash: map[string]string{}, pool: map[string]string{}, snaps: map[string]map[string]string{},
		children: map[string]int{}, taken: map[string]bool{}, infoID: map[string]string{},
		trashedChildren: map[string]int{}, meta: map[string]map[string]string{},
	}
}

func exitError(code int, message string) error {
	return fmt.Errorf("exit status %d: %w", code, cacheExitError{code: code, message: message})
}

// claimFakeName is the name a pool handle or a trash spec names, after its pool.
func claimFakeName(handle string) string {
	_, name, _ := strings.Cut(handle, "/")

	return name
}

func (f *claimFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.calls = append(f.calls, slices.Clone(args))

	switch {
	case slices.Contains(args, "trash"):
		return f.trashVerb(args[slices.Index(args, "trash")+1:])
	case slices.Contains(args, "snap"):
		return f.snapVerb(args[slices.Index(args, "snap")+1:])
	case slices.Contains(args, "children"):
		if f.childrenErrs > 0 {
			f.childrenErrs--

			return nil, exitError(110, "rbd: listing children failed: (110) Connection timed out")
		}

		spec := args[len(args)-1]
		name, snap, _ := strings.Cut(claimFakeName(spec), "@")

		count := f.children[f.pool[name]+"@"+snap]
		if slices.Contains(args, "--all") {
			count += f.trashedChildren[f.pool[name]+"@"+snap]
		}

		entries := make([]map[string]string, count)
		for i := range entries {
			entries[i] = map[string]string{"image": "child"}
		}

		return json.Marshal(entries)
	case slices.Contains(args, "image-meta"):
		verb := args[slices.Index(args, "image-meta")+1]
		id, ok := f.pool[claimFakeName(args[slices.Index(args, "image-meta")+2])]
		if !ok {
			return nil, exitError(2, "rbd: error opening image: (2) No such file or directory")
		}

		switch verb {
		case "set":
			if f.meta[id] == nil {
				f.meta[id] = map[string]string{}
			}

			failed := func() error {
				if f.markKilled {
					return fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
				}

				return exitError(110, "rbd: setting metadata failed: (110) Connection timed out")
			}

			if f.markFailures > 0 {
				f.markFailures--

				if f.markFailureLeaves != "" {
					f.meta[id][args[len(args)-2]] = f.markFailureLeaves
				}

				return nil, failed()
			}

			f.meta[id][args[len(args)-2]] = args[len(args)-1]

			if f.markLostAnswers > 0 {
				f.markLostAnswers--

				return nil, failed()
			}

			return nil, nil
		case "remove":
			delete(f.meta[id], args[len(args)-1])

			return nil, nil
		case "list":
			if f.metaListFailures > 0 {
				f.metaListFailures--

				return nil, exitError(110, "rbd: failed to list metadata: (110) Connection timed out")
			}

			if len(f.meta[id]) == 0 {
				return nil, nil
			}

			return json.Marshal(f.meta[id])
		}

		return nil, fmt.Errorf("claimFake does not understand image-meta %v", args)
	case slices.Contains(args, "info"):
		if f.infoUnread > 0 {
			f.infoUnread--

			return []byte("rbd: image info unavailable"), nil
		}

		name := claimFakeName(args[len(args)-1])
		id, ok := f.pool[name]
		if !ok {
			return nil, exitError(2, "rbd: error opening image: (2) No such file or directory")
		}
		if over, ok := f.infoID[name]; ok {
			id = over
		}

		return json.Marshal(map[string]string{"name": name, "id": id})
	case slices.Contains(args, "ls"):
		names := []string{}
		for name := range f.pool {
			names = append(names, name)
		}

		slices.Sort(names)

		return json.Marshal(names)
	}

	return nil, fmt.Errorf("claimFake does not understand %v", args)
}

func (f *claimFake) trashVerb(args []string) ([]byte, error) {
	switch args[0] {
	case "list":
		type entry struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}

		entries := []entry{}
		for id, name := range f.trash {
			entries = append(entries, entry{ID: id, Name: name})
		}

		slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.ID, b.ID) })

		return json.Marshal(entries)
	case "rm":
		id := claimFakeName(args[len(args)-1])
		if _, ok := f.trash[id]; !ok {
			return nil, exitError(2, "Removing image: 0% complete...failed.")
		}
		if len(f.snaps[id]) != 0 {
			return nil, exitError(39, "rbd: image has snapshots - these must be deleted with 'rbd snap purge' "+
				"before the image can be removed.")
		}

		delete(f.trash, id)

		return nil, nil
	case "restore":
		id := args[slices.Index(args, "--image-id")+1]
		name := args[slices.Index(args, "--image")+1]

		if _, ok := f.trash[id]; !ok || f.taken[id] {
			delete(f.trash, id)

			return nil, exitError(2, "rbd: error: image does not exist in trash")
		}
		if _, ok := f.pool[name]; ok {
			return nil, exitError(17, "rbd: error: an image with the same name already exists")
		}

		delete(f.trash, id)
		f.pool[name] = id

		return nil, nil
	case "mv":
		name := claimFakeName(args[len(args)-1])
		id, ok := f.pool[name]
		if !ok {
			return nil, exitError(2, "rbd: error opening image: (2) No such file or directory")
		}

		delete(f.pool, name)
		f.trash[id] = name

		return nil, nil
	}

	return nil, fmt.Errorf("claimFake does not understand trash %v", args)
}

func (f *claimFake) snapVerb(args []string) ([]byte, error) {
	switch args[0] {
	case "ls":
		if last := args[len(args)-1]; f.snapsUnread != "" && (claimFakeName(last) == f.snapsUnread ||
			last == f.snapsUnread) {
			return nil, exitError(110, "rbd: listing snapshots failed: (110) Connection timed out")
		}

		var id string
		if i := slices.Index(args, "--image-id"); i >= 0 {
			id = args[i+1]
			if _, ok := f.trash[id]; !ok {
				return nil, exitError(2, "rbd: (2) No such file or directory")
			}
		} else {
			var ok bool
			if id, ok = f.pool[claimFakeName(args[len(args)-1])]; !ok {
				return nil, exitError(2, "rbd: (2) No such file or directory")
			}
		}

		type entry struct {
			Name      string            `json:"name"`
			Namespace map[string]string `json:"namespace"`
		}

		entries := []entry{}
		for snap, ns := range f.snaps[id] {
			if ns != "user" && !slices.Contains(args, "--all") {
				continue
			}

			entries = append(entries, entry{Name: snap, Namespace: map[string]string{"type": ns}})
		}

		slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.Name, b.Name) })

		return json.Marshal(entries)
	case "rm":
		if f.snapRmErr != nil {
			return nil, f.snapRmErr
		}

		name, snap, _ := strings.Cut(claimFakeName(args[len(args)-1]), "@")
		id := f.pool[name]

		if _, ok := f.snaps[id][snap]; !ok {
			return nil, exitError(2, "rbd: failed to remove snapshot: (2) No such file or directory")
		}

		// A SNAPSHOT A CHILD READS GOES TO THE TRASH NAMESPACE, AND rm EXITS 0.
		if f.children[id+"@"+snap] > 0 {
			delete(f.snaps[id], snap)
			f.snaps[id]["trashed-"+snap] = "trash"

			return nil, nil
		}

		delete(f.snaps[id], snap)

		return nil, nil
	}

	return nil, fmt.Errorf("claimFake does not understand snap %v", args)
}

// ran reports whether any call named verb at its start, after the client's own arguments.
func (f *claimFake) ran(words ...string) bool {
	for _, call := range f.calls {
		if i := slices.Index(call, words[0]); i >= 0 && len(call) >= i+len(words) &&
			slices.Equal(call[i:i+len(words)], words) {
			return true
		}
	}

	return false
}

const (
	claimOwner   = "deployment-a/node-1"
	claimBuilder = "billet-0123456789abcdef0123456789abcdef"
	claimID      = "8f0924ddd5597c"
	claimGen     = "g20261203170000"
)

func claimClient(t *testing.T, f *claimFake, owner string) *Client {
	t.Helper()

	opts := []Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run)}
	if owner != "" {
		opts = append(opts, WithMapOwner(owner))
	}

	c, err := New(valid(), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// A BUILDER'S CLONE IN THE TRASH CARRYING ITS CAPTURE GENERATION IS SETTLED AND DELETED (#1282):
// claimed by a restore under this node's name, its generation removed by name, moved back, and
// deleted by the id the restore and the move kept.
func TestABuildersCloneCarryingItsGenerationIsPurged(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	c := claimClient(t, f, claimOwner)

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("PurgeTrash = %d, %v, want the entry purged", n, err)
	}

	if len(f.trash) != 0 || len(f.pool) != 0 {
		t.Fatalf("left in the trash %v and the pool %v", f.trash, f.pool)
	}

	// ITS MARK SET AND TAKEN OFF WITHOUT BLOCKLISTING A LOCK'S HOLDER, which would fence every
	// mapped disk on the host.
	for _, verb := range []string{"set", "remove"} {
		if !f.ran("--rbd_blocklist_on_break_lock", "false", "image-meta", verb) {
			t.Fatalf("the claim's mark was %sed without --rbd_blocklist_on_break_lock false: %q", verb, f.calls)
		}
	}

	if !f.ran("trash", "restore") || !f.ran("snap", "rm", "billet-cache/"+c.trashClaimName(claimID, claimBuilder)+"@"+claimGen) {
		t.Fatalf("the entry was not claimed and its generation removed by name: %q", f.calls)
	}
}

// WHAT IS NOT A CAPTURE'S GENERATION OF THE USER NAMESPACE IS LEFT FOR A PERSON, unclaimed and
// reported (#1282).
func TestAnEntryCarryingAnythingElseIsLeftForAPerson(t *testing.T) {
	t.Parallel()

	for name, snaps := range map[string]map[string]string{
		"a snapshot outside the grammar":     {"before-upgrade": "user"},
		"a generation in another namespace":  {claimGen: "trash"},
		"a generation beside something else": {claimGen: "user", "mine": "user"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			f.trash[claimID] = claimBuilder
			f.snaps[claimID] = snaps

			c := claimClient(t, f, claimOwner)

			if n, err := c.PurgeTrash(t.Context()); err == nil || n != 0 {
				t.Fatalf("PurgeTrash = %d, %v, want the entry left and reported", n, err)
			}

			if f.ran("trash", "restore") || f.trash[claimID] != claimBuilder {
				t.Fatalf("the entry was claimed or moved: %v, calls %q", f.trash, f.calls)
			}
		})
	}
}

// A GENERATION A CHILD READS PUTS THE CLAIM BACK UNTOUCHED (#1282): `snap rm` would move the
// snapshot to the trash namespace rather than refuse, so nothing is removed.
func TestAGenerationAChildReadsPutsTheClaimBack(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.children[claimID+"@"+claimGen] = 1

	c := claimClient(t, f, claimOwner)

	if n, err := c.PurgeTrash(t.Context()); err == nil || n != 0 {
		t.Fatalf("PurgeTrash = %d, %v, want the claim put back and reported", n, err)
	}

	if f.ran("snap", "rm") {
		t.Fatalf("a snapshot a child reads was removed: %q", f.calls)
	}

	if f.trash[claimID] != c.trashClaimName(claimID, claimBuilder) || f.snaps[claimID][claimGen] != "user" ||
		len(f.pool) != 0 || len(f.meta[claimID]) != 0 {
		t.Fatalf("the claim was not put back untouched: trash %v, snapshots %v, pool %v", f.trash, f.snaps[claimID],
			f.pool)
	}
}

// AN ENTRY ANOTHER RESTORE TAKES FIRST IS LEFT TO IT (#1282): a person's, or another node's purge.
func TestAnEntryAnotherRestoreTookIsLeft(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.taken[claimID] = true

	c := claimClient(t, f, claimOwner)

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash = %v, want an entry another took left without a failure", err)
	}

	if f.ran("snap", "rm") || f.ran("info") {
		t.Fatalf("this purge acted on an entry another restore took: %q", f.calls)
	}
}

// A NODE THAT NAMES NO OWNER CLAIMS NOTHING (#1282): its claims could not be told from another's.
func TestANodeWithNoOwnerClaimsNothing(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	c := claimClient(t, f, "")

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash = %v, want the entry held as before", err)
	}

	if f.ran("trash", "restore") || f.trash[claimID] != claimBuilder {
		t.Fatalf("a node with no owner claimed the entry: %q", f.calls)
	}
}

// A CLAIM A CRASH LEFT IN THE POOL IS FINISHED BY THIS NODE'S NEXT PASS, AND ANOTHER NODE'S IS NOT
// (#1282).
func TestAClaimACrashLeftIsFinishedOnlyByItsOwnNode(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	other := claimClient(t, newClaimFake(), "deployment-a/node-2").trashClaimName("8f0a42a02d588e", claimBuilder)

	f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.meta[claimID] = map[string]string{claimActiveKey: "active"}
	f.pool[other] = "8f0a42a02d588e"
	f.meta["8f0a42a02d588e"] = map[string]string{claimActiveKey: "active"}
	f.snaps["8f0a42a02d588e"] = map[string]string{claimGen: "user"}

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("PurgeTrash = %d, %v, want this node's claim finished and purged", n, err)
	}

	if _, ok := f.pool[other]; !ok || len(f.snaps["8f0a42a02d588e"]) != 1 {
		t.Fatalf("another node's claim was touched: pool %v, snapshots %v", f.pool, f.snaps)
	}
}

// A CLAIM THAT IS NOT THE ENTRY IT NAMES IS LEFT FOR A PERSON (#1282): its generations are not
// removed.
func TestAClaimThatIsNotItsEntryIsLeft(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	claim := c.trashClaimName(claimID, claimBuilder)
	f.pool[claim] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.meta[claimID] = map[string]string{claimActiveKey: "active"}
	f.infoID[claim] = "ffffffffffffff"

	if _, err := c.PurgeTrash(t.Context()); err == nil {
		t.Fatal("PurgeTrash finished a claim that is not the entry it names")
	}

	if f.ran("snap", "rm") || f.ran("trash", "mv") || f.ran("rename") {
		t.Fatalf("a claim that is not its entry was changed or moved: %q", f.calls)
	}

	if _, ok := f.pool[claim]; !ok {
		t.Fatalf("a claim that is not its entry left the pool: %v", f.pool)
	}

	// SAID ONCE: the next pass asks again, and says nothing of it.
	f.calls = nil

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("the next pass = %v, want the claim said once and left", err)
	}

	if _, ok := f.pool[claim]; !ok || f.ran("snap", "rm") || !f.ran("info") {
		t.Fatalf("the next pass changed, or did not ask again about, a claim that is not its entry: pool %v, "+
			"calls %q", f.pool, f.calls)
	}
}

// A DELETION ANSWERED BY ENOENT'S WORDS IS COUNTED ONLY ON THE TRASH'S LISTING (#1282): rbd prints
// `(2) No such file or directory` for a keyring it cannot find too.
func TestAnENOENTsWordsAreProvedByTheListing(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-stuck"] = "billet-stuck"
	f.trashFailures = map[string]error{
		"billet-cache/id-stuck": errors.New("rbd: unable to find a keyring: (2) No such file or directory"),
	}

	n, err := c.PurgeTrash(t.Context())
	if err == nil || n != 0 {
		t.Fatalf("PurgeTrash = %d, %v, want an entry the trash still lists reported, not counted", n, err)
	}

	if f.trashLists != 2 {
		t.Fatalf("listed the trash %d times, want the pass's listing and the proof's", f.trashLists)
	}
}

// A CHILD IN THE TRASH, WHICH ONLY --all LISTS, REFUSES THE CLAIM TOO (#1282).
func TestATrashedChildRefusesTheClaim(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.trashedChildren[claimID+"@"+claimGen] = 1

	c := claimClient(t, f, claimOwner)

	if n, err := c.PurgeTrash(t.Context()); err == nil || n != 0 {
		t.Fatalf("PurgeTrash = %d, %v, want the claim put back and reported", n, err)
	}

	if f.ran("snap", "rm") {
		t.Fatalf("a snapshot a trashed child reads was removed: %q", f.calls)
	}
}

// AN ANSWER THAT CANNOT BE READ LEAVES THE CLAIM IN THE POOL, AND THE NEXT PASS FINISHES IT
// (#1282): could-not-tell is not a refusal, which would return it untouched.
func TestAClaimNotReadIsFinishedByTheNextPass(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.childrenErrs = 1

	c := claimClient(t, f, claimOwner)

	if _, err := c.PurgeTrash(t.Context()); err == nil {
		t.Fatal("a claim whose children could not be read was settled")
	}

	if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; !ok {
		t.Fatalf("a claim not read left the pool: pool %v, trash %v", f.pool, f.trash)
	}

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 {
		t.Fatalf("the next pass = %d, %v, pool %v, trash %v, want the claim finished and purged", n, err, f.pool,
			f.trash)
	}
}

// A ROOT DISK A PURGE HAS CLAIMED IS NOT PROVED GONE (#1282): the claim in the pool still carries
// what it carried, so a generation's absence is could-not-tell while it is there.
func TestAClaimedRootDiskIsNotProvedGone(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
		t.Fatal("a generation of a root disk a purge has claimed was proved gone")
	}
}

// AN ENTRY NO LONGER LISTED UNDER THE NAME THE PURGE WAS REFUSED FOR IS NOT CLAIMED (#1282): one a
// person restored and trashed again under another name is theirs.
func TestAnEntryRenamedSinceItsRefusalIsNotClaimed(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = "kept-by-a-person"
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	c := claimClient(t, f, claimOwner)

	settled, err := c.settleCarriedGenerations(t.Context(), claimBuilder, claimID)
	if err != nil || settled {
		t.Fatalf("settleCarriedGenerations of an entry listed under another name = %t, %v, want neither", settled, err)
	}

	if f.ran("trash", "restore") {
		t.Fatalf("an entry listed under another name was claimed: %q", f.calls)
	}
}

// A SNAPSHOT'S REMOVAL IS JUDGED BY rbd'S EXIT STATUS, NOT ITS WORDS (#1282): `(2) No such file or
// directory` is also what a keyring rbd cannot find prints, and a removal that may not have run
// leaves the claim in the pool for the next pass.
func TestASnapshotsRemovalIsJudgedByItsExitStatus(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.snapRmErr = exitError(1, "rbd: unable to find a keyring: (2) No such file or directory")

	c := claimClient(t, f, claimOwner)

	if _, err := c.PurgeTrash(t.Context()); err == nil {
		t.Fatal("a claim whose removal failed was settled")
	}

	if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; !ok {
		t.Fatalf("a claim whose removal may not have run left the pool: pool %v, trash %v", f.pool, f.trash)
	}
}

// A CLAIM OF THIS CLIENT'S IN THE POOL WITH NO ACTIVE MARK IS LEFT FOR A PERSON, SAID ONCE (#1282): a
// person's restore of a claim a pass returned carries its claim's name, and the mark came off
// before it went back.
func TestAnUnmarkedClaimIsLeftForAPerson(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	claim := c.trashClaimName(claimID, claimBuilder)
	f.pool[claim] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if _, err := c.PurgeTrash(t.Context()); err == nil || !errors.Is(err, errClaimForAPerson) {
		t.Fatalf("PurgeTrash = %v, want an unmarked claim said for a person", err)
	}

	if f.ran("snap", "rm") || f.ran("trash", "mv") || f.pool[claim] != claimID {
		t.Fatalf("an unmarked claim was finished or moved: pool %v, calls %q", f.pool, f.calls)
	}

	f.calls = nil

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("the next pass = %v, want the claim said once", err)
	}
}

// A CLAIM A PASS RETURNED TO THE TRASH IS SETTLED AGAIN BY A LATER ONE (#1282): its claim's name
// encodes the builder's clone it was, so it is not held for ever once its child has gone.
func TestAReturnedClaimIsSettledAgain(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	other := claimClient(t, newClaimFake(), "deployment-a/node-2").trashClaimName(claimID, claimBuilder)
	f.trash[claimID] = other
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 || len(f.trash) != 0 || len(f.pool) != 0 {
		t.Fatalf("PurgeTrash = %d, %v, trash %v, pool %v, want the returned claim settled and purged", n, err,
			f.trash, f.pool)
	}
}

// A CLAIM OF A ROOT DISK BACK IN THE TRASH IS NOT PROVED GONE EITHER (#1282).
func TestAClaimInTheTrashIsNotProvedGone(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.trash[claimID] = c.trashClaimName(claimID, claimBuilder)
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
		t.Fatal("a generation of a root disk whose claim is in the trash was proved gone")
	}
}

// A CLAIM WHOSE info CANNOT BE READ IS COULD-NOT-TELL, NOT ANOTHER IMAGE (#1282): it stays marked in
// the pool and the next pass finishes it, where a claim that is not its entry is said once and
// left.
func TestAClaimWhoseInfoCannotBeReadIsFinishedLater(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.infoUnread = 1

	c := claimClient(t, f, claimOwner)

	if _, err := c.PurgeTrash(t.Context()); err == nil || errors.Is(err, errClaimForAPerson) {
		t.Fatalf("PurgeTrash = %v, want could-not-tell, not a claim for a person", err)
	}

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("the next pass = %d, %v, want the claim finished and purged", n, err)
	}
}

// A SETTLEMENT REFUSED IS ASKED AGAIN BY THE HOUR, NOT AT EVERY REMOVAL (#1282): each ask costs a
// claim, and a cache client removes images all the time.
func TestARefusedSettlementIsHeldByTheHour(t *testing.T) {
	t.Parallel()

	c := claimClient(t, newClaimFake(), claimOwner)
	now := time.Now()

	hold := trashHold{at: now, removals: c.cacheRemovals.Load(), settleRefused: true}
	c.cacheRemovals.Add(1)

	if c.trashHeldDue(hold, now.Add(time.Minute)) {
		t.Fatal("a refused settlement was due again at the next removal")
	}

	if !c.trashHeldDue(hold, now.Add(trashHeldRecheck)) {
		t.Fatal("a refused settlement was not due again after the hour")
	}
}

// A CLAIM THAT ROUND-TRIPS WHILE A GENERATION'S ABSENCE IS READ IS STILL CAUGHT (#1282): restored
// after the first trash listing and returned before the second pool listing, it is in neither of
// those, and in the trash's second listing.
func TestAClaimThatRoundTripsWhileAbsenceIsReadIsCaught(t *testing.T) {
	t.Parallel()

	// ON BOTH PATHS: the clone failing to open, and a clone made again under its name whose own
	// listing lacks the generation.
	for name, relaunched := range map[string]bool{"the clone gone": false, "a clone made again": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			roundTripWhileAbsenceIsRead(t, relaunched)
		})
	}
}

func roundTripWhileAbsenceIsRead(t *testing.T, relaunched bool) {
	t.Helper()

	f := newClaimFake()
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if relaunched {
		f.pool[claimBuilder] = "relaunched"
		f.snaps["relaunched"] = map[string]string{}
	}

	var (
		trashLists int
		claim      string
	)

	var listings []string

	run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "trash") && slices.Contains(args, "list") {
			listings = append(listings, "trash")

			trashLists++
			if trashLists == 2 {
				f.trash[claimID] = claim
			}
		}

		if args[len(args)-1] == "ls" && !slices.Contains(args, "snap") {
			listings = append(listings, "pool")
		}

		return f.run(ctx, bin, args)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run),
		WithMapOwner(claimOwner))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	claim = c.trashClaimName(claimID, claimBuilder)

	err = c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen)
	if err == nil || !strings.Contains(err.Error(), "is in the trash (listing 2) and may still hold") {
		t.Fatalf("RemoveRootGeneration = %v, want the claim that came back into the trash while its absence was "+
			"read caught on the second trash listing", err)
	}

	if want := []string{"pool", "trash", "pool", "trash"}; !slices.Equal(listings, want) {
		t.Fatalf("the absence proof listed %v, want %v", listings, want)
	}
}

// A CLAIM'S MARK IS AT MOST ONE WRITE, NEVER SENT AGAIN (#1282): one that answered an error, an exit
// status or a deadline, may land late, after a later unmark, and a marked claim a person restores from
// the trash would be taken for this client's. It is read back instead, and proves only its own token:
// a mark that shows it settles the claim; another's, or none, leaves the claim in the pool, never the
// trash. A mark the image already carries is not written over, so nothing is left to land.
func TestAClaimsMarkIsOneWriteReadBackWhenItsAnswerIsLost(t *testing.T) {
	t.Parallel()

	marks := func(f *claimFake) int {
		n := 0
		for _, call := range f.calls {
			if slices.Contains(call, "image-meta") && slices.Contains(call, "set") {
				n++
			}
		}

		return n
	}

	for _, killed := range []bool{false, true} {
		answer := map[bool]string{false: "an exit status", true: "a killed rbd"}[killed]

		t.Run("a write that landed, answered by "+answer, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			f.trash[claimID] = claimBuilder
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.markLostAnswers = 1
			f.markKilled = killed

			n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
			if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 {
				t.Fatalf("PurgeTrash with a lost answer whose mark landed = %d, %v, pool %v, trash %v, want it "+
					"read back and the entry purged", n, err, f.pool, f.trash)
			}

			if got := marks(f); got != 1 {
				t.Fatalf("the claim's mark was sent %d times, want once", got)
			}
		})

		for leaves, why := range map[string]string{"": "nothing", "active:another": "another write's mark"} {
			t.Run("a write that did not land, answered by "+answer+", leaving "+why, func(t *testing.T) {
				t.Parallel()

				f := newClaimFake()
				f.trash[claimID] = claimBuilder
				f.snaps[claimID] = map[string]string{claimGen: "user"}
				f.markFailures = 1
				f.markKilled = killed
				f.markFailureLeaves = leaves

				c := claimClient(t, f, claimOwner)

				if _, err := c.PurgeTrash(t.Context()); err == nil {
					t.Fatal("a claim whose mark was not proved was settled")
				}

				if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; !ok || f.ran("trash", "mv") ||
					len(f.snaps[claimID]) != 1 {
					t.Fatalf("a claim whose mark was not proved left the pool or lost its generation: pool %v, "+
						"trash %v, snapshots %v", f.pool, f.trash, f.snaps[claimID])
				}

				if got := marks(f); got != 1 {
					t.Fatalf("the claim's mark was sent %d times, want once", got)
				}

				if leaves != "" {
					return
				}

				// UNMARKED IN THE POOL: recovery says it for a person and touches nothing of it.
				if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
					t.Fatalf("the next pass = %v, want the unmarked claim said for a person", err)
				}

				if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; !ok || len(f.snaps[claimID]) != 1 ||
					marks(f) != 1 {
					t.Fatalf("an unmarked claim was acted on: pool %v, snapshots %v, %d marks", f.pool,
						f.snaps[claimID], marks(f))
				}
			})
		}
	}

	for _, carried := range []string{"active", "active:earlier"} {
		t.Run("a mark the entry carried into the trash, "+carried, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			f.trash[claimID] = claimBuilder
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.meta[claimID] = map[string]string{claimActiveKey: carried}

			n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
			if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 {
				t.Fatalf("PurgeTrash = %d, %v, pool %v, trash %v, want the claim settled under the mark it carried",
					n, err, f.pool, f.trash)
			}

			if got := marks(f); got != 0 {
				t.Fatalf("a mark the claim already carried was written over %d times", got)
			}
		})
	}

	// A CARRIED MARK FOUND AFTER A READ THAT FAILED is the one taken: the read that succeeded is the one
	// whose value is judged, and nothing is written over it.
	for _, failures := range []int{1, 2} {
		t.Run(fmt.Sprintf("a carried mark read after %d failures", failures), func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			f.trash[claimID] = claimBuilder
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.meta[claimID] = map[string]string{claimActiveKey: "active:earlier"}
			f.metaListFailures = failures

			n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
			if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 || marks(f) != 0 {
				t.Fatalf("PurgeTrash = %d, %v, pool %v, trash %v, %d marks, want the carried mark taken and the "+
					"entry purged with none written", n, err, f.pool, f.trash, marks(f))
			}
		})
	}

	// NOTHING WRITTEN UNTIL THE MARK IS READ: a mark the claim carries, which a read could not show,
	// is finished by recovery with no write of this client's on its way.
	t.Run("a mark that cannot be read", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.meta[claimID] = map[string]string{claimActiveKey: "active:earlier"}
		f.metaListFailures = claimMarkReads

		c := claimClient(t, f, claimOwner)

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Fatal("a claim whose mark could not be read was settled")
		}

		if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; !ok || marks(f) != 0 {
			t.Fatalf("a claim whose mark could not be read: pool %v, %d marks written, want it in the pool and "+
				"none", f.pool, marks(f))
		}

		n, err := c.PurgeTrash(t.Context())
		if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 || marks(f) != 0 {
			t.Fatalf("the next pass = %d, %v, pool %v, trash %v, %d marks, want the carried mark's claim finished "+
				"with none written", n, err, f.pool, f.trash, marks(f))
		}
	})

	// A MARK READ THAT FAILS IS ASKED AGAIN, three times, since a read cannot land late; a claim it
	// never reads is written nothing and keeps whatever mark it carries, so an unmarked one stays in
	// the pool, said for a person, since no pass can tell whether a write of this process's is on its
	// way to it.
	for failures, settles := range map[int]bool{2: true, 3: false} {
		t.Run(fmt.Sprintf("an unmarked entry whose mark read fails %d times", failures), func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			f.trash[claimID] = claimBuilder
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.metaListFailures = failures

			c := claimClient(t, f, claimOwner)

			n, err := c.PurgeTrash(t.Context())
			if settles {
				if err != nil || n != 1 || len(f.pool) != 0 || len(f.trash) != 0 || marks(f) != 1 {
					t.Fatalf("PurgeTrash = %d, %v, pool %v, trash %v, %d marks, want the read asked again and the "+
						"entry purged with one mark", n, err, f.pool, f.trash, marks(f))
				}

				return
			}

			if _, ok := f.pool[c.trashClaimName(claimID, claimBuilder)]; err == nil || !ok || marks(f) != 0 {
				t.Fatalf("PurgeTrash = %d, %v, pool %v, %d marks, want the claim left in the pool with none written",
					n, err, f.pool, marks(f))
			}

			if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) || marks(f) != 0 ||
				len(f.snaps[claimID]) != 1 {
				t.Fatalf("the next pass = %v, %d marks, snapshots %v, want the unmarked claim said for a person "+
					"and untouched", err, marks(f), f.snaps[claimID])
			}
		})
	}

	// A TOKEN OF THE ATTEMPT'S OWN: two attempts of one process on one claim write two tokens, and one
	// attempt's read-back is not proved by another's, so a token is fresh within a process, not only
	// between processes. (The second attempt is staged by hand: the claim moved back to the trash, as a
	// person would, and the hour's hold on its refused settlement let go.)
	t.Run("each attempt's own token", func(t *testing.T) {
		t.Parallel()

		written := func(f *claimFake) string {
			for _, call := range f.calls {
				if slices.Contains(call, "image-meta") && slices.Contains(call, "set") {
					return call[len(call)-1]
				}
			}

			return ""
		}

		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.markFailures = 1

		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Fatal("a claim whose mark did not land was settled")
		}

		token := written(f)
		if !regexp.MustCompile(`^active:[A-Z2-7]{26}$`).MatchString(token) {
			t.Fatalf("the claim's mark was written as %q, want active: and a random token", token)
		}

		// THE SAME CLIENT AND HANDLE AGAIN: its claim moved back to the trash unmarked, as a person
		// would, and the second attempt's failed write leaving the first's token.
		delete(f.pool, claim)
		f.trash[claimID] = claimBuilder
		f.calls = nil

		// THE HOUR'S HOLD ON A REFUSED SETTLEMENT let go, so the second attempt is made now.
		c.trashHeldMu.Lock()
		c.trashHeld = nil
		c.trashHeldMu.Unlock()
		f.markFailures = 1
		f.markFailureLeaves = token

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Fatal("an attempt was proved by another attempt's token")
		}

		if again := written(f); again == token || again == "" {
			t.Fatalf("two attempts of one client wrote the token %q and %q, want two of their own", token, again)
		}

		if _, ok := f.pool[claim]; !ok || f.ran("trash", "mv") {
			t.Fatalf("an attempt proved by another's token left the pool: pool %v, trash %v", f.pool, f.trash)
		}
	})
}

// AN ENTRY UNDER A CLAIM'S NAME LISTED FOR ANOTHER ID IS NOT BILLET'S (#1282): the name encodes the
// entry it was, so under another id it is another image, a person's, and it is neither settled
// nor deleted, carrying snapshots or none.
func TestAClaimListedForAnotherIDIsLeftAlone(t *testing.T) {
	t.Parallel()

	for name, snaps := range map[string]map[string]string{
		"carrying a generation": {claimGen: "user"},
		"carrying nothing":      {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			c := claimClient(t, f, claimOwner)

			f.trash["ffffffffffffff"] = c.trashClaimName(claimID, claimBuilder)
			f.snaps["ffffffffffffff"] = snaps

			if _, err := c.PurgeTrash(t.Context()); err != nil {
				t.Fatalf("PurgeTrash = %v, want an entry that is not billet's left alone", err)
			}

			if f.ran("trash", "rm") || f.ran("trash", "restore") || len(f.trash) != 1 {
				t.Fatalf("an entry under a claim's name listed for another id was acted on: %q", f.calls)
			}
		})
	}
}

// A SETTLEMENT REFUSED BY A PASS IS NOT ASKED AGAIN AT THE NEXT REMOVAL (#1282), through the purge
// that sets the hold.
func TestAPurgeHoldsARefusedSettlementByTheHour(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.children[claimID+"@"+claimGen] = 1

	c := claimClient(t, f, claimOwner)

	if _, err := c.PurgeTrash(t.Context()); err == nil {
		t.Fatal("a settlement a child refused was not reported")
	}

	c.cacheRemovals.Add(1)
	f.calls = nil

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("the next pass = %v, want the entry held", err)
	}

	if f.ran("trash", "restore") || f.ran("trash", "rm") {
		t.Fatalf("a refused settlement was asked again at the next removal: %q", f.calls)
	}
}

// A MARKED CLAIM WHOSE info RECOVERY CANNOT READ IS FINISHED BY A LATER PASS (#1282): could-not-tell
// in recovery is asked again, not said once and left.
func TestRecoveryAsksAgainAfterAnUnreadInfo(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.meta[claimID] = map[string]string{claimActiveKey: "active"}
	f.infoUnread = 2

	// SAID EVERY PASS IT CANNOT BE READ: could-not-tell is never one said once and then silent.
	for attempt := range 2 {
		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Fatalf("pass %d finished, or said nothing of, a claim whose info it could not read", attempt)
		}
	}

	n, err := c.PurgeTrash(t.Context())
	if err != nil || n != 1 || len(f.pool) != 0 {
		t.Fatalf("the next pass = %d, %v, pool %v, want the claim finished and purged", n, err, f.pool)
	}
}

// A CLAIM IN THE POOL THAT NO LONGER CARRIES THE GENERATION DOES NOT HOLD ITS ABSENCE (#1282): one a
// return cut short left, unmarked, would otherwise keep the builder's teardown for ever.
func TestAClaimNotCarryingTheGenerationDoesNotHoldItsAbsence(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
	f.snaps[claimID] = map[string]string{}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err != nil {
		t.Fatalf("RemoveRootGeneration beside a claim that carries no generation = %v, want it proved absent", err)
	}
}

// A CLAIM WHOSE LISTING CANNOT BE READ, OR THAT CARRIES A SNAPSHOT OF ANOTHER NAMESPACE, HOLDS ITS
// CLONE'S GENERATION'S ABSENCE (#1282): a snapshot a child came to read is renamed into the trash
// namespace, keeping the generation's name only as its original.
func TestAClaimThatMayCarryTheGenerationHoldsItsAbsence(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		snaps    map[string]string
		snapsErr bool
	}{
		"a snapshot in the trash namespace": {snaps: map[string]string{"6f1c2f0e-renamed": "trash"}},
		"a listing that cannot be read":     {snapsErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			c := claimClient(t, f, claimOwner)

			claim := c.trashClaimName(claimID, claimBuilder)
			f.pool[claim] = claimID
			f.snaps[claimID] = tc.snaps

			if tc.snapsErr {
				f.snapsUnread = claim
			}

			if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
				t.Fatal("a generation a claim may still carry was proved gone")
			}
		})
	}
}

// AN IMAGE MADE AGAIN UNDER THE CLONE'S NAME SAYS NOTHING OF THE ONE A CLAIM TOOK (#1282): a relaunch
// of the lease reuses the name, while a claim of the old image may still carry the generation.
func TestAReplacementUnderTheClonesNameDoesNotProveItsGenerationGone(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[claimBuilder] = "relaunched"
	f.snaps["relaunched"] = map[string]string{}
	f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
		t.Fatal("a generation a claim of the old image carries was proved gone by its replacement's listing")
	}
}

// THE OLD CLONE IN THE TRASH UNDER ITS OWN NAME HOLDS ITS GENERATION'S ABSENCE, WHATEVER AN IMAGE MADE
// AGAIN UNDER THE NAME LISTS (#1282).
func TestTheOldCloneInTheTrashHoldsWhateverItsReplacementLists(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[claimBuilder] = "relaunched"
	f.snaps["relaunched"] = map[string]string{}
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
		t.Fatal("a generation the old clone in the trash carries was proved gone by its replacement's listing")
	}
}

// A CLAIM'S NAME IN THE TRASH HOLDS NOTHING IT CANNOT CARRY (#1282): one under another id is
// another image, and one whose listing by id has only an unrelated snapshot of the user namespace
// does not carry the generation, so neither keeps the builder's teardown for ever.
func TestAClaimInTheTrashHoldsOnlyWhatItMayCarry(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		id    string
		snaps map[string]string
	}{
		"listed for another id":          {id: "ffffffffffffff", snaps: map[string]string{claimGen: "user"}},
		"carrying an unrelated snapshot": {id: claimID, snaps: map[string]string{"before-upgrade": "user"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newClaimFake()
			c := claimClient(t, f, claimOwner)

			f.trash[tc.id] = c.trashClaimName(claimID, claimBuilder)
			f.snaps[tc.id] = tc.snaps

			if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err != nil {
				t.Fatalf("RemoveRootGeneration beside a claim that cannot carry %s = %v, want it proved absent", claimGen,
					err)
			}
		})
	}
}

// A CLONE WHOSE OWN LISTING LACKS THE GENERATION, WITH NOTHING ELSE OF IT ANYWHERE, IS PROVED (#1267,
// #1282): the clone's own name in the pool is the listing just read, not a reason to hold.
func TestAClonesOwnListingProvesItsGenerationGone(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)

	f.pool[claimBuilder] = claimID
	f.snaps[claimID] = map[string]string{}

	if err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err != nil {
		t.Fatalf("RemoveRootGeneration of a generation its clone's own listing leaves out = %v, want it proved gone", err)
	}
}

// WHAT THE TRASH MAY HOLD, BY ITS ENTRY'S LISTING BY ID (#1282), on both of the absence proof's paths: an
// entry of the clone, under its own name or as a claim of it, carrying the generation or a snapshot a
// child renamed into another namespace may carry the generation, and one whose listing cannot be read
// could; one carrying only an unrelated snapshot of the user namespace does not, and holds no teardown
// for ever.
func TestTheTrashHoldsByItsEntrysListing(t *testing.T) {
	t.Parallel()

	type entryCase struct {
		claimed bool
		snaps   map[string]string
		unread  bool
		held    bool
		otherID bool
	}

	cases := map[string]entryCase{}

	// A CLAIM'S NAME LISTED FOR ANOTHER ID is another image, whatever it carries.
	cases["a claim's name listed for another id"] = entryCase{otherID: true, claimed: true,
		snaps: map[string]string{claimGen: "user"}}

	for _, claimed := range []bool{false, true} {
		entry := map[bool]string{false: "the old clone", true: "a claim"}[claimed]
		cases[entry+" carrying another namespace"] = entryCase{claimed: claimed, snaps: map[string]string{"x": "trash"},
			held: true}
		cases[entry+" whose listing cannot be read"] = entryCase{claimed: claimed, snaps: map[string]string{},
			unread: true, held: true}
		cases[entry+" carrying an unrelated snapshot"] = entryCase{claimed: claimed,
			snaps: map[string]string{"before-upgrade": "user"}}
		cases[entry+" carrying the generation"] = entryCase{claimed: claimed, snaps: map[string]string{claimGen: "user"},
			held: true}
	}

	for name, tc := range cases {
		for _, relaunched := range []bool{true, false} {
			path := map[bool]string{true: "beside a clone made again", false: "with the clone gone"}[relaunched]

			t.Run(name+" "+path, func(t *testing.T) {
				t.Parallel()

				f := newClaimFake()
				c := claimClient(t, f, claimOwner)

				if relaunched {
					f.pool[claimBuilder] = "relaunched"
					f.snaps["relaunched"] = map[string]string{}
				}

				id := claimID
				if tc.otherID {
					id = "ffffffffffffff"
				}

				f.trash[id] = claimBuilder
				if tc.claimed {
					f.trash[id] = c.trashClaimName(claimID, claimBuilder)
				}

				f.snaps[id] = tc.snaps

				if tc.unread {
					f.snapsUnread = id
				}

				// AN ENTRY THERE ALL ALONG is caught on the first trash listing.
				err := c.RemoveRootGeneration(t.Context(), claimBuilder, claimGen)
				if tc.held && (err == nil || !strings.Contains(err.Error(), "is in the trash (listing 1)")) {
					t.Fatalf("RemoveRootGeneration = %v, want it held by the entry in the trash", err)
				}

				if !tc.held && err != nil {
					t.Fatalf("RemoveRootGeneration = %v, want the generation proved absent", err)
				}
			})
		}
	}
}
