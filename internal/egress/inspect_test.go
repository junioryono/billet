package egress

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

// THE RULES A NODE HOLDS NO RECORD OF ARE NAMED FROM THE TABLES, CHANGING NOTHING (#1197):
// a guest on either kind of interface whose state directory has no file for it, never one
// it has; and a listing that cannot be read is could-not-tell, never no such rules.
func TestTheRulesANodeHoldsNoRecordOfAreNamed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	h := NewHost(dir, nil, WithRunner(newFakeNft().run))
	keepFile(t, h, Attachment{Key: "billet-ours", Interface: "bt-1", Network: "billet0", Kind: BridgePort}, listed(t, "example.com"))

	maps := map[string]string{
		"billet_egress": `{"nftables":[{"map":{"elem":[["bt-1",{"jump":{"target":"job_billet-ours"}}],` +
			`["bt-2",{"jump":{"target":"job_billet-theirs"}}]]}}]}`,
		"billet_egress_routed": `{"nftables":[{"map":{"elem":[["bw-3",{"jump":{"target":"job_billet-theirs-too"}}]]}}]}`,
	}

	run := func(_ context.Context, script string, args ...string) ([]byte, error) {
		if script != "" || !slices.Contains(args, "list") {
			return nil, fmt.Errorf("an inspection ran %v", args)
		}

		return []byte(maps[args[len(args)-2]]), nil
	}

	got, err := foreignRules(t.Context(), run, dir)
	if err != nil {
		t.Fatal(err)
	}

	want := []ForeignRule{{Key: "billet-theirs", Interface: "bt-2"}, {Key: "billet-theirs-too", Interface: "bw-3"}}
	if !slices.Equal(got, want) {
		t.Fatalf("foreignRules = %+v, want %+v", got, want)
	}

	// AN ABSENT TABLE HOLDS NOTHING; ONE THAT CANNOT BE READ IS COULD-NOT-TELL.
	absentRun := func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("Error: No such file or directory")
	}

	if got, err := foreignRules(t.Context(), absentRun, dir); err != nil || len(got) != 0 {
		t.Errorf("foreignRules over absent tables = %+v, %v, want none", got, err)
	}

	failing := func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("Error: Operation not permitted")
	}

	if _, err := foreignRules(t.Context(), failing, filepath.Join(dir, "x")); err == nil {
		t.Error("foreignRules over tables that could not be read answered no such rules")
	}
}

// NFT'S WORD FOR AN OBJECT THE KERNEL DOES NOT HAVE IS READ IN BOTH FORMS IT WRITES, a
// listing's and a batch's, and the same words from a loader that never started nft are
// not: a removal whose objects are partly gone goes on, and nothing is taken as absent
// that nobody asked the kernel about.
func TestNftsWordForAnAbsentObjectIsReadInBothForms(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]bool{
		"nft -j list map bridge billet_egress guests: exit status 1: Error: No such file or directory": true,
		"nft -f -: exit status 1: Error: Could not process rule: No such file or directory\n" +
			"delete element bridge billet_egress guests { \"bt-7\" }": true,
		"nft -f -: exit status 127: nft: error while loading shared libraries: libnftables.so.1: cannot open " +
			"shared object file: No such file or directory": false,
		"nft -f -: exit status 1: Error: Could not process rule: Operation not permitted": false,
		"nft -f -: exit status 1: Error: Could not process rule: Operation not permitted\n" +
			"include \"/etc/x\": No such file or directory": false,
	} {
		if got := absent(errors.New(msg)); got != want {
			t.Errorf("absent(%q) = %t, want %t", msg, got, want)
		}
	}

	if absent(nil) {
		t.Error("no error read as an absent object")
	}
}
