package images

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// AN UNTRACKED REAP SAYS EACH SNAPSHOT IT KEEPS AND WHY, AND EACH IT TAKES WITH ITS
// SIZE; A DRY RUN TAKES NOTHING; the reap is handed the plan it showed, says what the
// replan kept, counts what the store says it removed, and passes the store's error on
// (#1525).
func TestAnUntrackedReapSaysWhatItKeepsAndTakes(t *testing.T) {
	t.Parallel()

	failed := errors.New("rbd: lock rm timed out")
	for _, dryRun := range []bool{true, false} {
		store := &fakeReapStore{untracked: []ceph.UntrackedSnapshot{
			{Name: "g1", ID: 7, Size: 2 << 30},
			{Name: "taken-since", ID: 9, Size: 1 << 20},
			{Name: "cloned", ID: 8, Size: 1 << 30, Reason: "1 clone(s) read it, p/i among them"},
		}, removedUntracked: []string{"g1"}, untrackedErr: failed}

		var out bytes.Buffer
		err := runUntrackedReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, store, &config.Config{},
			"ubuntu-2404-x64", dryRun)

		for _, want := range []string{
			"  keep    cloned  (1 clone(s) read it, p/i among them, 1.0 GiB provisioned)",
			"  remove  g1  (no record names it, nothing clones it; 2.0 GiB provisioned)",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		if dryRun {
			if err != nil || store.called("ReapUntracked") || !strings.Contains(out.String(), "2 untracked snapshot(s) "+
				"would be removed") {
				t.Errorf("the dry run = %v, reaped %t, said:\n%s", err, store.called("ReapUntracked"), out.String())
			}

			continue
		}

		if !errors.Is(err, failed) || len(store.reapedUntracked) != 3 ||
			!strings.Contains(out.String(), "removed 1 untracked snapshot(s)") ||
			!strings.Contains(out.String(), "  kept    taken-since  (planned again under the publish lock") {
			t.Errorf("the reap = %v, was handed %+v and said:\n%s\nwant the plan shown, g1's removal counted, "+
				"taken-since said kept, and the store's error", err, store.reapedUntracked, out.String())
		}
	}
}

// GIVING UP OLD CONTRACTS NAMES EACH GENERATION IT GIVES UP, ITS CONTRACT AND ITS SIZE,
// AND SAYS A NODE SPEAKING THOSE CONTRACTS WILL HAVE NO IMAGE; what goes for any other
// reason is said plainly, and the reap is handed the contract.
func TestGivingUpOldContractsSaysWhatANodeLoses(t *testing.T) {
	t.Parallel()

	for _, dryRun := range []bool{true, false} {
		f := newReapFixture(t)
		f.store.generations = []ceph.Generation{{Name: "g20261204000000"}, {Name: "g20261203000000"},
			{Name: "g20261117000000"}, {Name: "g20261116000000"}, {Name: "g20261115000000"},
			{Name: "g20260821000000"}, {Name: "g20260818000000"}}
		f.store.verified = map[string]bool{"g20261204000000": true, "g20261203000000": true, "g20261117000000": true,
			"g20261116000000": true, "g20260821000000": true, "g20260818000000": true}
		f.store.contracts = map[string]string{"g20261204000000": "10", "g20261203000000": "10",
			"g20261117000000": "10", "g20261116000000": "10", "g20261115000000": "10", "g20260821000000": "9"}
		f.store.sizes = map[string]uint64{"g20260821000000": 4831838208}

		var out bytes.Buffer
		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
			f.kernelDir, ceph.Retention{Keep: 3, ContractsBelow: 10}, dryRun)
		if err != nil {
			t.Fatalf("dry run %t: %v", dryRun, err)
		}

		for _, want := range []string{
			"  remove  g20260821000000  (guest contract 9, 4.5 GiB provisioned)",
			"  remove  g20260818000000  (guest contract legacy/unrecorded, size unknown)",
			// PAST --keep, AND UNVERIFIED: plainly.
			"  remove  g20261116000000\n", "  remove  g20261115000000\n",
			"this gives up every image of guest contract(s) 9, legacy/unrecorded: a node that speaks any of them, " +
				"one not yet upgraded or one downgraded, will have no image to boot",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		// HOW TO SAY THE WORD, AND HOW TO CHECK IT, ON A DRY RUN ALONE.
		hint := "to remove them, run it again without --dry-run and with --no-node-runs-below 10, which says " +
			"that no node of the deployment runs a billet whose guest contract is below 10"
		if strings.Contains(out.String(), hint) != dryRun || dryRun && !strings.Contains(out.String(), "billet status") {
			t.Errorf("dry run %t said:\n%s\nwant the word and its check said on a dry run alone", dryRun, out.String())
		}

		if strings.Contains(out.String(), "(guest contract 10,") || strings.Contains(out.String(), "contract(s) 10") {
			t.Errorf("dry run %t said the current contract is given up:\n%s", dryRun, out.String())
		}

		if !dryRun && f.store.retention.ContractsBelow != 10 {
			t.Errorf("the reap was handed contracts below %d, want 10", f.store.retention.ContractsBelow)
		}
	}

	// AND AN ORDINARY REAP SAYS NOTHING OF CONTRACTS.
	f := newReapFixture(t)
	f.store.verified = map[string]bool{"g20260101000000": true}
	f.store.contracts = map[string]string{"g20260101000000": "9"}

	var out bytes.Buffer
	if err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
		f.kernelDir, ceph.Retention{Keep: 0}, true); err != nil {
		t.Fatalf("runImagesReap: %v", err)
	}
	if strings.Contains(out.String(), "guest contract") || strings.Contains(out.String(), "gives up") {
		t.Errorf("an ordinary reap said:\n%s\nwant nothing of contracts", out.String())
	}
}

// writeReapConfig writes firecrackerNodeConfig, edited by each replacement, where a
// command can load it.
func writeReapConfig(t *testing.T, replacements ...string) string {
	t.Helper()

	body := firecrackerNodeConfig
	for i := 0; i+1 < len(replacements); i += 2 {
		edited := strings.Replace(body, replacements[i], replacements[i+1], 1)
		if edited == body {
			t.Fatalf("the config fixture has drifted: no %q", replacements[i])
		}
		body = edited
	}

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

// THE NEW REAPS ARE ASKED FOR APART, ON A CEPH NODE WHOSE CONFIG NAMES ITS TIERS, AND A
// CONTRACT TO GIVE UP IS ONE FROM 1 TO THE CURRENT: each refused before anything is
// read.
//
// Not parallel: it replaces the package's openReapStore.
func TestTheReapsFlagsAreRefusedBeforeAnythingIsRead(t *testing.T) {
	saved := openReapStore
	t.Cleanup(func() { openReapStore = saved })

	opened := false
	openReapStore = func(*config.Config) (reapStore, error) {
		opened = true

		return &fakeReapStore{}, nil
	}

	current, err := strconv.Atoi(firecracker.GuestContract)
	if err != nil {
		t.Fatalf("the guest contract %q is not a number", firecracker.GuestContract)
	}

	cfgPath := writeReapConfig(t)

	for _, tc := range []struct {
		cfg, args, want string
	}{
		{cfgPath, "--untracked --contracts-below 9", "are separate reaps"},
		{cfgPath, "--untracked --keep 5", "neither --keep nor --kernel-dir means anything to it"},
		{cfgPath, "--untracked --kernel-dir /tmp", "neither --keep nor --kernel-dir means anything to it"},
		{cfgPath, "--contracts-below " + strconv.Itoa(current+1), "is not a contract from 1 to the current " +
			firecracker.GuestContract},
		{cfgPath, "--contracts-below -1", "--contracts-below -1 is not a contract"},
		// THE OPERATOR'S WORD FOR THE SAME N, before anything is removed.
		{cfgPath, "--contracts-below 9", "say --no-node-runs-below 9 too"},
		{cfgPath, "--contracts-below 9 --no-node-runs-below 8", "--no-node-runs-below 8 is not the --contracts-below 9"},
		{cfgPath, "--no-node-runs-below 9", "--no-node-runs-below 9 says nothing without --contracts-below 9"},
	} {
		var out bytes.Buffer
		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
			append([]string{"reap", "--config", tc.cfg}, strings.Fields(tc.args)...))
		if err == nil || !strings.Contains(err.Error(), tc.want) || opened {
			t.Errorf("billet images reap %s = %v (the store opened %t), want %q", tc.args, err, opened, tc.want)
		}
	}
}

// A DOCKER NODE, AND A CONFIG NAMING NO TIER, REFUSE BOTH NEW REAPS, and the ordinary
// reap is let through.
func TestTheNewReapsNeedACephNodeAndItsTiers(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{{Label: "small"}}
	for name, tc := range map[string]struct {
		cfg            *config.Config
		untracked      bool
		contractsBelow int
		want           string
	}{
		"docker, untracked": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}, Tiers: tiers},
			true, 0, "this is a docker node"},
		"docker, contracts": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}, Tiers: tiers},
			false, 9, "this is a docker node"},
		"no tier": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}, true, 0,
			"this config names no tier"},
		"the ordinary reap": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}, false, 0, ""},
		"the current contract": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker},
			Tiers: tiers}, false, mustAtoi(t, firecracker.GuestContract), ""},
	} {
		err := checkReapFlags(flag.NewFlagSet("reap", flag.ContinueOnError), tc.cfg, reapFlags{untracked: tc.untracked,
			contractsBelow: tc.contractsBelow, noNodeRunsBelow: tc.contractsBelow})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: checkReapFlags = %v, want %q", name, err, tc.want)
		}
	}
}

// mustAtoi is s as a number, or the test's end.
func mustAtoi(t *testing.T, s string) int {
	t.Helper()

	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("%q is not a number", s)
	}

	return n
}

// THE COMMAND CARRIES ITS FLAGS THROUGH: a dry run of --untracked plans and takes
// nothing and reaps no generation, an --untracked reap is handed the deployment's pins,
// and --contracts-below reaches the reap, at the current contract too.
//
// Not parallel: it replaces the package's openReapStore.
func TestTheReapCommandCarriesItsFlagsThrough(t *testing.T) {
	saved := openReapStore
	t.Cleanup(func() { openReapStore = saved })

	cfgPath := writeReapConfig(t, "image: ubuntu-2404-x64@verified", "image: ubuntu-2404-x64@g1")

	run := func(args ...string) (*fakeReapStore, string, error) {
		store := &fakeReapStore{generations: []ceph.Generation{{Name: "g20260101000000"}}, verified: map[string]bool{},
			contracts: map[string]string{}, kernels: map[string]bool{}, images: []string{"ubuntu-2404-x64"},
			untracked: []ceph.UntrackedSnapshot{{Name: "g1", ID: 7}}, removedUntracked: []string{"g1"}}
		openReapStore = func(*config.Config) (reapStore, error) { return store, nil }

		var out bytes.Buffer
		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
			append([]string{"reap", "--config", cfgPath}, args...))

		return store, out.String(), err
	}

	store, out, err := run("--untracked", "--dry-run")
	if err != nil || !store.called("PlanUntracked") || store.called("ReapUntracked") || store.called("Generations") {
		t.Errorf("--untracked --dry-run = %v, calls %v, said:\n%s\nwant a plan alone", err, store.calls, out)
	}

	store, out, err = run("--untracked")
	if err != nil || !store.called("ReapUntracked") || store.called("Generations") ||
		!slices.ContainsFunc(store.pinned, func(p []string) bool { return slices.Contains(p, "ubuntu-2404-x64@g1") }) {
		t.Errorf("--untracked = %v, calls %v, pins %v, said:\n%s\nwant the reap handed the tier's pin", err,
			store.calls, store.pinned, out)
	}

	// A DRY RUN NEEDS NO WORD, AND TAKES NOTHING.
	store, out, err = run("--contracts-below", firecracker.GuestContract, "--dry-run")
	if err != nil || store.called("Reap") {
		t.Errorf("--contracts-below --dry-run = %v, reaped %t, said:\n%s", err, store.called("Reap"), out)
	}

	store, out, err = run("--contracts-below", firecracker.GuestContract, "--no-node-runs-below",
		firecracker.GuestContract, "--kernel-dir", t.TempDir())
	if err != nil || store.retention.ContractsBelow == 0 || strconv.Itoa(store.retention.ContractsBelow) !=
		firecracker.GuestContract {
		t.Errorf("--contracts-below %s = %v, the reap handed %+v, said:\n%s", firecracker.GuestContract, err,
			store.retention, out)
	}
}
