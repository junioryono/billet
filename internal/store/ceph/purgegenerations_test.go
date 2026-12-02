package ceph

import (
	"slices"
	"strings"
	"testing"
)

// A BUILDER'S CLONE IN THE TRASH STILL CARRYING A CAPTURE'S GENERATION IS EMPTIED OF IT AND
// DELETED (#1267). `trash rm` of a clone with a snapshot exits 39, which the purge otherwise
// reads as a child holding it, for ever (measured 2026-12-02, Ceph 20.2.0): a create cut
// short can land after its teardown's last look, and an older billet's lost answer left
// such clones too. Only a builder's clone, only when everything it carries is a generation,
// each removed by its name; anything else holds it as before.
func TestAPurgeEmptiesABuildersTrashedCloneOfItsGenerations(t *testing.T) {
	t.Parallel()

	const id = "id-builder"

	for _, c := range []struct {
		name      string
		image     string
		snapshots []string
		purged    bool
	}{
		{"a builder's clone carrying generations", testBuilderClone,
			[]string{"g20261202092212", "g20261202092310"}, true},
		{"a builder's clone carrying something else too", testBuilderClone,
			[]string{"g20261202092212", "view-1"}, false},
		{"another image of billet's carrying a generation", "billet-abc", []string{"g20261202092212"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.trash[id] = c.image

			for _, s := range c.snapshots {
				f.snapshots["billet-cache/"+c.image+"@"+s] = true
			}

			n, err := cacheClient(t, f).PurgeTrash(t.Context())
			if err != nil {
				t.Fatalf("PurgeTrash: %v", err)
			}

			_, left := f.trash[id]

			if c.purged != !left || (c.purged && n != 1) {
				t.Fatalf("purged %d, the entry left %t, want it purged %t", n, left, c.purged)
			}

			var removed []string

			for _, call := range f.calls {
				if slices.Contains(call, "snap") && slices.Contains(call, "rm") {
					removed = append(removed, strings.Join(call, " "))
				}
			}

			if !c.purged {
				if len(removed) != 0 {
					t.Errorf("snapshots were removed from an entry that is not the purge's to empty: %v", removed)
				}

				return
			}

			if len(removed) != len(c.snapshots) {
				t.Fatalf("removed %v, want each of %v by its name", removed, c.snapshots)
			}

			for _, s := range c.snapshots {
				if !slices.ContainsFunc(removed, func(call string) bool {
					return strings.Contains(call, "--image-id "+id) && strings.HasSuffix(call, "--snap "+s) &&
						strings.Contains(call, "--rbd_blocklist_on_break_lock false")
				}) {
					t.Errorf("%s was not removed by the entry's id, keeping the kernel client: %v", s, removed)
				}
			}
		})
	}
}
