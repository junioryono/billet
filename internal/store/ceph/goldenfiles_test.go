package ceph

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goldenFake answers rbd and ceph by verb, each verb's answer a function of the
// invocation's words, and records every invocation and the binary it ran.
type goldenFake struct {
	calls  [][]string
	bins   []string
	answer map[string]func(words []string) ([]byte, error)
}

func newGoldenFake() *goldenFake {
	return &goldenFake{answer: map[string]func([]string) ([]byte, error){}}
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
	if len(words) >= 2 && slices.Contains([]string{"snap", "image-meta", "trash", "device"}, words[0]) {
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
	f.answer["ls"] = answering(fmt.Sprintf(`[%q,%q,%q,%q,%q,%q,%q,%q]`, "billet-abc", testGolden,
		testGolden+"-state", testGolden+"-memory", "golden-app", GoldenPrefix+otherBuilder,
		GoldenPrefix+thirdBuilder+"-state", GoldenPrefix+strings.Repeat("a", 32)), nil)
	f.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden: `{"billet.golden.deployment":"dep-1","billet.golden.snapshot":"gold-1",` +
			`"billet.golden.builder":"` + testBuilder + `","something.else":"x"}`,
		goldenPool + GoldenPrefix + otherBuilder: ``,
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
			Builder: testBuilder, Disk: true, Shared: true,
			Meta:        map[string]string{"deployment": "dep-1", "snapshot": "gold-1", "builder": testBuilder},
			Generations: []string{"g20261021030405"}, Children: []string{"billet-cache/billet-fork"},
		},
		// A DISK THAT VANISHED between the listing and its reading: aaaa… was listed
		// and the table answers absent for it.
		{Builder: strings.Repeat("a", 32)},
		{Builder: thirdBuilder},
	}

	if len(goldens) != len(want) {
		t.Fatalf("ListGoldens = %+v, want %+v", goldens, want)
	}

	for i := range want {
		g, w := goldens[i], want[i]
		if g.Builder != w.Builder || g.Disk != w.Disk || g.Shared != w.Shared ||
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

// A RECLAIM REMOVES EVERY GENERATION, THEN MOVES THE DISK TO THE TRASH, THEN REMOVES
// THE SHARED FILES, and never asks `rbd rm` of the disk, which a clone of a removed
// generation makes it refuse (measured, exit 39).
func TestAReclaimRemovesTheGenerationsThenTrashesTheDiskThenItsFiles(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden:            `{"billet.golden.deployment":"dep-1"}`,
		goldenPool + testGolden + "-state": `{"billet.golden.deployment":"dep-1"}`,
	})
	f.answer["snap ls"] = answering(`[{"name":"g20261021030405"},{"name":"g20261022030405"}]`, nil)

	if err := goldenFakeClient(t, f).ReclaimGolden(t.Context(), testBuilder, "dep-1"); err != nil {
		t.Fatalf("ReclaimGolden: %v", err)
	}

	want := []string{"image-meta list", "snap ls", "snap rm", "snap rm", "trash mv", "image-meta list", "rm",
		"image-meta list"}
	if got := f.verbs(); !slices.Equal(got, want) {
		t.Fatalf("the reclaim ran %v, want %v", got, want)
	}

	removed := f.wordsOf("snap rm")
	if removed[0][2] != goldenPool+testGolden+"@g20261021030405" || removed[1][2] != goldenPool+testGolden+"@g20261022030405" {
		t.Errorf("the reclaim removed the generations %v", removed)
	}

	if trashed := f.wordsOf("trash mv"); trashed[0][2] != goldenPool+testGolden {
		t.Errorf("the reclaim trashed %v, want the golden's disk", trashed)
	}

	if rm := f.wordsOf("rm"); len(rm) != 1 || rm[0][1] != goldenPool+testGolden+"-state" {
		t.Errorf("the reclaim removed %v, want only the shared state", rm)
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

		for _, verb := range f.verbs() {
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

// goldenFiles writes a state and a memory file a share reads.
func goldenFiles(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	state, memory := filepath.Join(dir, "snapshot.state"), filepath.Join(dir, "snapshot.mem")

	if err := os.WriteFile(state, []byte(strings.Repeat("s", 70001)), 0o444); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(memory, []byte(strings.Repeat("m", 4096)), 0o444); err != nil {
		t.Fatal(err)
	}

	return state, memory
}

var testRecord = []byte("{\"format\": 4}\n")

// A SHARE IMPORTS EACH FILE, THEN LABELS IT, THE RECORD LAST: an interrupted share is
// one whose record was never written, which a fetch takes for no share at all.
func TestAGoldensFilesAreSharedWithTheRecordLast(t *testing.T) {
	t.Parallel()

	state, memory := goldenFiles(t)

	f := newGoldenFake()
	f.answer["image-meta list"] = byImage(map[string]string{})

	if err := goldenFakeClient(t, f).ShareGoldenFiles(t.Context(), testBuilder, "dep-1", state, memory,
		testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles: %v", err)
	}

	imports := f.wordsOf("import")
	if len(imports) != 2 || !slices.Equal(imports[0][1:], []string{state, goldenPool + testGolden + "-state"}) ||
		!slices.Equal(imports[1][1:], []string{memory, goldenPool + testGolden + "-memory"}) {
		t.Errorf("the share imported %v", imports)
	}

	var labels []string
	for _, words := range f.wordsOf("image-meta set") {
		labels = append(labels, words[2]+" "+words[3]+"="+words[4])
	}

	want := []string{
		goldenPool + testGolden + "-state billet.golden.size=70001",
		goldenPool + testGolden + "-state billet.golden.deployment=dep-1",
		goldenPool + testGolden + "-state billet.golden.record=" + base64.StdEncoding.EncodeToString(testRecord),
		goldenPool + testGolden + "-memory billet.golden.size=4096",
		goldenPool + testGolden + "-memory billet.golden.deployment=dep-1",
	}
	if !slices.Equal(labels, want) {
		t.Errorf("the share labelled %v, want %v", labels, want)
	}

	for _, call := range f.calls {
		if words := dropFlags(call); words[0] == "import" &&
			!strings.Contains(strings.Join(call, " "), "--image-feature "+cacheImageFeatures) {
			t.Errorf("%v imports without the object map a deletion needs", call)
		}
	}
}

// A SHARE ALREADY WHOLE IS LEFT AS IT IS, and one partly there, or of other bytes, is
// removed and shared again.
func TestASharedGoldenIsSharedOnceAndAPartialOneAgain(t *testing.T) {
	t.Parallel()

	state, memory := goldenFiles(t)
	record := base64.StdEncoding.EncodeToString(testRecord)

	whole := newGoldenFake()
	whole.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden + "-state": `{"billet.golden.size":"70001","billet.golden.deployment":"dep-1",` +
			`"billet.golden.record":"` + record + `"}`,
		goldenPool + testGolden + "-memory": `{"billet.golden.size":"4096","billet.golden.deployment":"dep-1"}`,
	})

	if err := goldenFakeClient(t, whole).ShareGoldenFiles(t.Context(), testBuilder, "dep-1", state, memory,
		testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles of a whole share: %v", err)
	}

	if got := whole.verbs(); !slices.Equal(got, []string{"image-meta list", "image-meta list"}) {
		t.Errorf("a whole share ran %v, want only its two readings", got)
	}

	partial := newGoldenFake()
	partial.answer["image-meta list"] = byImage(map[string]string{
		goldenPool + testGolden + "-state":  `{"billet.golden.size":"70001"}`,
		goldenPool + testGolden + "-memory": `{"billet.golden.size":"4096","billet.golden.deployment":"dep-1"}`,
	})

	if err := goldenFakeClient(t, partial).ShareGoldenFiles(t.Context(), testBuilder, "dep-1", state, memory,
		testRecord); err != nil {
		t.Fatalf("ShareGoldenFiles of a partial share: %v", err)
	}

	if rm := partial.wordsOf("rm"); len(rm) != 1 || rm[0][1] != goldenPool+testGolden+"-state" {
		t.Errorf("a partial share removed %v, want the state that has no record", rm)
	}

	if imports := partial.wordsOf("import"); len(imports) != 1 || imports[0][2] != goldenPool+testGolden+"-state" {
		t.Errorf("a partial share imported %v, want the state again", imports)
	}

	for name, share := range map[string]func(*Client) error{
		"no builder": func(c *Client) error {
			return c.ShareGoldenFiles(t.Context(), "golden-app", "dep-1", state, memory, testRecord)
		},
		"no deployment": func(c *Client) error {
			return c.ShareGoldenFiles(t.Context(), testBuilder, "", state, memory, testRecord)
		},
		"no record": func(c *Client) error {
			return c.ShareGoldenFiles(t.Context(), testBuilder, "dep-1", state, memory, nil)
		},
		"a record too large": func(c *Client) error {
			return c.ShareGoldenFiles(t.Context(), testBuilder, "dep-1", state, memory,
				make([]byte, maxSharedRecord+1))
		},
	} {
		f := newGoldenFake()
		if err := share(goldenFakeClient(t, f)); err == nil || len(f.calls) != 0 {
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

// A FETCH EXPORTS EACH FILE TO WHERE BILLET CHOSE, and a share that is not there is
// told apart.
func TestAGoldensFilesAreFetchedToWhereBilletChose(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()

	if err := goldenFakeClient(t, f).FetchGoldenFiles(t.Context(), testBuilder, "/srv/s/.staging-1/snapshot.state",
		"/srv/s/.staging-1/snapshot.mem"); err != nil {
		t.Fatalf("FetchGoldenFiles: %v", err)
	}

	exports := f.wordsOf("export")
	if len(exports) != 2 ||
		!slices.Equal(exports[0][1:], []string{goldenPool + testGolden + "-state", "/srv/s/.staging-1/snapshot.state"}) ||
		!slices.Equal(exports[1][1:], []string{goldenPool + testGolden + "-memory", "/srv/s/.staging-1/snapshot.mem"}) {
		t.Errorf("the fetch exported %v", exports)
	}

	gone := newGoldenFake()
	gone.answer["export"] = answering("", absent(goldenPool+testGolden+"-state"))

	if err := goldenFakeClient(t, gone).FetchGoldenFiles(t.Context(), testBuilder, "/srv/s/a", "/srv/s/b"); !errors.Is(err, ErrNoSuchGolden) {
		t.Errorf("FetchGoldenFiles of a share that is not there = %v, want ErrNoSuchGolden", err)
	}

	for _, dst := range []string{"relative/snapshot.state", "/srv/s/-state"} {
		refused := newGoldenFake()
		if err := goldenFakeClient(t, refused).FetchGoldenFiles(t.Context(), testBuilder, dst, "/srv/s/b"); err == nil ||
			len(refused.calls) != 0 {
			t.Errorf("FetchGoldenFiles to %q = %v, ran %v", dst, err, refused.calls)
		}
	}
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
