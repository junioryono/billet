package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// A RESTORE LOADS ONLY THE GOLDEN IT WAS TOLD TO EXPECT. Evidence that is missing, that
// names another builder, disk or other bytes, and a snapshot another deployment
// published, are each refused before anything is claimed: no jail, no clone, no VMM.
func TestARestoreOfAGoldenItWasNotToldToExpectIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		want   func(provider.SnapshotEvidence) provider.SnapshotEvidence
		record func(*compatibility)
		// agree starts want from the evidence of the record as written, so only what
		// no evidence field describes can refuse it.
		agree bool
	}{
		{name: "no evidence at all", want: func(provider.SnapshotEvidence) provider.SnapshotEvidence { return provider.SnapshotEvidence{} }},
		{name: "evidence with no memory digest", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Memory = ""

			return e
		}},
		{name: "another deployment", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Deployment = otherTestDeployment

			return e
		}},
		{name: "another builder", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Builder = "0000000000000000000000000000dead"

			return e
		}},
		{name: "another system disk", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Disk = goldenDiskPrefix + "0000000000000000000000000000dead@" + fakeGeneration

			return e
		}},
		{name: "evidence with no scope", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Scope = ""

			return e
		}},
		{name: "another scope", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Scope = "repository:acme/other"

			return e
		}},
		{name: "another fingerprint", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Fingerprint = digestOf("another host")

			return e
		}},
		{name: "another record", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Record = digestOf("another record")

			return e
		}},
		{
			// THE RECORD'S DIGEST BINDS WHAT NO FIELD NAMES: a record of another shape
			// under evidence whose every field still agrees is refused.
			name:   "a record of another shape under this record's evidence",
			want:   func(e provider.SnapshotEvidence) provider.SnapshotEvidence { return e },
			record: func(c *compatibility) { c.VCPUs++ },
		},
		{
			// A RECORD WHOSE HOST FIELDS DO NOT GIVE ITS FINGERPRINT describes a host
			// other than the one it claims, though the evidence names that fingerprint.
			name:   "a record whose fingerprint its host fields do not give",
			want:   func(e provider.SnapshotEvidence) provider.SnapshotEvidence { return e },
			record: func(c *compatibility) { c.Fingerprint = digestOf("a host it was not") },
			agree:  true,
		},
		{name: "other state", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.State = digestOf("other state")

			return e
		}},
		{name: "other memory", want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
			e.Memory = digestOf("other memory")

			return e
		}},
		{
			// EMPTY IS NOT A VALUE THAT MATCHES: a record with no memory digest and
			// evidence with none agree, and are still no evidence of the memory.
			name: "a record and evidence that both lack the memory's digest",
			want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
				e.Memory = ""

				return e
			},
			record: func(c *compatibility) { c.MemoryDigest = "" },
		},
		{
			name:   "a snapshot published under the name with other memory",
			want:   func(e provider.SnapshotEvidence) provider.SnapshotEvidence { return e },
			record: func(c *compatibility) { c.MemoryDigest = digestOf("other memory") },
		},
		{
			// THE RECORD'S DEPLOYMENT IS JUDGED AGAINST THIS NODE'S, NOT ONLY THE
			// CALLER'S: evidence that agrees with a foreign record is still refused.
			name: "another deployment's snapshot, with evidence that agrees",
			want: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
				e.Deployment = otherTestDeployment

				return e
			},
			record: func(c *compatibility) { c.Deployment = otherTestDeployment },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			dir := publish(t, h, "gold-1", 0o444)

			want := h.theEvidence(t)

			if tc.record != nil {
				if written := writeCompatibility(t, h, dir, tc.record); tc.agree {
					want = written
				}
			}

			_, vmm, err := h.restoreExpecting(t, "gold-1", tc.want(want))
			if !errors.Is(err, errSnapshotNotExpected) {
				t.Fatalf("Restore = %v, want errSnapshotNotExpected", err)
			}

			if vmm != nil {
				t.Error("a refused restore started a VMM")
			}

			if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
				t.Errorf("a refused restore cloned %v", cloned)
			}

			if _, err := os.Lstat(h.p.jailFor(aRestoreSpec().Name).dir()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused restore claimed a jail: %v", err)
			}
		})
	}
}

// THE EVIDENCE IS CHECKED AGAIN WHERE THE SNAPSHOT IS LINKED. The name was read before
// anything was claimed; a snapshot whose record changes under it before the link is
// refused there, and nothing of it is loaded.
func TestARestoreChecksTheEvidenceAgainWhereItLinksTheSnapshot(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)

	h.disk.mu.Lock()
	h.disk.onCloneGolden = func() {
		writeCompatibility(t, h, dir, func(c *compatibility) { c.MemoryDigest = digestOf("other memory") })
	}
	h.disk.mu.Unlock()

	_, vmm, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errSnapshotNotExpected) {
		t.Fatalf("Restore = %v, want errSnapshotNotExpected from the second check", err)
	}

	// THE CLONE HAPPENED, so the refusal came from the check after it, not before.
	if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 1 {
		t.Fatalf("the restore cloned %v: the change was not staged between the two checks", cloned)
	}

	assertNothingLoaded(t, h, vmm)
}

// A RECORD AN EARLIER BILLET WROTE SAYS WHAT TO DO: format 2 carries no evidence and
// format 3 no scope or fingerprint, so each is refused, and the refusal says to capture
// the golden again.
func TestARecordOfAnEarlierFormatIsRefusedWithWhatToDo(t *testing.T) {
	t.Parallel()

	for _, format := range []int{2, 3} {
		t.Run(strconv.Itoa(format), func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			dir := publish(t, h, "gold-1", 0o444)
			want := writeCompatibility(t, h, dir, func(c *compatibility) { c.Format = format })

			_, _, err := h.restoreExpecting(t, "gold-1", want)
			if !errors.Is(err, errSnapshotIncompatible) || !errors.Is(err, provider.ErrGoldenIncompatible) ||
				!strings.Contains(err.Error(), "capture the golden again") {
				t.Fatalf("Restore = %v, want errSnapshotIncompatible saying to capture the golden again", err)
			}
		})
	}
}

// THE PROVIDER'S REFUSALS ARE THE CONTRACT'S: a caller above the backend tells them
// apart with the sentinels internal/provider names, never firecracker's own.
func TestARestoreRefusalCarriesTheContractsSentinel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		stage func(t *testing.T, h *harness) provider.SnapshotEvidence
		want  error
	}{
		{"absent", func(t *testing.T, h *harness) provider.SnapshotEvidence {
			t.Helper()

			if err := os.MkdirAll(h.p.snapshotsDir(), 0o755); err != nil {
				t.Fatal(err)
			}

			return h.theEvidence(t)
		}, provider.ErrGoldenAbsent},
		{"not the expected golden", func(t *testing.T, h *harness) provider.SnapshotEvidence {
			t.Helper()

			publish(t, h, "gold-1", 0o444)
			e := h.theEvidence(t)
			e.Builder = "0000000000000000000000000000dead"

			return e
		}, provider.ErrGoldenNotExpected},
		{"not whole", func(t *testing.T, h *harness) provider.SnapshotEvidence {
			t.Helper()

			dir := publish(t, h, "gold-1", 0o444)
			if err := os.Remove(filepath.Join(dir, snapshotMemoryFile)); err != nil {
				t.Fatal(err)
			}

			return h.theEvidence(t)
		}, errSnapshotNotPublished},
		{"captured elsewhere", func(t *testing.T, h *harness) provider.SnapshotEvidence {
			t.Helper()

			dir := publish(t, h, "gold-1", 0o444)

			return writeCompatibility(t, h, dir, func(c *compatibility) { c.HostKernel = "5.10.0 #1" })
		}, provider.ErrGoldenIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			_, _, err := h.restoreExpecting(t, "gold-1", tc.stage(t, h))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Restore = %v, want %v", err, tc.want)
			}

			// ABSENT ONLY WHEN THE GOLDEN IS NOT THERE: one that is there and not whole
			// is no golden a fetch should bring again.
			if absent := errors.Is(err, provider.ErrGoldenAbsent); absent != errors.Is(tc.want, provider.ErrGoldenAbsent) {
				t.Errorf("Restore = %v, which says absent: %t", err, absent)
			}
		})
	}
}

// A SCOPE A NODE COULD NOT COMPARE EXACTLY IS REFUSED BEFORE THE GUEST IS PAUSED.
func TestACaptureRefusesAScopeItCouldNotCompare(t *testing.T) {
	t.Parallel()

	for _, scope := range []string{"", "repository:acme/app\n", strings.Repeat("s", 257), "r\u00e9po"} {
		h := newHarness(t)
		_, vmm := h.launchGolden(t)

		if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", scope); err == nil {
			t.Errorf("Capture accepted the scope %q", scope)
		}

		if state := vmm.currentState(); state != stateRunning {
			t.Errorf("a refused scope %q left the guest %s", scope, state)
		}
	}
}

// A GOLDEN'S DISK IS NAMED AFTER THE BUILDER'S LEASE, NOT THE SNAPSHOT, so two
// captures given one snapshot name, on nodes sharing a cache pool, never claim one
// disk.
func TestAGoldensDiskIsNamedAfterItsBuildersLease(t *testing.T) {
	t.Parallel()

	got, err := goldenNameFor(theInstance)
	if err != nil || got != goldenDiskPrefix+theLease {
		t.Fatalf("goldenNameFor(%s) = %q, %v, want %q", theInstance, got, err, goldenDiskPrefix+theLease)
	}

	for _, id := range []string{
		"gold-1", "billet-x", "billet-9d7ab98c551bceec9a81e5da847f683",
		"billet-9d7ab98c551bceec9a81e5da847f6837a", "billet-9D7AB98C551BCEEC9A81E5DA847F6837",
		"billet-9d7ab98c551bceec9a81e5da847f68@7", "billet-9d7ab98c551bceec9a81e5da847f68/7",
	} {
		if got, err := goldenNameFor(id); err == nil {
			t.Errorf("goldenNameFor(%q) = %q, want a refusal: it is not a lease's microVM", id, got)
		}
	}
}
