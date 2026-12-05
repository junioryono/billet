package images

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// AN UNTRACKED REAP SAYS EACH SNAPSHOT IT KEEPS AND WHY, AND EACH IT TAKES WITH ITS SIZE; A
// DRY RUN TAKES NOTHING, and the reap is handed the plan it showed (#1525).
func TestAnUntrackedReapSaysWhatItKeepsAndTakes(t *testing.T) {
	t.Parallel()

	for _, dryRun := range []bool{true, false} {
		store := &fakeReapStore{untracked: []ceph.UntrackedSnapshot{
			{Name: "g1", ID: 7, Size: 2 << 30},
			{Name: "cloned", ID: 8, Size: 1 << 30, Reason: "1 clone(s) read it, p/i among them"},
		}}

		var out bytes.Buffer
		err := runUntrackedReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, store, &config.Config{},
			"ubuntu-2404-x64", dryRun)
		if err != nil {
			t.Fatalf("dry run %t: %v", dryRun, err)
		}

		for _, want := range []string{
			"  keep    cloned  (1 clone(s) read it, p/i among them, 1.0 GiB provisioned)",
			"  remove  g1  (no record names it, nothing clones it; 2.0 GiB provisioned)",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		if dryRun == store.called("ReapUntracked") {
			t.Errorf("dry run %t reaped %t", dryRun, store.called("ReapUntracked"))
		}

		if !dryRun && (len(store.reapedUntracked) != 2 || store.reapedUntracked[0].Name != "g1" ||
			!strings.Contains(out.String(), "removed 1 untracked snapshot(s)")) {
			t.Errorf("the reap was handed %+v and said:\n%s\nwant the plan shown, and g1 removed", store.reapedUntracked,
				out.String())
		}
	}
}

// GIVING UP OLD CONTRACTS NAMES EACH GENERATION IT TAKES, ITS CONTRACT AND ITS SIZE, AND SAYS
// A DOWNGRADE TO THOSE CONTRACTS WILL HAVE NO IMAGE; the reap is handed the contract.
func TestGivingUpOldContractsSaysWhatADowngradeLoses(t *testing.T) {
	t.Parallel()

	for _, dryRun := range []bool{true, false} {
		f := newReapFixture(t)
		f.store.generations = []ceph.Generation{{Name: "g20261203000000"}, {Name: "g20260821000000"},
			{Name: "g20260818000000"}}
		f.store.verified = map[string]bool{"g20261203000000": true, "g20260821000000": true, "g20260818000000": true}
		f.store.contracts = map[string]string{"g20261203000000": "10", "g20260821000000": "9"}
		f.store.sizes = map[string]uint64{"g20260821000000": 4831838208, "g20260818000000": 4831838208}

		var out bytes.Buffer
		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
			f.kernelDir, ceph.Retention{Keep: 3, ContractsBelow: 10}, dryRun)
		if err != nil {
			t.Fatalf("dry run %t: %v", dryRun, err)
		}

		for _, want := range []string{
			"  remove  g20260821000000  (guest contract 9, 4.5 GiB provisioned)",
			"  remove  g20260818000000  (guest contract legacy/unrecorded, 4.5 GiB provisioned)",
			"this gives up every rollback image of guest contract(s) 9, legacy/unrecorded: a billet downgraded to " +
				"any of them will have no image to boot",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		if strings.Contains(out.String(), "remove  g20261203000000") {
			t.Errorf("dry run %t would take the current contract's generation:\n%s", dryRun, out.String())
		}

		if !dryRun && f.store.retention.ContractsBelow != 10 {
			t.Errorf("the reap was handed contracts below %d, want 10", f.store.retention.ContractsBelow)
		}
	}
}

// writeReapConfig writes firecrackerNodeConfig where a command can load it.
func writeReapConfig(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(firecrackerNodeConfig), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

// THE TWO REAPS ARE ASKED FOR APART, AND A CONTRACT TO GIVE UP IS ONE THAT EXISTS BELOW THE
// CURRENT, before anything is read.
func TestTheReapsFlagsAreRefusedBeforeAnythingIsRead(t *testing.T) {
	t.Parallel()

	cfgPath := writeReapConfig(t)
	for args, want := range map[string]string{
		"--untracked --contracts-below 9": "are separate reaps",
		"--contracts-below 11":            "--contracts-below 11 is not a contract from 1 to the current 10",
		"--contracts-below -1":            "--contracts-below -1 is not a contract",
	} {
		var out bytes.Buffer
		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
			append([]string{"reap", "--config", cfgPath}, strings.Fields(args)...))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("billet images reap %s = %v, want %q", args, err, want)
		}
	}
}
