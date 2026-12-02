package hostupgrade

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/upgradeclaim"
)

// WHAT CLAIMS THE ROOT, BY ITS SHAPE (#1256): nothing; a transaction's link, read
// with its journal, a relative one resolved against the root; a link whose
// journal is gone; a converge's guard directory; the role's pointer file; and a
// claim that cannot be examined.
func TestReadClaimSaysWhatClaimsTheRoot(t *testing.T) {
	t.Parallel()

	t.Run("no root", func(t *testing.T) {
		t.Parallel()

		got := ReadClaim(filepath.Join(t.TempDir(), "absent"))
		if got != (upgradeclaim.Claim{State: upgradeclaim.StateNone}) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("a cordoned transaction", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		dir := filepath.Join(root, "upgrade-1")

		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		j := &Journal{Dir: dir, FromVersion: "v0.53.0", ToVersion: "v0.54.0", RolloutID: "r1",
			Step: StepRolledBack, Failure: "the node did not start"}
		if err := j.Write(); err != nil {
			t.Fatal(err)
		}

		// SPELLED AS THE UPDATER WRITES IT: the root, a separator and one name.
		if err := os.Symlink(dir, filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
			t.Fatal(err)
		}

		want := upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindHostUpgrade, Dir: dir,
			Step: "rolled_back", Failure: "the node did not start", RolloutID: "r1",
			FromVersion: "v0.53.0", ToVersion: "v0.54.0"}
		if got := ReadClaim(root); got != want {
			t.Fatalf("got %+v\nwant %+v", got, want)
		}
	})

	// A LINK OUT OF THE ROOT IS REPORTED, NEVER ITS JOURNAL: a journal elsewhere
	// is not this host's transaction, whatever it records.
	for _, target := range []string{"elsewhere", "../outside/upgrade-1", "upgrade-1/deeper", "upgrade-1"} {
		t.Run("a link to "+target, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()
			root := filepath.Join(base, "upgrades")

			for _, dir := range []string{filepath.Join(base, "outside", "upgrade-1"), filepath.Join(root, "upgrade-1", "deeper"),
				filepath.Join(base, "elsewhere")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				j := &Journal{Dir: dir, FromVersion: "v1", ToVersion: "v2", Step: StepRolledBack, Failure: "forged"}
				if err := j.Write(); err != nil {
					t.Fatal(err)
				}
			}

			link := target
			if target == "elsewhere" {
				link = filepath.Join(base, "elsewhere")
			}

			if err := os.Symlink(link, filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
				t.Fatal(err)
			}

			got := ReadClaim(root)
			if got.State != upgradeclaim.StateHeld || got.Kind != upgradeclaim.KindHostUpgrade ||
				got.Failure != "" || got.Step != "" || !strings.Contains(got.Reason, "not a recovery directory") {
				t.Fatalf("a link to %s read as %+v, want held with the reason and no journal", target, got)
			}
		})
	}

	// A FIFO WHERE THE RECOVERY DIRECTORY SHOULD BE IS REFUSED, never waited on: a
	// node reads its claim on its way to stopping too.
	t.Run("a link to a FIFO", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		fifo := filepath.Join(root, "upgrade-1")

		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(fifo, filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
			t.Fatal(err)
		}

		read := make(chan upgradeclaim.Claim, 1)

		go func() { read <- ReadClaim(root) }()

		select {
		case got := <-read:
			if got.State != upgradeclaim.StateHeld || got.Reason == "" || got.Step != "" {
				t.Fatalf("a link to a FIFO read as %+v, want held with a reason", got)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("reading a claim whose link names a FIFO did not return")
		}
	})

	// A LINK TO A LINK IN THE ROOT, OR TO THE ROLE'S TRANSACTION, OR UNDER A ROOT
	// THAT IS ITSELF A LINK, is never read as this program's journal.
	t.Run("a link to a link in the root", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		dir := filepath.Join(root, "upgrade-1")

		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := (&Journal{Dir: dir, Step: StepRolledBack, Failure: "forged"}).Write(); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(dir, filepath.Join(root, "upgrade-2")); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(filepath.Join(root, "upgrade-2"), filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
			t.Fatal(err)
		}

		if got := ReadClaim(root); got.Failure != "" || got.Reason == "" {
			t.Fatalf("a link to a link read as %+v, want its reason and no journal", got)
		}
	})

	t.Run("the role's transaction", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		dir := filepath.Join(root, "upgrade-1")

		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, "manifest.yml"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(dir, filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
			t.Fatal(err)
		}

		if got := ReadClaim(root); got != (upgradeclaim.Claim{State: upgradeclaim.StateHeld,
			Kind: upgradeclaim.KindOther}) {
			t.Fatalf("the role's journal behind the top-level link read as %+v, want a shape to inspect", got)
		}
	})

	t.Run("a guard holding the role's pointer", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		guard := filepath.Join(root, upgradeclaim.ActivePointer)

		if err := os.Mkdir(guard, 0o700); err != nil {
			t.Fatal(err)
		}

		for _, name := range []string{"guard.json", "recovery"} {
			if err := os.WriteFile(filepath.Join(guard, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if got := ReadClaim(root); got != (upgradeclaim.Claim{State: upgradeclaim.StateHeld,
			Kind: upgradeclaim.KindGuardedTransaction}) {
			t.Fatalf("a guard holding the role's pointer read as %+v", got)
		}
	})

	t.Run("a guard whose record is not a file", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, upgradeclaim.ActivePointer, "guard.json"), 0o700); err != nil {
			t.Fatal(err)
		}

		if got := ReadClaim(root); got != (upgradeclaim.Claim{State: upgradeclaim.StateHeld,
			Kind: upgradeclaim.KindOther}) {
			t.Fatalf("a guard whose record is a directory read as %+v, want a shape to inspect", got)
		}
	})

	t.Run("a root that is a link", func(t *testing.T) {
		t.Parallel()

		target := t.TempDir()
		if err := os.Mkdir(filepath.Join(target, upgradeclaim.ActivePointer), 0o700); err != nil {
			t.Fatal(err)
		}

		root := filepath.Join(t.TempDir(), "upgrades")
		if err := os.Symlink(target, root); err != nil {
			t.Fatal(err)
		}

		if got := ReadClaim(root); got.State != upgradeclaim.StateUnreadable {
			t.Fatalf("a root that is a link read as %+v, want unreadable", got)
		}
	})

	t.Run("a link whose journal is gone", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
			t.Fatal(err)
		}

		got := ReadClaim(root)
		if got.State != upgradeclaim.StateHeld || got.Kind != upgradeclaim.KindHostUpgrade ||
			!strings.Contains(got.Reason, "no upgrade is in progress") {
			t.Fatalf("got %+v", got)
		}
	})

	for _, tc := range []struct {
		name string
		make func(path string) error
		kind upgradeclaim.Kind
	}{
		{"a converge's guard", func(p string) error {
			if err := os.Mkdir(p, 0o700); err != nil {
				return err
			}

			return os.WriteFile(filepath.Join(p, "guard.json"), []byte("{}"), 0o600)
		}, upgradeclaim.KindConvergeGuard},
		{"a guard that never finished its publication", func(p string) error { return os.Mkdir(p, 0o700) },
			upgradeclaim.KindUnpublishedGuard},
		{"the role's pointer", func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) },
			upgradeclaim.KindLegacyRole},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			if err := tc.make(filepath.Join(root, upgradeclaim.ActivePointer)); err != nil {
				t.Fatal(err)
			}

			if got := ReadClaim(root); got != (upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: tc.kind}) {
				t.Fatalf("got %+v", got)
			}
		})
	}

	t.Run("a root that cannot be examined", func(t *testing.T) {
		t.Parallel()

		if os.Geteuid() == 0 {
			t.Skip("root reads a directory its mode refuses")
		}

		root := t.TempDir()
		if err := os.Chmod(root, 0o000); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := os.Chmod(root, 0o700); err != nil {
				t.Errorf("give the root back its mode, so it can be removed: %v", err)
			}
		})

		got := ReadClaim(root)
		if got.State != upgradeclaim.StateUnreadable || !strings.Contains(got.Reason, "permission denied") {
			t.Fatalf("got %+v", got)
		}
	})
}
