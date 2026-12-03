package ceph

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// goldenFake answers rbd and ceph by verb, each verb's answer a function of the
// invocation's words, and records every invocation and the binary it ran.
type goldenFake struct {
	calls  [][]string
	bins   []string
	answer map[string]func(words []string) ([]byte, error)
}

func newGoldenFake() *goldenFake {
	f := &goldenFake{answer: map[string]func([]string) ([]byte, error){}}

	// THE SHARE LOCK, held by whoever added it last: an add records its cookie, and a
	// listing answers it, so a release finds its own.
	var cookie string

	f.answer["lock add"] = func(words []string) ([]byte, error) {
		if len(words) < 4 {
			return nil, fmt.Errorf("lock add without an image and a cookie: %v", words)
		}

		// EXCLUSIVE, as rbd's is: a second add while one is held answers EBUSY.
		if cookie != "" {
			return nil, fmt.Errorf("rbd: lock is already held: %w", cacheExitError{code: 16,
				message: "rbd: lock is already held"})
		}

		cookie = words[len(words)-1]

		return []byte{}, nil
	}
	// NOTHING HAS A GOLDEN OPEN, AND NO BUILDER'S ROOT DISK IS IN THE POOL, unless a
	// test says so.
	f.answer["status"] = answering(`{"watchers":[]}`, nil)
	f.answer["ls"] = answering(`[]`, nil)
	f.answer["lock rm"] = func(words []string) ([]byte, error) {
		if !slices.Contains(words, cookie) {
			return nil, fmt.Errorf("lock rm of a cookie that does not hold the lock: %v", words)
		}

		cookie = ""

		return []byte{}, nil
	}
	f.answer["lock ls"] = func([]string) ([]byte, error) {
		if cookie == "" {
			return nil, errors.New("no lock was added")
		}

		return fmt.Appendf(nil, `[{"id":%q,"locker":"client.1"}]`, cookie), nil
	}

	return f
}

// lockVerbs are the share lock's own commands, which dataVerbs leaves out.
var lockVerbs = []string{"create", "lock add", "lock ls", "lock rm", "image-meta remove"}

// dataVerbs lists the verbs of every invocation but the share lock's, in order.
func (f *goldenFake) dataVerbs() []string {
	var verbs []string

	for _, verb := range f.verbs() {
		if !slices.Contains(lockVerbs, verb) {
			verbs = append(verbs, verb)
		}
	}

	return verbs
}

func (f *goldenFake) run(ctx context.Context, bin string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("rbd did not answer: %w", err)
	}

	f.calls = append(f.calls, args)
	f.bins = append(f.bins, bin)

	words := dropFlags(args)
	if answer, ok := f.answer[goldenVerb(words)]; ok {
		return answer(words)
	}

	return nil, nil
}

// goldenVerb is an invocation's verb: two words for rbd's grouped commands.
func goldenVerb(words []string) string {
	if len(words) >= 2 && slices.Contains([]string{"snap", "image-meta", "trash", "device", "lock"}, words[0]) {
		return words[0] + " " + words[1]
	}

	if len(words) == 0 {
		return ""
	}

	return words[0]
}

// verbs lists the verbs of every invocation, in order.
func (f *goldenFake) verbs() []string {
	verbs := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		verbs = append(verbs, goldenVerb(dropFlags(call)))
	}

	return verbs
}

// wordsOf lists the words of every invocation of verb, in order.
func (f *goldenFake) wordsOf(verb string) [][]string {
	var all [][]string

	for _, call := range f.calls {
		if words := dropFlags(call); goldenVerb(words) == verb {
			all = append(all, words)
		}
	}

	return all
}

func goldenFakeClient(t *testing.T, f *goldenFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
		noUndoBackoff)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// answering answers every invocation of a verb with out and err.
func answering(out string, err error) func([]string) ([]byte, error) {
	return func([]string) ([]byte, error) {
		if out == "" {
			return nil, err
		}

		return []byte(out), err
	}
}

// absent is rbd saying an image is not there.
func absent(image string) error {
	return fmt.Errorf("rbd: error opening image %s: (2) No such file or directory", image)
}

// byImage answers a verb whose last word is an image spec from a table, and absent
// for an image the table does not name.
func byImage(table map[string]string) func([]string) ([]byte, error) {
	return func(words []string) ([]byte, error) {
		image := words[len(words)-1]

		out, ok := table[image]
		if !ok {
			return nil, absent(image)
		}

		return []byte(out), nil
	}
}

const (
	goldenPool   = "billet-cache/"
	otherBuilder = "0123456789abcdef0123456789abcdef"
	thirdBuilder = "fedcba9876543210fedcba9876543210"
)

// THE POOL'S GOLDENS ARE LISTED WHOLE: each golden-<lease id> family once, in name
// order, with who published it, its generations, the clones that read them and
// whether its files are shared; a name of any other shape is no golden's; and a disk
// that vanishes between the listing and its reading is listed as gone, not failed.
func TestTheCachePoolsGoldensAreListedWhole(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()

	// THE VANISHING DISK IS LISTED ONCE: the listing that proves it gone no longer has
	// it.
	listings := 0
	f.answer["ls"] = func([]string) ([]byte, error) {
		listings++

		// ONE LISTING TO FIND THEM, AND ONE PROOF THE VANISHED DISK IS GONE.
		if listings > 2 {
			return nil, fmt.Errorf("the pool was listed %d times", listings)
		}

		vanishing := ""
		if listings == 1 {
			vanishing = fmt.Sprintf(",%q", GoldenPrefix+strings.Repeat("a", 32))
		}

		return fmt.Appendf(nil, `[%q,%q,%q,%q,%q,%q,%q%s]`, "billet-abc", testGolden, testGolden+"-state",
			testGolden+"-memory", "golden-app", GoldenPrefix+otherBuilder, GoldenPrefix+thirdBuilder+"-state",
			vanishing), nil
	}
	f.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden: `{"billet.golden.deployment":"dep-1","billet.golden.snapshot":"gold-1",` +
			`"billet.golden.builder":"` + testBuilder + `","something.else":"x"}`,
		goldenPool + GoldenPrefix + otherBuilder: ``,
		// A SHARE WHOSE DISK IS GONE says who shared it.
		goldenPool + GoldenPrefix + thirdBuilder + "-state": `{"billet.golden.deployment":"dep-1"}`,
	})
	f.answer["snap ls"] = byImage(map[string]string{
		goldenPool + testGolden:                  `[{"id":4,"name":"g20261021030405","size":1}]`,
		goldenPool + GoldenPrefix + otherBuilder: `[]`,
	})
	f.answer["children"] = byImage(map[string]string{
		goldenPool + testGolden:                  `[{"pool":"billet-cache","pool_namespace":"","image":"billet-fork"}]`,
		goldenPool + GoldenPrefix + otherBuilder: `[]`,
	})

	goldens, err := goldenFakeClient(t, f).ListGoldens(t.Context())
	if err != nil {
		t.Fatalf("ListGoldens: %v", err)
	}

	// IN NAME ORDER, as the pool's listing is read.
	want := []Golden{
		{Builder: otherBuilder, Disk: true, Meta: map[string]string{}, Children: []string{}},
		{
			Builder: testBuilder, Disk: true, Shared: true, Files: true,
			Meta:        map[string]string{"deployment": "dep-1", "snapshot": "gold-1", "builder": testBuilder},
			Generations: []string{"g20261021030405"}, Children: []string{"billet-cache/billet-fork"},
		},
		// A DISK THAT VANISHED between the listing and its reading: aaaa… was listed
		// and the table answers absent for it.
		{Builder: strings.Repeat("a", 32)},
		// A PARTIAL SHARE WITH NO DISK is listed with its files and who shared them,
		// not as gone.
		{Builder: thirdBuilder, Files: true, Meta: map[string]string{"deployment": "dep-1"}},
	}

	if len(goldens) != len(want) {
		t.Fatalf("ListGoldens = %+v, want %+v", goldens, want)
	}

	for i := range want {
		g, w := goldens[i], want[i]
		if g.Builder != w.Builder || g.Disk != w.Disk || g.Shared != w.Shared || g.Files != w.Files || !g.Read ||
			!mapsEqual(g.Meta, w.Meta) || !slices.Equal(g.Generations, w.Generations) ||
			!slices.Equal(g.Children, w.Children) {
			t.Errorf("golden %d = %+v, want %+v", i, g, w)
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if b[k] != v {
			return false
		}
	}

	return true
}

// A LISTING THAT CANNOT BE READ IS AN ERROR, never a short answer: a sweep frees what
// is absent from it.
func TestAGoldenListingThatCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()

	for name, stage := range map[string]func(*goldenFake){
		"the pool's listing": func(f *goldenFake) {
			f.answer["ls"] = func([]string) ([]byte, error) { return nil, errors.New("rbd: (110) timed out") }
		},
		"a golden's metadata": func(f *goldenFake) {
			f.answer["image-meta list"] = func([]string) ([]byte, error) {
				return nil, errors.New("rbd: (110) timed out")
			}
		},
		"a golden's generations": func(f *goldenFake) {
			f.answer["snap ls"] = answering("not json", nil)
		},
		"a golden's clones": func(f *goldenFake) {
			f.answer["children"] = func([]string) ([]byte, error) {
				return nil, errors.New("rbd: (13) Permission denied")
			}
		},
	} {
		f := newGoldenFake()
		f.answer["ls"] = answering(fmt.Sprintf(`[%q]`, testGolden), nil)
		f.answer["snap ls"] = answering(`[]`, nil)
		stage(f)

		if goldens, err := goldenFakeClient(t, f).ListGoldens(t.Context()); err == nil {
			t.Errorf("ListGoldens answered %+v when %s could not be read", goldens, name)
		}
	}
}

// A RECLAIM REMOVES THE SHARED FILES WHILE THE DISK STILL PROVES THEM ITS OWN, THEN
// EVERY GENERATION, THEN MOVES THE DISK TO THE TRASH, and never asks `rbd rm` of the
// disk, which a clone of a removed generation makes it refuse (measured, exit 39). A
// shared file an interrupted share left unlabelled goes too, since the disk proves it.
func TestAReclaimRemovesItsFilesThenTheGenerationsThenTrashesTheDisk(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden:             `{"billet.golden.deployment":"dep-1"}`,
		goldenPool + testGolden + "-state":  `{"billet.golden.deployment":"dep-1"}`,
		goldenPool + testGolden + "-memory": ``,
	})
	f.answer["snap ls"] = answering(`[{"name":"g20261021030405"},{"name":"g20261022030405"}]`, nil)

	if err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err != nil {
		t.Fatalf("ReclaimGolden: %v", err)
	}

	want := []string{"image-meta list", "status", "image-meta set", "ls", "image-meta list", "rm", "image-meta list", "rm",
		"snap ls", "snap rm", "snap rm", "trash mv"}
	if got := f.dataVerbs(); !slices.Equal(got, want) {
		t.Fatalf("the reclaim ran %v, want %v", got, want)
	}

	// THE NAME RETIRED ON THE SHARE-LOCK IMAGE, before the move a purge may finish by it.
	if retired := f.wordsOf("image-meta set"); len(retired) != 1 ||
		!slices.Equal(retired[0][2:], []string{goldenPool + goldenShareLockName, "billet.reclaimed." + testBuilder,
			"dep-1"}) {
		t.Errorf("the reclaim retired %v, want the builder's name on the share-lock image", retired)
	}

	// ALL OF IT UNDER THE SHARE LOCK, so no share puts back what it removes.
	if verbs := f.verbs(); slices.Index(verbs, "lock add") > slices.Index(verbs, "image-meta list") ||
		slices.Index(verbs, "lock rm") < slices.Index(verbs, "trash mv") {
		t.Errorf("the reclaim ran %v, want it all under the share lock", verbs)
	}

	removed := f.wordsOf("snap rm")
	if removed[0][2] != goldenPool+testGolden+"@g20261021030405" || removed[1][2] != goldenPool+testGolden+"@g20261022030405" {
		t.Errorf("the reclaim removed the generations %v", removed)
	}

	if trashed := f.wordsOf("trash mv"); trashed[0][2] != goldenPool+testGolden {
		t.Errorf("the reclaim trashed %v, want the golden's disk", trashed)
	}

	if rm := f.wordsOf("rm"); len(rm) != 2 || rm[0][1] != goldenPool+testGolden+"-state" ||
		rm[1][1] != goldenPool+testGolden+"-memory" {
		t.Errorf("the reclaim removed %v, want the shared state and memory", rm)
	}
}

// ONLY A GOLDEN ITS DEPLOYMENT PUBLISHED IS RECLAIMED: one recording another, recording
// none, or whose record cannot be read is left alone, with nothing removed.
func TestAReclaimTakesOnlyAGoldenItsDeploymentPublished(t *testing.T) {
	t.Parallel()

	for name, meta := range map[string]func([]string) ([]byte, error){
		"another deployment's":           answering(`{"billet.golden.deployment":"dep-2"}`, nil),
		"one that records no deployment": func([]string) ([]byte, error) { return nil, nil },
		"one whose record cannot be read": func([]string) ([]byte, error) {
			return nil, errors.New("rbd: (110) timed out")
		},
	} {
		f := newGoldenFake()
		f.answer["image-meta list"] = meta

		if err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err == nil {
			t.Errorf("ReclaimGolden of %s golden succeeded", name)
		}

		for _, verb := range f.dataVerbs() {
			if verb != "image-meta list" {
				t.Errorf("a refused reclaim of %s golden ran %s", name, verb)
			}
		}
	}

	f := newGoldenFake()
	if err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), "golden-app", "dep-1"); err == nil ||
		len(f.calls) != 0 {
		t.Errorf("ReclaimGolden of a name that is no lease = %v, ran %v", err, f.calls)
	}

	if err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, " "); err == nil || len(f.calls) != 0 {
		t.Errorf("ReclaimGolden for no deployment = %v, ran %v", err, f.calls)
	}
}

// A RECLAIM THAT STOPPED AFTER THE TRASH IS FINISHED BY THE NEXT: the disk is gone,
// so a shared file is removed only if it names the deployment itself; one that names
// none is left, since nothing proves it this deployment's any more.
func TestAReclaimFinishesWhatAnInterruptedOneLeft(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden + "-state":  `{"billet.golden.deployment":"dep-1"}`,
		goldenPool + testGolden + "-memory": ``,
	})

	err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, "dep-1")
	if err == nil || !strings.Contains(err.Error(), "records no deployment") {
		t.Fatalf("ReclaimGolden = %v, want the unattributed memory left for an operator", err)
	}

	if rm := f.wordsOf("rm"); len(rm) != 1 || rm[0][1] != goldenPool+testGolden+"-state" {
		t.Errorf("the reclaim removed %v, want only the state that names its deployment", rm)
	}

	if len(f.wordsOf("trash mv")) != 0 || len(f.wordsOf("snap rm")) != 0 {
		t.Errorf("a reclaim of a disk already gone touched it: %v", f.verbs())
	}

	// AND A TRASH MOVE OF A DISK ALREADY MOVED IS DONE, not a failure.
	again := newGoldenFake()
	again.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: `{"billet.golden.deployment":"dep-1"}`})
	again.answer["snap ls"] = answering(`[]`, nil)
	again.answer["trash mv"] = answering("", absent(goldenPool+testGolden))

	if err := goldenFakeClient(t, again).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err != nil {
		t.Errorf("ReclaimGolden whose trash move found nothing = %v", err)
	}
}

// THE STORE IS THE CLUSTER AND THE POOL: its fsid, asked of `ceph`, and the cache pool.
func TestAStoreIsNamedByItsClusterAndPool(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["fsid"] = answering("56ce464e-972e-11f1-8000-7cc255e29d6d\n", nil)

	id, err := goldenFakeClient(t, f).StoreID(t.Context())
	if err != nil || id != "ceph:56ce464e-972e-11f1-8000-7cc255e29d6d/billet-cache" {
		t.Fatalf("StoreID = %q, %v", id, err)
	}

	if !slices.Equal(f.bins, []string{"/usr/bin/ceph"}) {
		t.Errorf("StoreID ran %v, want the ceph command", f.bins)
	}

	for _, answer := range []string{"", "not-a-fsid", "56CE464E-972E-11F1-8000-7CC255E29D6D", "56ce464e972e11f180007cc255e29d6d"} {
		bad := newGoldenFake()
		bad.answer["fsid"] = answering(answer, nil)

		if id, err := goldenFakeClient(t, bad).StoreID(t.Context()); err == nil {
			t.Errorf("StoreID took %q as a fsid: %q", answer, id)
		}
	}
}

// The state and memory a share reads.
var (
	testState  = strings.Repeat("s", 70001)
	testMemory = strings.Repeat("m", 4096)
)

// shareTest shares testState and testMemory, with record, through c.
func shareTest(t *testing.T, c *Client, builder, deployment string, record []byte) error {
	t.Helper()

	return c.ShareGoldenFiles(t.Context(), builder, deployment, strings.NewReader(testState), int64(len(testState)),
		strings.NewReader(testMemory), int64(len(testMemory)), record)
}

var testRecord = []byte("{\"format\": 4}\n")

// ourDisk is the golden's disk, labelled as dep-1's, which a share must find first.
const ourDisk = `{"billet.golden.deployment":"dep-1"}`

// A SHARE IMPORTS THE MEMORY, THEN THE STATE, FROM WHAT IT WAS GIVEN TO READ, LABELLING
// EACH, THE STATE'S RECORD LAST OF ALL: an interrupted share is one whose record was
// never written, which a fetch takes for no share at all.
func TestAGoldensFilesAreSharedWithTheRecordLast(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	c, imported := goldenStreamClient(t, f, nil)

	if err := shareTest(t, c, testBuilder, "dep-1", testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles: %v", err)
	}

	var images []string

	for _, call := range f.calls {
		if slices.Contains(call, "import") {
			// FROM STANDARD INPUT, with the object map a deletion needs.
			if !slices.Equal(call[len(call)-4:len(call)-1], []string{"--image-feature", cacheImageFeatures, "-"}) {
				t.Errorf("%v does not import from standard input with the cache features", call)
			}

			images = append(images, call[len(call)-1])
		}
	}

	if !slices.Equal(images, []string{goldenPool + testGolden + "-memory", goldenPool + testGolden + "-state"}) {
		t.Errorf("the share imported %v, want the memory and then the state", images)
	}

	if imported[goldenPool+testGolden+"-memory"] != testMemory || imported[goldenPool+testGolden+"-state"] != testState {
		t.Errorf("the share imported %d and %d bytes, want the files it was given",
			len(imported[goldenPool+testGolden+"-memory"]), len(imported[goldenPool+testGolden+"-state"]))
	}

	var labels []string
	for _, words := range f.wordsOf("image-meta set") {
		labels = append(labels, words[2]+" "+words[3]+"="+words[4])
	}

	want := []string{
		goldenPool + testGolden + "-memory billet.golden.size=4096",
		goldenPool + testGolden + "-memory billet.golden.deployment=dep-1",
		goldenPool + testGolden + "-state billet.golden.size=70001",
		goldenPool + testGolden + "-state billet.golden.deployment=dep-1",
		goldenPool + testGolden + "-state billet.golden.record=" + base64.StdEncoding.EncodeToString(testRecord),
	}
	if !slices.Equal(labels, want) {
		t.Errorf("the share labelled %v, want %v", labels, want)
	}
}

// A SHARE OF FEWER BYTES THAN IT WAS TOLD IS NOT WHOLE: the image is removed and no
// label is written, so nothing reads it as a share.
func TestAShareShorterThanItsSizeIsRemoved(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	c, _ := goldenStreamClient(t, f, nil)

	err := c.ShareGoldenFiles(t.Context(), testBuilder, "dep-1", strings.NewReader(testState),
		int64(len(testState)), strings.NewReader(testMemory[:100]), int64(len(testMemory)), testRecord)
	if err == nil || !strings.Contains(err.Error(), "100 bytes of the 4096") {
		t.Fatalf("ShareGoldenFiles of a short memory = %v, want it refused", err)
	}

	// AFTER ITS IMPORT: the first removal, before it, finishes a name nothing could open.
	verbs := f.verbs()
	if rm := f.wordsOf("rm"); len(rm) == 0 || rm[len(rm)-1][1] != goldenPool+testGolden+"-memory" ||
		slices.Index(verbs, "import") > lastIndex(verbs, "rm") {
		t.Errorf("a short share ran %v and removed %v, want its image removed after its import", verbs, rm)
	}

	if labels := f.wordsOf("image-meta set"); len(labels) != 0 {
		t.Errorf("a short share was labelled %v", labels)
	}
}

// A SHARE ALREADY WHOLE IS LEFT AS IT IS, and one partly there, or of other bytes, is
// removed and shared again; another deployment's is never replaced.
func TestASharedGoldenIsSharedOnceAndAPartialOneAgain(t *testing.T) {
	t.Parallel()

	record := base64.StdEncoding.EncodeToString(testRecord)

	whole := newGoldenFake()
	whole.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden: ourDisk,
		goldenPool + testGolden + "-state": `{"billet.golden.size":"70001","billet.golden.deployment":"dep-1",` +
			`"billet.golden.record":"` + record + `"}`,
		goldenPool + testGolden + "-memory": `{"billet.golden.size":"4096","billet.golden.deployment":"dep-1"}`,
	})
	wholeClient, _ := goldenStreamClient(t, whole, nil)

	if err := shareTest(t, wholeClient, testBuilder, "dep-1", testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles of a whole share: %v", err)
	}

	if got := whole.dataVerbs(); !slices.Equal(got, []string{"image-meta list", "image-meta list", "image-meta list"}) {
		t.Errorf("a whole share ran %v, want only its three readings", got)
	}

	partial := newGoldenFake()
	partial.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden:             ourDisk,
		goldenPool + testGolden + "-state":  `{"billet.golden.size":"70001"}`,
		goldenPool + testGolden + "-memory": `{"billet.golden.size":"4096","billet.golden.deployment":"dep-1"}`,
	})
	partialClient, imported := goldenStreamClient(t, partial, nil)

	if err := shareTest(t, partialClient, testBuilder, "dep-1", testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles of a partial share: %v", err)
	}

	if rm := partial.wordsOf("rm"); len(rm) != 1 || rm[0][1] != goldenPool+testGolden+"-state" {
		t.Errorf("a partial share removed %v, want the state that has no record", rm)
	}

	if len(imported) != 1 || imported[goldenPool+testGolden+"-state"] != testState {
		t.Errorf("a partial share imported %d images, want the state again", len(imported))
	}

	// ANOTHER DEPLOYMENT'S IS NEVER REPLACED, and nothing is shared beside a disk that
	// is not this deployment's.
	for name, meta := range map[string]map[string]string{
		"a file another deployment shared": {
			goldenPool + testGolden:             ourDisk,
			goldenPool + testGolden + "-memory": `{"billet.golden.size":"1","billet.golden.deployment":"dep-2"}`,
		},
		"a disk another deployment published": {goldenPool + testGolden: `{"billet.golden.deployment":"dep-2"}`},
		"a disk that records no deployment":   {goldenPool + testGolden: ``},
		"no disk at all":                      {},
	} {
		f := newGoldenFake()
		f.answer["image-meta list"] = byImage(meta)
		c, _ := goldenStreamClient(t, f, nil)

		if err := shareTest(t, c, testBuilder, "dep-1", testRecord); err == nil {
			t.Errorf("a share beside %s succeeded", name)
		}

		for _, verb := range f.dataVerbs() {
			if verb != "image-meta list" {
				t.Errorf("a refused share beside %s ran %s", name, verb)
			}
		}
	}

	for name, tc := range map[string]struct {
		builder, deployment string
		record              []byte
	}{
		"no builder":         {"golden-app", "dep-1", testRecord},
		"no deployment":      {testBuilder, "", testRecord},
		"no record":          {testBuilder, "dep-1", nil},
		"a record too large": {testBuilder, "dep-1", make([]byte, maxSharedRecord+1)},
	} {
		f := newGoldenFake()
		c, _ := goldenStreamClient(t, f, nil)

		if err := shareTest(t, c, tc.builder, tc.deployment, tc.record); err == nil || len(f.calls) != 0 {
			t.Errorf("a share with %s = %v, ran %v", name, err, f.calls)
		}
	}
}

// sharedTables stages a whole share, then edit changes it.
func sharedTables(edit func(meta, sizes map[string]string)) *goldenFake {
	meta := map[string]string{
		goldenPool + testGolden + "-state": `{"billet.golden.size":"70001","billet.golden.deployment":"dep-1",` +
			`"billet.golden.record":"` + base64.StdEncoding.EncodeToString(testRecord) + `"}`,
		goldenPool + testGolden + "-memory": `{"billet.golden.size":"4096","billet.golden.deployment":"dep-1"}`,
	}
	sizes := map[string]string{
		goldenPool + testGolden + "-state":  `{"size":70001}`,
		goldenPool + testGolden + "-memory": `{"size":4096}`,
	}

	edit(meta, sizes)

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(meta)
	f.answer["info"] = byImage(sizes)

	return f
}

// A SHARE IS READ BEFORE ANYTHING IS COPIED, and one that is not whole is no share.
func TestASharedGoldenIsReadWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	f := sharedTables(func(map[string]string, map[string]string) {})

	record, deployment, stateSize, memorySize, err := goldenFakeClient(t, f).SharedGolden(t.Context(), testBuilder)
	if err != nil || !bytes.Equal(record, testRecord) || deployment != "dep-1" || stateSize != 70001 ||
		memorySize != 4096 {
		t.Fatalf("SharedGolden = %q, %q, %d, %d, %v", record, deployment, stateSize, memorySize, err)
	}

	for name, edit := range map[string]func(meta, sizes map[string]string){
		"no state": func(meta, _ map[string]string) { delete(meta, goldenPool+testGolden+"-state") },
		"no record": func(meta, _ map[string]string) {
			meta[goldenPool+testGolden+"-state"] = `{"billet.golden.size":"70001","billet.golden.deployment":"dep-1"}`
		},
		"no size": func(meta, _ map[string]string) {
			meta[goldenPool+testGolden+"-memory"] = `{"billet.golden.deployment":"dep-1"}`
		},
		"a memory image of another size": func(_, sizes map[string]string) {
			sizes[goldenPool+testGolden+"-memory"] = `{"size":8192}`
		},
	} {
		if _, _, _, _, err := goldenFakeClient(t, sharedTables(edit)).SharedGolden(t.Context(),
			testBuilder); !errors.Is(err, ErrNoSuchGolden) {
			t.Errorf("SharedGolden with %s = %v, want ErrNoSuchGolden", name, err)
		}
	}

	split := sharedTables(func(meta, _ map[string]string) {
		meta[goldenPool+testGolden+"-memory"] = `{"billet.golden.size":"4096","billet.golden.deployment":"dep-2"}`
	})

	if _, _, _, _, err := goldenFakeClient(t, split).SharedGolden(t.Context(), testBuilder); err == nil ||
		errors.Is(err, ErrNoSuchGolden) {
		t.Errorf("SharedGolden of files naming two deployments = %v, want a refusal", err)
	}
}

// A FETCH STREAMS EACH FILE OUT, HELD TO ITS SIZE AS IT ARRIVES: a byte past it, or
// fewer than it, is refused; a share that is not there is told apart.
func TestAGoldensFilesAreFetchedHeldToTheirSize(t *testing.T) {
	t.Parallel()

	shares := map[string]string{
		goldenPool + testGolden + "-state":  strings.Repeat("s", 70001),
		goldenPool + testGolden + "-memory": strings.Repeat("m", 4096),
	}

	f := newGoldenFake()
	c, _ := goldenStreamClient(t, f, shares)

	var state, memory bytes.Buffer

	if err := c.FetchGoldenFiles(t.Context(), testBuilder, &state, &memory, 70001, 4096); err != nil {
		t.Fatalf("FetchGoldenFiles: %v", err)
	}

	if state.String() != shares[goldenPool+testGolden+"-state"] ||
		memory.String() != shares[goldenPool+testGolden+"-memory"] {
		t.Errorf("the fetch wrote %d and %d bytes, want the shares", state.Len(), memory.Len())
	}

	// THE RAW ARGUMENTS, since dropFlags takes rbd's "-" (its standard output) for a
	// flag.
	if len(f.calls) != 2 ||
		!slices.Equal(f.calls[0][len(f.calls[0])-3:], []string{"export", goldenPool + testGolden + "-state", "-"}) ||
		!slices.Equal(f.calls[1][len(f.calls[1])-3:], []string{"export", goldenPool + testGolden + "-memory", "-"}) {
		t.Errorf("the fetch exported %v", f.calls)
	}

	for name, tc := range map[string]struct{ stateSize, memorySize int64 }{
		"a memory larger than its share recorded": {70001, 4095},
		"a state shorter than its share recorded": {70002, 4096},
		"no size at all": {0, 4096},
	} {
		var state, memory bytes.Buffer

		stream, _ := goldenStreamClient(t, newGoldenFake(), shares)

		err := stream.FetchGoldenFiles(t.Context(), testBuilder, &state,
			&memory, tc.stateSize, tc.memorySize)
		if err == nil {
			t.Errorf("FetchGoldenFiles with %s succeeded", name)
		}

		// THE CAP'S OWN REASON, though the stand-in, as rbd does, reports only a broken
		// pipe.
		if tc.memorySize == 4095 && !errors.Is(err, errOverBound) {
			t.Errorf("FetchGoldenFiles with %s = %v, want it called larger than its share", name, err)
		}

		if int64(memory.Len()) > tc.memorySize || int64(state.Len()) > tc.stateSize {
			t.Errorf("FetchGoldenFiles with %s wrote %d and %d bytes, past its bounds", name, state.Len(),
				memory.Len())
		}
	}

	var discard bytes.Buffer

	gone, _ := goldenStreamClient(t, newGoldenFake(), map[string]string{})
	if err := gone.FetchGoldenFiles(t.Context(), testBuilder, &discard, &discard, 1, 1); !errors.Is(err,
		ErrNoSuchGolden) {
		t.Errorf("FetchGoldenFiles of a share that is not there = %v, want ErrNoSuchGolden", err)
	}
}

// goldenStreamClient is a goldenFake's client whose streamed commands are recorded as
// calls: an export ("-" last) writes the share named by the image through the writer it
// is given and, as rbd does, reports a broken pipe rather than the writer's own reason
// when a write fails; an import ("-" before the image) reads its standard input whole
// into the map it answers, by image.
func goldenStreamClient(t *testing.T, f *goldenFake, shares map[string]string) (*Client, map[string]string) {
	t.Helper()

	imported := map[string]string{}
	c := goldenFakeClient(t, f)
	c.stream = func(ctx context.Context, _ string, args []string, in io.Reader, out io.Writer) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		f.calls = append(f.calls, args)

		if args[len(args)-1] != "-" {
			body, err := io.ReadAll(in)
			if err != nil {
				return err
			}

			imported[args[len(args)-1]] = string(body)

			return nil
		}

		image := args[len(args)-2]

		content, ok := shares[image]
		if !ok {
			return absent(image)
		}

		// IN CHUNKS, as rbd writes, so a cap refuses partway.
		for content != "" {
			n := min(len(content), 1024)
			if _, err := io.WriteString(out, content[:n]); err != nil {
				return errors.New("signal: broken pipe")
			}

			content = content[n:]
		}

		return nil
	}

	return c, imported
}

// NO SWEEP OF CACHE VOLUMES TAKES A GOLDEN'S IMAGES: the orphan report and the kernel
// mapping sweep act only on a name cacheImageName accepts, and the trash purge only on
// a root disk, a writable volume or a golden's disk a reclaim trashed.
func TestNoCacheSweepTakesAGoldensImages(t *testing.T) {
	t.Parallel()

	for _, name := range []string{testGolden, testGolden + "-state", testGolden + "-memory"} {
		if _, _, ok := cacheImageName(name); ok {
			t.Errorf("cacheImageName accepted the golden image %s", name)
		}
	}

	for name, want := range map[string]bool{
		testGolden: true, testGolden + "-state": false, testGolden + "-memory": false, "golden-app": false,
		"billet-" + testBuilder: false,
	} {
		if got := goldenTrashName(name); got != want {
			t.Errorf("goldenTrashName(%s) = %v, want %v", name, got, want)
		}
	}
}

// THE PURGE TAKES A RECLAIMED GOLDEN'S DISK, and holds one a fork still reads, as it
// holds a retired writer; it never takes a shared file, which is removed and never
// trashed, nor a golden-* name that is no lease's.
func TestThePurgeTakesAReclaimedGoldenOnceNoForkReadsIt(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-golden"] = testGolden
	f.trash["id-held"] = GoldenPrefix + otherBuilder
	f.trash["id-state"] = testGolden + "-state"
	f.trash["id-hand"] = "golden-app"
	f.parents["billet-cache/billet-fork"] = goldenPool + GoldenPrefix + otherBuilder + "@g20261021030405"

	n, err := c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}

	if n != 1 {
		t.Errorf("purged %d, want the one golden no fork reads", n)
	}

	for id, want := range map[string]bool{"id-golden": false, "id-held": true, "id-state": true, "id-hand": true} {
		if _, left := f.trash[id]; left != want {
			t.Errorf("after the purge, %s (%s) left = %v, want %v", id, f.trash[id], left, want)
		}
	}
}

// EVERY SHARE TAKES THE POOL'S SHARE LOCK BEFORE IT LOOKS AT ANYTHING, and lets it go
// after; a share that finds it held waits, rather than replacing what another share is
// finishing.
func TestAShareHoldsThePoolsShareLock(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	c, _ := goldenStreamClient(t, f, nil)

	if err := shareTest(t, c, testBuilder, "dep-1", testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles: %v", err)
	}

	verbs := f.verbs()
	add, read, rm := slices.Index(verbs, "lock add"), slices.Index(verbs, "image-meta list"), slices.Index(verbs,
		"lock rm")

	// FROM ITS FIRST LOOK TO ITS LAST LABEL, the record's.
	if add < 0 || read < add || rm < lastIndex(verbs, "image-meta set") || rm < lastIndex(verbs, "import") {
		t.Fatalf("the share ran %v, want the lock taken, the share done, and the lock let go", verbs)
	}

	// A SHARE THAT FAILS LETS IT GO TOO.
	failing := newGoldenFake()
	failing.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	failingClient, _ := goldenStreamClient(t, failing, nil)
	failingClient.stream = func(context.Context, string, []string, io.Reader, io.Writer) error {
		return errors.New("rbd: (28) No space left on device")
	}

	if err := shareTest(t, failingClient, testBuilder, "dep-1", testRecord); err == nil {
		t.Fatal("a share whose import failed succeeded")
	}

	if got := failing.verbs(); lastIndex(got, "lock rm") < 0 || lastIndex(got, "lock rm") < lastIndex(got, "rm") {
		t.Errorf("a failed share ran %v, want the lock let go last", got)
	}

	if locked := f.wordsOf("lock add")[0][2]; locked != goldenPool+goldenShareLockName {
		t.Errorf("the share locked %s, want the pool's share lock", locked)
	}

	held := newGoldenFake()
	held.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	held.answer["lock add"] = answering("", fmt.Errorf("rbd: lock is already held: %w",
		cacheExitError{code: 16, message: "rbd: lock is already held"}))
	// A HOLDER THAT TOOK IT JUST NOW, whom no breaker could find stale.
	held.answer["lock ls"] = answering(fmt.Sprintf(`[{"id":"billet-import-other-1-0123456789abcdef-%d",`+
		`"locker":"client.2"}]`, time.Now().Unix()), nil)
	heldClient, _ := goldenStreamClient(t, held, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()

	err := heldClient.ShareGoldenFiles(ctx, testBuilder, "dep-1", strings.NewReader(testState),
		int64(len(testState)), strings.NewReader(testMemory), int64(len(testMemory)), testRecord)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a share whose lock another holds = %v, want it to wait until its context ends", err)
	}

	for _, verb := range held.dataVerbs() {
		t.Errorf("a share waiting for the lock ran %s", verb)
	}
}

// lastIndex is the index of the last v in s, or -1.
func lastIndex(s []string, v string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == v {
			return i
		}
	}

	return -1
}

// A NAME NOTHING CAN OPEN IS REMOVED BEFORE A SHARE IMPORTS INTO IT, and before a
// reclaim whose disk proves the golden ours lets that disk go: a removal cut short
// leaves the name, its data and no header, and only `rbd rm` finishes it.
func TestANameNothingCanOpenIsFinishedBeforeAShareOrAReclaim(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	c, _ := goldenStreamClient(t, f, nil)

	if err := shareTest(t, c, testBuilder, "dep-1", testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles: %v", err)
	}

	verbs := f.dataVerbs()
	for _, suffix := range []string{"-state", "-memory"} {
		image := goldenPool + testGolden + suffix

		rm := slices.IndexFunc(f.calls, func(call []string) bool {
			return slices.Contains(call, "rm") &&
				slices.Contains(call, image)
		})
		imp := slices.IndexFunc(f.calls, func(call []string) bool {
			return slices.Contains(call, "import") &&
				slices.Contains(call, image)
		})

		if rm < 0 || imp < 0 || rm > imp {
			t.Errorf("the share ran %v, want %s removed before its import", verbs, image)
		}
	}

	reclaim := newGoldenFake()
	reclaim.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})
	reclaim.answer["snap ls"] = answering(`[]`, nil)

	if err := goldenFakeClient(t, reclaim).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err != nil {
		t.Fatalf("ReclaimGolden: %v", err)
	}

	got := reclaim.dataVerbs()
	if rms := reclaim.wordsOf("rm"); len(rms) != 2 || lastIndex(got, "rm") > slices.Index(got, "trash mv") {
		t.Errorf("the reclaim ran %v, want both shared names removed before the disk is trashed", got)
	}
}

// A GOLDEN STILL OPEN IS NOT RECLAIMED: its builder maps the disk while the build runs,
// and could publish it again under its name; one whose watchers rbd cannot name is
// could-not-tell, and refused alike. Nothing is removed.
func TestAGoldenStillOpenIsNotReclaimed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status, ls func([]string) ([]byte, error)
		// open says the refusal is ErrGoldenOpen, and said the clause it carries.
		open bool
		said string
	}{
		"watched": {
			status: answering(`{"watchers":[{"address":"192.168.1.126:0/1","client":4127,"cookie":1}]}`, nil),
			open:   true, said: `client.4127 at "192.168.1.126:0/1"`,
		},
		"whose watchers cannot be read": {
			status: func([]string) ([]byte, error) { return nil, errors.New("rbd: (110) timed out") },
			said:   "could not tell",
		},
		"whose answer names no watchers": {status: answering(`{}`, nil), said: "did not name the watchers"},
		"whose builder's root disk is back in the pool": {
			ls: answering(`["billet-`+testBuilder+`"]`, nil), open: true, said: "billet-" + testBuilder,
		},
		"whose builder's root disk cannot be asked about": {
			ls:   func([]string) ([]byte, error) { return nil, errors.New("rbd: (110) timed out") },
			said: "could not tell whether the builder's root disk",
		},
	} {
		f := newGoldenFake()
		f.answer["image-meta list"] = byImage(map[string]string{goldenPool + testGolden: ourDisk})

		if tc.status != nil {
			f.answer["status"] = tc.status
		}

		if tc.ls != nil {
			f.answer["ls"] = tc.ls
		}

		err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, "dep-1")
		if err == nil || errors.Is(err, ErrGoldenOpen) != tc.open || !strings.Contains(err.Error(), tc.said) {
			t.Errorf("ReclaimGolden of a golden %s = %v, want open %t and %q", name, err, tc.open, tc.said)
		}

		// THE NAME IS RETIRED BEFORE THE BUILDER IS LOOKED FOR, and nothing removed
		// after.
		retires := strings.Contains(name, "builder's root disk")

		for _, verb := range f.dataVerbs() {
			if verb != "image-meta list" && verb != "status" && verb != "ls" && (!retires || verb != "image-meta set") {
				t.Errorf("a refused reclaim of a golden %s ran %s", name, verb)
			}
		}
	}
}

// A GOLDEN'S DISK THAT CANNOT BE OPENED BUT IS STILL LISTED IS NOT GONE: rbd answers
// ENOENT alike for one it cannot open and for none, so the listing reports it as
// unreadable, without failing every other golden's, and the reclaim refuses it as
// could-not-tell rather than reclaim nothing.
func TestAGoldenThatCannotBeOpenedButIsListedIsNotGone(t *testing.T) {
	t.Parallel()

	stuck := newGoldenFake()
	stuck.answer["ls"] = answering(fmt.Sprintf(`[%q]`, testGolden), nil)
	stuck.answer["image-meta list"] = byImage(map[string]string{})

	goldens, err := goldenFakeClient(t, stuck).ListGoldens(t.Context())
	if err != nil || len(goldens) != 1 || goldens[0].Read || !goldens[0].Disk ||
		goldens[0].Meta != nil {
		t.Errorf("ListGoldens of a listed golden that cannot be opened = %+v, %v, want it listed as unreadable",
			goldens, err)
	}

	// A LISTING THAT CANNOT BE READ AGAIN STILL FAILS THE WHOLE: could-not-tell is not
	// unreadable.
	failing := newGoldenFake()
	lists := 0
	failing.answer["ls"] = func([]string) ([]byte, error) {
		lists++
		if lists > 1 {
			return nil, errors.New("rbd: (110) timed out")
		}

		return fmt.Appendf(nil, `[%q]`, testGolden), nil
	}
	failing.answer["image-meta list"] = byImage(map[string]string{})

	if _, err := goldenFakeClient(t, failing).ListGoldens(t.Context()); err == nil {
		t.Error("ListGoldens whose proof of a vanished golden could not be read succeeded")
	}

	reclaim := newGoldenFake()
	reclaim.answer["ls"] = answering(fmt.Sprintf(`[%q]`, testGolden), nil)
	reclaim.answer["image-meta list"] = byImage(map[string]string{})

	if err := goldenFakeClient(t, reclaim).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err == nil ||
		!strings.Contains(err.Error(), "cannot be opened") {
		t.Errorf("ReclaimGolden of a listed golden that cannot be opened = %v, want it refused", err)
	}

	for _, verb := range reclaim.dataVerbs() {
		if verb != "image-meta list" && verb != "ls" {
			t.Errorf("a refused reclaim of a golden that cannot be opened ran %s", verb)
		}
	}
}

// WITH THE DISK GONE, A SHARED FILE THAT WILL NOT OPEN BUT IS STILL LISTED IS NEITHER
// REMOVED NOR TAKEN FOR GONE: its owner cannot be read and no disk proves it ours, so
// the reclaim refuses, and the listing reports it unreadable rather than fail.
func TestASharedFileThatCannotBeOpenedWithoutItsDiskIsLeft(t *testing.T) {
	t.Parallel()

	state := GoldenPrefix + testBuilder + "-state"
	listing := answering(fmt.Sprintf(`[%q]`, state), nil)

	reclaim := newGoldenFake()
	reclaim.answer["ls"] = listing
	reclaim.answer["image-meta list"] = byImage(map[string]string{})

	if err := goldenFakeClient(t, reclaim).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err == nil ||
		!strings.Contains(err.Error(), "cannot be opened") {
		t.Errorf("ReclaimGolden beside a shared file that cannot be opened = %v, want it refused", err)
	}

	if rm := reclaim.wordsOf("rm"); len(rm) != 0 {
		t.Errorf("the reclaim removed %v without proof whose they were", rm)
	}

	list := newGoldenFake()
	list.answer["ls"] = listing
	list.answer["image-meta list"] = byImage(map[string]string{})

	goldens, err := goldenFakeClient(t, list).ListGoldens(t.Context())
	if err != nil || len(goldens) != 1 || goldens[0].Read || goldens[0].Disk || goldens[0].Meta != nil {
		t.Errorf("ListGoldens beside a shared file that cannot be opened = %+v, %v, want it unreadable",
			goldens, err)
	}
}

// A ROOT DISK'S STORE IS ASKED OF THE CLUSTER AT EVERY LAUNCH AND EVERY TEARDOWN (#1285): a
// configuration replaced under a running process sends every command to the cluster it names,
// so a launch records, and a teardown judges, the cluster it is asking now.
func TestARootDisksStoreIsAskedOfTheClusterEachTime(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["fsid"] = answering("", errors.New("ceph: timed out"))
	c := goldenFakeClient(t, f)

	if _, err := c.RootStoreID(t.Context()); err == nil {
		t.Fatal("a store whose fsid could not be read was named")
	}

	const (
		a = "ceph:56ce464e-972e-11f1-8000-7cc255e29d6d/billet-cache"
		b = "ceph:11111111-972e-11f1-8000-7cc255e29d6d/billet-cache"
	)

	f.answer["fsid"] = answering("56ce464e-972e-11f1-8000-7cc255e29d6d\n", nil)

	if got, err := c.RootStoreID(t.Context()); err != nil || got != a {
		t.Fatalf("RootStoreID = %q, %v, want %s", got, err, a)
	}

	// THE CLUSTER ANSWERS ANOTHER NOW: a launch records it, and a teardown sees it.
	f.answer["fsid"] = answering("11111111-972e-11f1-8000-7cc255e29d6d\n", nil)

	if got, err := c.RootStoreID(t.Context()); err != nil || got != b {
		t.Fatalf("RootStoreID after the cluster changed = %q, %v, want %s", got, err, b)
	}

	if err := c.RootStoreHolds(t.Context(), "billet-0123456789abcdef", a); err == nil {
		t.Fatal("a teardown held in a store the cluster no longer is")
	}

	if err := c.RootStoreHolds(t.Context(), "billet-0123456789abcdef", b); err != nil {
		t.Fatalf("a teardown in the store the cluster is did not hold: %v", err)
	}

	// AND AGAIN WITH NO LAUNCH BETWEEN: a teardown asks the cluster itself.
	f.answer["fsid"] = answering("56ce464e-972e-11f1-8000-7cc255e29d6d\n", nil)

	if err := c.RootStoreHolds(t.Context(), "billet-0123456789abcdef", b); err == nil {
		t.Fatal("a teardown held on the answer a launch was given, not the cluster's now")
	}
}
