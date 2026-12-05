package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// untrackedFake answers the commands an untracked reap asks of one image's snapshots,
// metadata and clones, and leaves the publish lock to the import fake beneath it.
type untrackedFake struct {
	base        *importFake
	snaps       []untrackedSnapshot
	metadata    map[string]string
	children    map[string]string
	childrenErr map[string]error
	calls       [][]string
	// atReplan, when set, runs before the second listing, the one under the lock.
	atReplan func()
	listings int
}

func (f *untrackedFake) run(ctx context.Context, bin string, args []string) ([]byte, error) {
	f.calls = append(f.calls, slices.Clone(args))

	switch {
	case slices.Contains(args, "snap") && slices.Contains(args, "ls"):
		f.listings++
		if f.listings == 2 && f.atReplan != nil {
			f.atReplan()
		}

		return json.Marshal(f.snaps)
	case slices.Contains(args, "image-meta") && slices.Contains(args, "list"):
		return json.Marshal(f.metadata)
	case slices.Contains(args, "children"):
		snapshot := args[len(args)-1]
		if err := f.childrenErr[snapshot]; err != nil {
			return nil, err
		}
		if out, ok := f.children[snapshot]; ok {
			return []byte(out), nil
		}

		return []byte("[]"), nil
	case slices.Contains(args, "snap") && (slices.Contains(args, "rm") || slices.Contains(args, "unprotect")):
		if slices.Contains(args, "rm") {
			_, name, _ := strings.Cut(args[len(args)-1], "@")
			f.snaps = slices.DeleteFunc(f.snaps, func(s untrackedSnapshot) bool { return s.Name == name })
		}

		return nil, nil
	}

	return f.base.run(ctx, bin, args)
}

// untrackedClient is a client whose rbd is f.
func untrackedClient(t *testing.T, f *untrackedFake) *Client {
	t.Helper()

	f.base = &importFake{}
	c := importClient(t, f.base)
	c.run = f.run

	return c
}

// referenceSnaps are the reference image's snapshots as `rbd snap ls` gave them on
// 2026-12-05, cut to g1, one August generation and the newest.
func referenceSnaps() []untrackedSnapshot {
	return []untrackedSnapshot{
		{Name: "g1", ID: 7, Size: 2147483648, Protected: "false"},
		{Name: "g20260818160735", ID: 26, Size: 4831838208, Protected: "false"},
		{Name: "g20261203023255", ID: 180, Size: 112948412416, Protected: "false"},
	}
}

// AN UNTRACKED SNAPSHOT IS TAKEN ONLY WHEN NOTHING NAMES, PINS OR CLONES IT AND IT IS NOT
// THE NEWEST, and generations and completion roots are never the plan's at all (#1525).
func TestAnUntrackedSnapshotIsTakenOnlyWhenNothingHoldsIt(t *testing.T) {
	t.Parallel()

	const image = "ubuntu-2404-x64"
	snaps := append(referenceSnaps(),
		untrackedSnapshot{Name: "pinned", ID: 40}, untrackedSnapshot{Name: "keyed", ID: 41},
		untrackedSnapshot{Name: "valued", ID: 42}, untrackedSnapshot{Name: "cloned", ID: 43},
		untrackedSnapshot{Name: "c20260901000000", ID: 44}, untrackedSnapshot{Name: "latest", ID: 999})

	f := &untrackedFake{snaps: snaps,
		metadata: map[string]string{"billet.note.keyed": "x", "billet.last_build_generation": "valued",
			VerifiedKey + ".g20260818160735": "2026-08-18T16:08:02Z"},
		children: map[string]string{"billet-images/" + image + "@cloned": `[{"pool":"billet-cache",` +
			`"image":"cache-v-1","trash":true}]`}}
	c := untrackedClient(t, f)

	plan, err := c.PlanUntracked(t.Context(), image, []string{image + "@pinned", "other@g1"})
	if err != nil {
		t.Fatalf("PlanUntracked: %v", err)
	}

	got := map[string]string{}
	for _, item := range plan {
		got[item.Name] = item.Reason
	}

	want := map[string]string{
		"g1":     "",
		"pinned": "a tier pins it",
		"keyed":  "the image's metadata names it",
		"valued": "the image's metadata names it",
		"cloned": "1 clone(s) read it, billet-cache/cache-v-1 (in the trash) among them",
		"latest": "it is the image's newest snapshot",
	}
	if len(got) != len(want) {
		t.Errorf("planned %v, want only the untracked snapshots %v", got, want)
	}
	for name, reason := range want {
		if r, ok := got[name]; !ok || r != reason {
			t.Errorf("%s planned with %q (%t), want %q", name, r, ok, reason)
		}
	}
}

// A CLONE LISTING IT CANNOT READ REFUSES THE WHOLE PLAN: a snapshot it could not judge is
// never taken.
func TestAnUntrackedPlanRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	f := &untrackedFake{snaps: referenceSnaps(), metadata: map[string]string{},
		childrenErr: map[string]error{"billet-images/ubuntu-2404-x64@g1": errors.New("rbd: timed out")}}
	c := untrackedClient(t, f)

	if plan, err := c.PlanUntracked(t.Context(), "ubuntu-2404-x64", nil); err == nil ||
		!strings.Contains(err.Error(), "read the clones of billet-images/ubuntu-2404-x64@g1") {
		t.Errorf("PlanUntracked = %+v, %v; want the unread clones refusing it", plan, err)
	}
}

// THE REAP REPLANS UNDER THE LOCK AND TAKES ONLY WHAT BOTH PLANS TAKE UNDER ONE ID: a clone
// made since the preview, or a snapshot made again under its name, keeps it; a protected
// one is unprotected before it is removed.
func TestTheUntrackedReapTakesOnlyWhatItShowedAndStillMay(t *testing.T) {
	t.Parallel()

	const image = "ubuntu-2404-x64"
	snaps := []untrackedSnapshot{
		{Name: "g1", ID: 7, Protected: "true"}, {Name: "cloned-since", ID: 8}, {Name: "remade", ID: 9},
		{Name: "g20261203023255", ID: 180},
	}

	f := &untrackedFake{snaps: slices.Clone(snaps), metadata: map[string]string{}}
	c := untrackedClient(t, f)

	plan, err := c.PlanUntracked(t.Context(), image, nil)
	if err != nil {
		t.Fatalf("PlanUntracked: %v", err)
	}

	f.atReplan = func() {
		f.children = map[string]string{"billet-images/" + image + "@cloned-since": `[{"pool":"p","image":"i"}]`}
		f.snaps[2].ID = 99
	}

	removed, err := c.ReapUntracked(t.Context(), image, plan, nil)
	if err != nil {
		t.Fatalf("ReapUntracked: %v", err)
	}

	if !slices.Equal(removed, []string{"g1"}) {
		t.Errorf("removed %v, want only g1", removed)
	}

	unprotected, rmAt := -1, -1 // the calls' order
	for i, call := range f.calls {
		switch {
		case slices.Contains(call, "unprotect"):
			unprotected = i
		case slices.Contains(call, "snap") && slices.Contains(call, "rm"):
			rmAt = i
		}
	}
	if unprotected < 0 || rmAt < unprotected {
		t.Errorf("unprotected at %d and removed at %d, want g1 unprotected before its removal", unprotected, rmAt)
	}
}

// GIVING UP THE CONTRACTS BELOW ONE TAKES THEIR VERIFIED ROLLBACKS, and one recorded no
// contract, but never what a tier pins or a golden clones, a contract that is not a
// number, or the contracts at and above it, which keep their rollbacks (#1525).
func TestGivingUpOldContractsTakesTheirRollbacksAlone(t *testing.T) {
	t.Parallel()

	all := gens("g20261203000000", "g20261117000000", "g20260821000000", "g20260820000000", "g20260819000000",
		"g20260818000000", "g20260817000000", "g20260816000000")
	verified := map[string]bool{}
	for _, g := range all {
		verified[g.Name] = true
	}

	contracts := map[string]string{
		"g20261203000000": "10", "g20261117000000": "10", "g20260821000000": "9", "g20260820000000": "9",
		"g20260819000000": "8", "g20260817000000": "x",
	}
	retention := Retention{Keep: 3, ContractsBelow: 10, Pinned: []string{"ubuntu@g20260820000000"},
		Goldens: []string{"g20260819000000"}}

	reasons := map[string]string{}
	for _, item := range PlanReap(all, verified, contracts, retention) {
		reasons[item.Generation.Name] = item.Reason
	}

	for name, kept := range map[string]bool{
		"g20261203000000": true, "g20261117000000": true, // contract 10, the current
		"g20260821000000": false, // contract 9
		"g20260820000000": true,  // contract 9, pinned
		"g20260819000000": true,  // contract 8, a golden's
		"g20260818000000": false, // no contract recorded
		"g20260817000000": true,  // a contract that is not a number
		"g20260816000000": false, // no contract recorded
	} {
		if got := reasons[name] != ""; got != kept {
			t.Errorf("%s kept %t (%q), want %t", name, got, reasons[name], kept)
		}
	}

	// AND WITHOUT IT, EVERY CONTRACT KEEPS ITS ROLLBACKS.
	retention.ContractsBelow = 0
	for _, item := range PlanReap(all, verified, contracts, retention) {
		if item.Generation.Name == "g20260821000000" && item.Reason == "" {
			t.Error("without --contracts-below, a contract-9 rollback was taken")
		}
	}
}
