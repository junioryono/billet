package ceph

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func gens(names ...string) []Generation {
	out := make([]Generation, 0, len(names))

	for _, name := range names {
		if gen, ok := ParseGeneration(name); ok {
			out = append(out, gen)
		}
	}

	return out
}

func kept(plan []Reapable) map[string]string {
	out := map[string]string{}

	for _, item := range plan {
		if item.Reason != "" {
			out[item.Generation.Name] = item.Reason
		}
	}

	return out
}

func doomed(plan []Reapable) []string {
	var out []string

	for _, item := range plan {
		if item.Reason == "" {
			out = append(out, item.Generation.Name)
		}
	}

	return out
}

// WHAT @verified RESOLVES TO IS NEVER REMOVED.
//
// This is the one that turns a disk-space chore into an outage: reaping the newest
// verified generation strands every tier that names `@verified`, and they name it
// precisely so that nobody has to think about generations. The fleet would stop
// being able to launch at all.
func TestTheGenerationVerifiedMostRecentlySurvives(t *testing.T) {
	t.Parallel()

	all := gens("g20260101000000", "g20260601000000", "g20260814145813")
	verified := map[string]bool{"g20260814145813": true}

	plan := PlanReap(all, verified, map[string]string{}, Retention{Keep: 1})

	if _, ok := kept(plan)["g20260814145813"]; !ok {
		t.Fatal("the generation @verified resolves to was reaped, which strands every tier " +
			"that names it")
	}
}

// AND A TIER'S PINNED GENERATION SURVIVES WHETHER OR NOT IT WAS EVER VERIFIED.
//
// Somebody chose it. Whether billet has a verification record for it is not the
// question — a config saying `@g2026…` expects that image to be there, and the
// choice outranks a retention policy that never heard about it.
func TestAPinnedGenerationSurvivesEvenUnverified(t *testing.T) {
	t.Parallel()

	all := gens("g20260101000000", "g20260601000000", "g20260814145813")
	verified := map[string]bool{"g20260814145813": true}

	plan := PlanReap(all, verified, map[string]string{}, Retention{
		Keep:   1,
		Pinned: []string{"ubuntu-2404-x64@g20260101000000"},
	})

	if _, ok := kept(plan)["g20260101000000"]; !ok {
		t.Error("a generation a tier pins was reaped, so that tier can no longer launch")
	}
}

// ROLLBACK DEPTH IS A COUNT OF VERIFIED GENERATIONS, not of all of them.
//
// The reason to keep more than the current one is that the newest may turn out bad
// AFTER it has been promoted, and unpromote has to have somewhere to land. An
// unverified generation is not somewhere to land — it was never proved to boot — so
// keeping three of those would leave nothing to roll back to while looking like it
// had.
func TestRollbackDepthCountsOnlyVerifiedGenerations(t *testing.T) {
	t.Parallel()

	all := gens(
		"g20260814145813", // verified, newest
		"g20260813000000", // not verified
		"g20260812000000", // verified
		"g20260811000000", // not verified
		"g20260810000000", // verified
		"g20260809000000", // verified, oldest verified
	)
	verified := map[string]bool{
		"g20260814145813": true,
		"g20260812000000": true,
		"g20260810000000": true,
		"g20260809000000": true,
	}

	plan := PlanReap(all, verified, map[string]string{}, Retention{Keep: 3})

	survived := kept(plan)
	for _, want := range []string{"g20260814145813", "g20260812000000", "g20260810000000"} {
		if _, ok := survived[want]; !ok {
			t.Errorf("%s should have been kept as one of the three newest verified", want)
		}
	}

	if _, ok := survived["g20260809000000"]; ok {
		t.Error("a fourth verified generation was kept against Keep: 3")
	}

	// AND THE UNVERIFIED ONES GO, which is the bulk of what accumulates: every week
	// publishes one, and only the ones that passed are ever worth keeping.
	for _, want := range []string{"g20260813000000", "g20260811000000"} {
		if _, ok := survived[want]; ok {
			t.Errorf("%s was never verified and was kept anyway", want)
		}
	}
}

// THE PLAN IS ORDERED NEWEST FIRST AND KEEPS BY BUILD TIME, not by the order the
// cluster happened to list them.
func TestRetentionIsByBuildTimeNotListOrder(t *testing.T) {
	t.Parallel()

	// Deliberately shuffled: the newest is in the middle.
	all := gens("g20260101000000", "g20260814145813", "g20260601000000")
	verified := map[string]bool{
		"g20260101000000": true,
		"g20260814145813": true,
		"g20260601000000": true,
	}

	plan := PlanReap(all, verified, map[string]string{}, Retention{Keep: 1})

	if _, ok := kept(plan)["g20260814145813"]; !ok {
		t.Error("the newest verified generation was not the one kept")
	}

	if got := doomed(plan); len(got) != 2 {
		t.Errorf("kept %d generations against Keep: 1", len(all)-len(got))
	}
}

// ROLLING FLEETS NEED ONE ROLLBACK CHAIN PER GUEST CONTRACT.
//
// Publishing a generation for a new binary must not make the last generation an
// older binary can boot eligible for collection. Both binaries may be running
// during an ordinary host-by-host upgrade.
func TestRetentionKeepsVerifiedGenerationsPerGuestContract(t *testing.T) {
	t.Parallel()

	all := gens(
		"g20260814145813", // contract 7, newest overall
		"g20260813000000", // contract 6, newest that old nodes can boot
		"g20260812000000", // contract 7 rollback
		"g20260811000000", // contract 6 rollback
	)
	verified := map[string]bool{
		"g20260814145813": true,
		"g20260813000000": true,
		"g20260812000000": true,
		"g20260811000000": true,
	}
	contracts := map[string]string{
		"g20260814145813": "7",
		"g20260813000000": "6",
		"g20260812000000": "7",
		"g20260811000000": "6",
	}

	plan := PlanReap(all, verified, contracts, Retention{Keep: 1})
	survived := kept(plan)

	for _, want := range []string{"g20260814145813", "g20260813000000"} {
		if _, ok := survived[want]; !ok {
			t.Errorf("%s is the newest verified generation for its guest contract and was reaped", want)
		}
	}
	for _, want := range []string{"g20260812000000", "g20260811000000"} {
		if _, ok := survived[want]; ok {
			t.Errorf("%s exceeded the per-contract Keep: 1 retention", want)
		}
	}
}

func TestReapableRemembersWhetherVerificationExistedAtPlanTime(t *testing.T) {
	t.Parallel()

	gen := gens("g20260814145813")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{gen.Name: true},
		map[string]string{gen.Name: "6"}, Retention{Keep: 0})

	if len(plan) != 1 || !plan[0].Verified || plan[0].Reason != "" {
		t.Fatalf("plan = %#v, want a deliberately expired verified generation", plan)
	}
}

// NOTHING IS REAPED WHEN NOTHING HAS BEEN VERIFIED.
//
// A fleet whose recent generations all failed verification is already in trouble;
// removing the only images it has would turn that into having nothing to boot at
// all. Keep is a count of verified generations, so zero verified means zero kept by
// that rule — and this asserts the pinned ones still hold the line.
func TestAnUnverifiedImageStillKeepsWhatIsPinned(t *testing.T) {
	t.Parallel()

	all := gens("g20260101000000", "g20260814145813")

	plan := PlanReap(all, map[string]bool{}, map[string]string{}, Retention{
		Keep:   3,
		Pinned: []string{"ubuntu-2404-x64@g20260814145813"},
	})

	if _, ok := kept(plan)["g20260814145813"]; !ok {
		t.Error("the pinned generation was reaped from an image with no verifications")
	}
}

// AND `@verified` IS NOT A GENERATION TO PIN.
//
// A tier naming `@verified` pins nothing — that is the point of it — so treating the
// word as a generation name would add a phantom entry that protects nothing and
// reads as though it did.
func TestTheVerifiedAliasIsNotTreatedAsAPin(t *testing.T) {
	t.Parallel()

	all := gens("g20260814145813")

	plan := PlanReap(all, map[string]bool{}, map[string]string{}, Retention{
		Keep:   0,
		Pinned: []string{"ubuntu-2404-x64@" + Verified},
	})

	if got := doomed(plan); len(got) != 1 {
		t.Errorf("`@%s` was treated as a pinned generation: %v", Verified, kept(plan))
	}
}

// EVERY KEY GOES WITH THE GENERATION, not just the two that existed when this loop
// was written.
//
// KernelKey was added later and the cleanup was not updated, so a reaped
// generation left its kernel pairing behind -- and the kernel reaper reads exactly
// those keys to decide what is still needed. A dead generation's key would keep
// its kernel alive forever, which is the opposite of what reaping is for.
func TestReapRemovesEveryMetadataKeyOfTheGenerationsItRemoves(t *testing.T) {
	f := &importFake{snapshots: []string{"g20260814072427"}}

	plan := []Reapable{{Generation: Generation{Name: "g20260814072427"}}}

	if _, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{}); err != nil {
		t.Fatalf("reap: %v", err)
	}

	for _, key := range []string{VerifiedKey, RunnerVersionKey, KernelKey, GuestContractKey, ArchKey} {
		want := key + ".g20260814072427"

		if !f.ranWith("image-meta", "remove", want) {
			t.Errorf("the reap left %s behind; the kernel reaper reads these keys to decide "+
				"what is still needed, so a dead generation's key keeps its kernel alive "+
				"forever", want)
		}
	}
}

func TestReapRecomputesEveryContractBucketUnderThePublishLock(t *testing.T) {
	all := gens("g20260815000000", "g20260814000000", "g20260813000000")
	verified := map[string]bool{
		"g20260815000000": true,
		"g20260814000000": true,
		"g20260813000000": true,
	}
	contracts := map[string]string{
		"g20260815000000": "7",
		"g20260814000000": "6",
		"g20260813000000": "7",
	}
	retention := Retention{Keep: 1}
	plan := PlanReap(all, verified, contracts, retention)

	// The newest generation moves from contract 7 to 6 after the preview. The
	// oldest generation's own metadata did not change, but it is now the only
	// verified contract-7 rollback and must survive the locked replan.
	f := &importFake{
		snapshots: []string{"g20260815000000", "g20260814000000", "g20260813000000"},
		metadata: strings.Join([]string{
			VerifiedKey + ".g20260815000000  now",
			VerifiedKey + ".g20260814000000  now",
			VerifiedKey + ".g20260813000000  now",
			GuestContractKey + ".g20260815000000  6",
			GuestContractKey + ".g20260814000000  6",
			GuestContractKey + ".g20260813000000  7",
		}, "\n"),
	}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, retention)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if slices.Contains(removed, "g20260813000000") {
		t.Fatalf("removed the last contract-7 generation after another generation changed buckets: %v", removed)
	}
}

func TestReapPreservesAGenerationVerifiedAfterThePreview(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{
		snapshots: []string{gen.Name},
		metadata: VerifiedKey + "." + gen.Name + "  now\n" +
			GuestContractKey + "." + gen.Name + "  7",
	}

	removed, err := importClient(t, f).Reap(
		t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed a generation verified after the preview: %v", removed)
	}
}

// A GENERATION A GOLDEN CLONED AFTER THE PREVIEW IS KEPT TOO: the goldens are read
// again under the lock, as everything else the plan rests on is.
func TestReapPreservesAGenerationAGoldenClonedAfterThePreview(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{
		snapshots: []string{gen.Name},
		children: map[string]string{
			"billet-images/ubuntu-2404-x64@" + gen.Name: `[{"pool":"billet-cache","pool_namespace":"",` +
				`"image":"golden-0123456789abcdef0123456789abcdef"}]`,
		},
	}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(removed) != 0 {
		t.Fatalf("removed a generation a golden is cloned from: %v", removed)
	}
}

func TestReapPreservesAContractBackfilledAfterThePreview(t *testing.T) {
	gen := gens("g20260815000000")[0]
	verified := map[string]bool{gen.Name: true}
	plan := PlanReap([]Generation{gen}, verified, map[string]string{}, Retention{Keep: 0})
	f := &importFake{
		snapshots: []string{gen.Name},
		metadata: VerifiedKey + "." + gen.Name + "  earlier\n" +
			GuestContractKey + "." + gen.Name + "  7",
	}

	removed, err := importClient(t, f).Reap(
		t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed a generation whose contract was backfilled after the preview: %v", removed)
	}
}

func TestReapStillRemovesAnUnchangedVerifiedGenerationShownAsDoomed(t *testing.T) {
	gen := gens("g20260815000000")[0]
	verified := map[string]bool{gen.Name: true}
	contracts := map[string]string{gen.Name: "7"}
	plan := PlanReap([]Generation{gen}, verified, contracts, Retention{Keep: 0})
	f := &importFake{
		snapshots: []string{gen.Name},
		metadata: VerifiedKey + "." + gen.Name + "  unchanged\n" +
			GuestContractKey + "." + gen.Name + "  7",
	}

	removed, err := importClient(t, f).Reap(
		t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if !slices.Equal(removed, []string{gen.Name}) {
		t.Fatalf("removed = %v, want the unchanged generation shown in the preview", removed)
	}
}

// A GENERATION A GOLDEN IS STILL CLONED FROM IS KEPT, however old and unverified:
// the golden resolves its kernel through that generation's pairing, which a reap
// removes, and could never be restored again.
func TestAGenerationAGoldenClonesIsKept(t *testing.T) {
	t.Parallel()

	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	all := []Generation{
		{Name: "g20261101000000", Built: built},
		{Name: "g20261102000000", Built: built.Add(24 * time.Hour)},
	}

	plan := PlanReap(all, map[string]bool{}, map[string]string{}, Retention{Keep: 1,
		Goldens: []string{"g20261101000000"}})

	reasons := map[string]string{}
	for _, item := range plan {
		reasons[item.Generation.Name] = item.Reason
	}

	if reasons["g20261101000000"] != "a golden is cloned from it" {
		t.Errorf("the golden's generation was planned %q, want it kept for the golden", reasons["g20261101000000"])
	}

	if reasons["g20261102000000"] != "" {
		t.Errorf("an unverified generation no golden clones was kept: %q", reasons["g20261102000000"])
	}

	// A VERIFIED ONE A GOLDEN ALSO CLONES IS KEPT AS VERIFIED, and counted as such: the
	// golden's reason only keeps what would otherwise go.
	verified := PlanReap(all, map[string]bool{"g20261102000000": true}, map[string]string{}, Retention{Keep: 1,
		Goldens: []string{"g20261102000000"}})
	for _, item := range verified {
		if item.Generation.Name == "g20261102000000" && !strings.HasPrefix(item.Reason, "verified") {
			t.Errorf("a verified generation a golden clones was kept as %q, want verification's reason", item.Reason)
		}
	}
}

// THE GENERATIONS A GOLDEN CLONES ARE READ FROM EACH GENERATION'S CLONES: a disk named
// golden-<lease id> in the cache pool holds its generation, a job's clone or another
// pool's image does not, a generation already gone holds none, and a listing that
// cannot be read is an error, never "none".
func TestTheGenerationsAGoldenClonesAreReadFromTheirClones(t *testing.T) {
	t.Parallel()

	all := gens("g20261101000000", "g20261102000000", "g20261103000000", "g20261104000000", "g20261105000000")
	children := map[string]string{
		"billet-images/ubuntu@g20261101000000": `[{"pool":"billet-cache","pool_namespace":"","image":"golden-0123456789abcdef0123456789abcdef"}]`,
		"billet-images/ubuntu@g20261102000000": `[{"pool":"billet-cache","pool_namespace":"","image":"billet-0123456789abcdef0123456789abcdef"}]`,
		"billet-images/ubuntu@g20261103000000": `[{"pool":"billet-cache","pool_namespace":"","image":"golden-app"},` +
			`{"pool":"billet-cache","pool_namespace":"","image":"golden-0123456789abcdef0123456789abcdef-state"}]`,
		// ANOTHER SITE'S CACHE POOL, sharing this image pool: its golden holds the
		// generation too.
		"billet-images/ubuntu@g20261104000000": `[{"pool":"site-b-cache","pool_namespace":"","image":"golden-fedcba9876543210fedcba9876543210"}]`,
	}

	run := func(_ context.Context, _ string, args []string) ([]byte, error) {
		spec := args[len(args)-1]
		if out, ok := children[spec]; ok {
			return []byte(out), nil
		}

		// THE LISTING OF SNAPSHOTS no longer has the fifth, which is how its ENOENT is
		// gone.
		if slices.Contains(args, "snap") {
			return []byte(`[{"id":1,"name":"g20261101000000"},{"id":2,"name":"g20261102000000"},` +
				`{"id":3,"name":"g20261103000000"},{"id":4,"name":"g20261104000000"}]`), nil
		}

		return nil, errors.New("rbd: error opening image ubuntu: (2) No such file or directory")
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatal(err)
	}

	held, err := c.GoldenGenerations(t.Context(), "ubuntu@g9", all)
	if err != nil || !slices.Equal(held, []string{"g20261101000000", "g20261104000000"}) {
		t.Errorf("GoldenGenerations = %v, %v, want only the generations a golden clones, in any pool", held, err)
	}

	failing := func(context.Context, string, []string) ([]byte, error) {
		return nil, errors.New("rbd: (110) timed out")
	}

	c, err = New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(failing))
	if err != nil {
		t.Fatal(err)
	}

	if held, err := c.GoldenGenerations(t.Context(), "ubuntu", all); err == nil {
		t.Errorf("GoldenGenerations whose clones could not be read = %v, want an error", held)
	}
}

// AN ENOENT FOR A GENERATION'S CLONES THAT A FRESH LISTING STILL HAS IS NOT A GENERATION
// GONE: rbd answers it alike for one it cannot open, so the reap refuses rather than
// remove what a golden may read.
func TestUnreadableClonesOfALiveGenerationRefuseTheReap(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		snaps  string
		listed bool
		gone   bool
	}{
		"a snapshot listing that still has it":          {snaps: `[{"id":1,"name":"g20261101000000"}]`},
		"an image that will not open but is listed":     {listed: true},
		"an image that will not open and is not listed": {gone: true},
	} {
		enoent := errors.New("rbd: error opening image ubuntu: (2) No such file or directory")

		run := func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch {
			case slices.Contains(args, "children"):
				return nil, enoent
			case slices.Contains(args, "snap"):
				if tc.snaps == "" {
					return nil, enoent
				}

				return []byte(tc.snaps), nil
			case slices.Contains(args, "ls"):
				if tc.listed {
					return []byte(`["ubuntu"]`), nil
				}

				return []byte(`[]`), nil
			default:
				return nil, enoent
			}
		}

		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
		if err != nil {
			t.Fatal(err)
		}

		held, err := c.GoldenGenerations(t.Context(), "ubuntu", gens("g20261101000000"))

		switch {
		case tc.gone:
			if err != nil || len(held) != 0 {
				t.Errorf("GoldenGenerations when %s = %v, %v, want the generation taken for gone", name, held, err)
			}
		case err == nil:
			t.Errorf("GoldenGenerations when %s = %v, want an error", name, held)
		}
	}
}

// A GOLDEN THAT APPEARS BETWEEN THE REPLAN AND A GENERATION'S REMOVAL KEEPS IT: each
// generation's clones are read again, under the generation lock, just before it goes.
func TestReapReadsAGenerationsClonesAgainBeforeRemovingIt(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	spec := "billet-images/ubuntu-2404-x64@" + gen.Name
	f := &importFake{snapshots: []string{gen.Name}, children: map[string]string{}}

	// THE FIRST READ, IN THE REPLAN, FINDS A BUILDER; THE SECOND, a golden it became,
	// read while the reap holds the generation lock.
	reads, lockedAtReread := 0, false
	f.childrenFor = func(asked string) string {
		if asked != spec {
			return "[]"
		}

		reads++
		if reads == 2 {
			lockedAtReread = f.otherLocks["billet-images/"+GenerationLockName] != ""
		}

		if reads == 1 {
			return `[{"pool":"billet-cache","pool_namespace":"","image":"billet-0123456789abcdef0123456789abcdef"}]`
		}

		return `[{"pool":"billet-cache","pool_namespace":"","image":"golden-0123456789abcdef0123456789abcdef"}]`
	}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(removed) != 0 || reads < 2 {
		t.Fatalf("removed %v after reading its clones %d times, want it kept for the golden", removed, reads)
	}

	if !lockedAtReread {
		t.Error("the reap read the clones again without holding the image pool's generation lock")
	}

	if f.otherLocks["billet-images/"+GenerationLockName] != "" {
		t.Error("the reap kept the generation lock")
	}
}

// THE GENERATION LOCK IS HELD FOR ONE GENERATION AT A TIME, so a publication whose
// guest is paused waits for one removal at most: it is let go before the next
// generation's clones are read.
func TestReapHoldsTheGenerationLockOneGenerationAtATime(t *testing.T) {
	all := gens("g20260815000000", "g20260816000000")
	plan := PlanReap(all, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{snapshots: []string{all[0].Name, all[1].Name}}

	lock := "billet-images/" + GenerationLockName
	var holders []string

	f.childrenFor = func(string) string {
		holders = append(holders, f.otherLocks[lock])

		return "[]"
	}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(removed) != 2 {
		t.Fatalf("removed %v, want both generations", removed)
	}

	// THE LAST TWO READS ARE THE REMOVALS', each under a lock of its own.
	if n := len(holders); n < 2 || holders[n-1] == "" || holders[n-2] == "" || holders[n-1] == holders[n-2] {
		t.Errorf("the generation lock at each removal's read was %q, want one taken per generation", holders)
	}
}

// AN IMAGE THE POOL STILL LISTS BUT RBD CANNOT OPEN HAS UNKNOWN GENERATIONS, NEVER
// NONE: snap ls and info both answer ENOENT for it, and an empty answer would let the
// reap and the kernel reaper take what its goldens need. One the pool does not list
// has none, as a first import finds.
func TestAListedImageThatCannotOpenHasUnknownGenerations(t *testing.T) {
	t.Parallel()

	snapENOENT := func(f *importFake) { f.snapListENOENT = true }

	listed := &importFake{poolImages: `["ubuntu-2404-x64"]`}
	snapENOENT(listed)

	if all, err := importClient(t, listed).Generations(t.Context(), "ubuntu-2404-x64"); err == nil {
		t.Errorf("Generations of a listed image that cannot open = %v, want an error", all)
	}

	absent := &importFake{}
	snapENOENT(absent)

	if all, err := importClient(t, absent).Generations(t.Context(), "ubuntu-2404-x64"); err != nil || len(all) != 0 {
		t.Errorf("Generations of an image the pool does not list = %v, %v, want none", all, err)
	}
}

// A FAILED RELEASE OF THE GENERATION LOCK AFTER A REMOVAL FAILS NOTHING: the
// generation's metadata still goes, which no later reap could find again.
func TestAFailedGenerationLockReleaseStillRemovesTheMetadata(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{snapshots: []string{gen.Name}, failOtherLockLs: true}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil || len(removed) != 1 {
		t.Fatalf("reap whose generation lock release failed = %v, %v, want the generation removed", removed, err)
	}

	if !f.ranWith("image-meta", "remove", "ubuntu-2404-x64", KernelKey+"."+gen.Name) {
		t.Error("the generation's kernel pairing was left behind")
	}
}

// A PUBLICATION ASKS FOR THE GENERATION LOCK SEVERAL TIMES IN EACH GAP A REAP LEAVES
// between generations, so a reap of many never keeps a paused capture waiting past one
// removal; and the reap leaves that gap between every two generations it removes.
func TestAReapLeavesAPublicationRoomBetweenGenerations(t *testing.T) {
	if generationLockYield < 3*generationLockRetry {
		t.Fatalf("a reap leaves %s between generations and a publication asks every %s, want several asks per gap",
			generationLockYield, generationLockRetry)
	}

	all := gens("g20260815000000", "g20260816000000", "g20260817000000")
	plan := PlanReap(all, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{snapshots: []string{all[0].Name, all[1].Name, all[2].Name}}
	c := importClient(t, f)

	lock := "billet-images/" + GenerationLockName
	yields := 0
	c.yield = func(context.Context) error {
		if f.otherLocks[lock] != "" {
			t.Error("the reap paused between generations still holding the generation lock")
		}

		yields++

		return nil
	}

	removed, err := c.Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil || len(removed) != 3 {
		t.Fatalf("reap = %v, %v, want three generations removed", removed, err)
	}

	if yields != 2 {
		t.Errorf("the reap left %d gaps between three generations, want 2", yields)
	}
}

// A SNAPSHOT OR IMAGE LISTING OF JSON NULL IS NO ANSWER, never an empty one: a reap
// reading either as empty would take a generation for gone.
func TestANullListingIsNoAnswer(t *testing.T) {
	t.Parallel()

	run := func(_ context.Context, _ string, args []string) ([]byte, error) {
		return []byte("null"), nil
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(run))
	if err != nil {
		t.Fatal(err)
	}

	if snaps, err := c.snapshotList(t.Context(), "ubuntu"); err == nil {
		t.Errorf("snapshotList of null = %v, want an error", snaps)
	}

	if images, err := c.Images(t.Context()); err == nil {
		t.Errorf("Images of null = %v, want an error", images)
	}
}

// A REAP DEFERS TO A PUBLICATION STILL WAITING FOR THE GENERATION LOCK, while its
// token keeps changing, and clears one that stopped changing: the capture whose guest
// is paused is handed the lock rather than left to race the reap for it.
func TestAReapDefersToAPublicationStillWaiting(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})

	for name, tc := range map[string]struct {
		tokens       []string
		observations int
		cleared      bool
	}{
		"no publication waits":           {tokens: []string{""}, observations: 0},
		"one waits, then takes the lock": {tokens: []string{"a", "b", ""}, observations: 2},
		"a token left behind":            {tokens: repeated("a", staleReads+1), observations: staleReads, cleared: true},
		// A PUBLICATION INSIDE ONE LONG ATTEMPT writes nothing for a while, then again.
		"one silent through a long attempt": {tokens: append(append([]string{"a"}, repeated("a", staleReads-1)...),
			"b", ""), observations: staleReads + 1},
	} {
		f := &importFake{snapshots: []string{gen.Name}, waiting: tc.tokens}
		c := importClient(t, f)

		observations := 0
		c.waitObserve = func(context.Context) error {
			if f.otherLocks["billet-images/"+GenerationLockName] != "" {
				t.Errorf("%s: the reap watched the token holding the generation lock", name)
			}

			observations++

			return nil
		}

		removed, err := c.Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
		if err != nil || len(removed) != 1 {
			t.Fatalf("%s: reap = %v, %v, want the generation removed after deferring", name, removed, err)
		}

		if observations != tc.observations {
			t.Errorf("%s: the reap watched the token %d times, want %d", name, observations, tc.observations)
		}

		if cleared := f.ranWith("image-meta", "remove", "billet-images/"+GenerationLockName, "billet.waiting"); cleared != tc.cleared {
			t.Errorf("%s: the reap cleared the token: %t, want %t", name, cleared, tc.cleared)
		}
	}
}

// A NULL LIST OF A GENERATION'S CLONES IS NO ANSWER: the reap refuses rather than
// remove what a golden may read.
func TestANullListOfClonesRefusesTheReap(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{snapshots: []string{gen.Name}, childrenFor: func(string) string { return "null" }}

	if removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0}); err == nil ||
		len(removed) != 0 {
		t.Fatalf("reap whose clones list was null = %v, %v, want it refused", removed, err)
	}

	if f.ranWith("snap", "rm") || f.ranWith("image-meta", "remove", "ubuntu-2404-x64", KernelKey) {
		t.Error("a reap whose clones list was null removed the generation or its metadata")
	}
}

// staleReads is how many unchanged reads of a waiting token clear it.
var staleReads = int(waitingTokenStaleAfter / generationWaitObservation)

// repeated is n copies of s.
func repeated(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}

	return out
}

// A PUBLICATION THAT ANNOUNCES WHILE A REAP WAITS FOR THE LOCK STILL GOES FIRST: the reap
// that takes the lock finds the token, gives the lock back and defers.
func TestAReapGivesTheLockBackToAPublicationThatAnnouncedMeanwhile(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})

	// NONE BEFORE THE LOCK; ONE ONCE IT IS TAKEN, then renewed, then gone.
	f := &importFake{snapshots: []string{gen.Name}, waiting: []string{"", "x", "x", "y", ""}}
	c := importClient(t, f)

	lock := "billet-images/" + GenerationLockName
	observations := 0
	c.waitObserve = func(context.Context) error {
		if f.otherLocks[lock] != "" {
			t.Error("the reap deferred to a publication still holding the generation lock")
		}

		observations++

		return nil
	}

	removed, err := c.Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil || len(removed) != 1 {
		t.Fatalf("reap = %v, %v, want the generation removed after the publication's turn", removed, err)
	}

	if observations == 0 {
		t.Error("the reap kept the lock though a publication announced while it waited for it")
	}
}

// GIVING UP THE CONTRACTS BELOW ONE TAKES THEIR VERIFIED ROLLBACKS, and one recorded no
// contract, marked as given up, but never what a tier pins or a golden clones, a
// contract that is not a number, or the contracts at and above it, which keep their
// rollbacks and lose only what is past --keep, unmarked (#1525).
func TestGivingUpOldContractsTakesTheirRollbacksAlone(t *testing.T) {
	t.Parallel()

	all := gens("g20261204000000", "g20261203000000", "g20261117000000", "g20261116000000", "g20260821000000",
		"g20260820000000", "g20260819000000", "g20260818000000", "g20260817000000", "g20260816000000")
	verified := map[string]bool{}
	for _, g := range all {
		verified[g.Name] = true
	}

	contracts := map[string]string{
		"g20261204000000": "10", "g20261203000000": "10", "g20261117000000": "10", "g20261116000000": "10",
		"g20260821000000": "9", "g20260820000000": "9", "g20260819000000": "8", "g20260817000000": "x",
	}
	retention := Retention{Keep: 3, ContractsBelow: 10, Pinned: []string{"ubuntu@g20260820000000"},
		Goldens: []string{"g20260819000000"}}

	plan := map[string]Reapable{}
	for _, item := range PlanReap(all, verified, contracts, retention) {
		plan[item.Generation.Name] = item
	}

	for name, want := range map[string]struct{ kept, givenUp bool }{
		"g20261204000000": {kept: true}, "g20261203000000": {kept: true}, "g20261117000000": {kept: true},
		"g20261116000000": {},              // contract 10, past --keep: not given up
		"g20260821000000": {givenUp: true}, // contract 9
		"g20260820000000": {kept: true},    // contract 9, pinned
		"g20260819000000": {kept: true},    // contract 8, a golden's
		"g20260818000000": {givenUp: true}, // no contract recorded
		"g20260817000000": {kept: true},    // a contract that is not a number
		"g20260816000000": {givenUp: true}, // no contract recorded
	} {
		item, ok := plan[name]
		if !ok || (item.Reason != "") != want.kept || item.GivenUp != want.givenUp {
			t.Errorf("%s planned as %+v (%t), want kept %t and given up %t", name, item, ok, want.kept, want.givenUp)
		}
	}

	// AND WITHOUT IT, AN UNRECORDED CONTRACT KEEPS ITS ROLLBACKS, AND NOTHING IS GIVEN UP.
	retention.ContractsBelow = 0
	for _, item := range PlanReap(all, verified, contracts, retention) {
		if item.GivenUp || item.Generation.Name == "g20260818000000" && item.Reason == "" {
			t.Errorf("without --contracts-below, %+v was planned as given up", item)
		}
	}
}
