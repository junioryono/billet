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
