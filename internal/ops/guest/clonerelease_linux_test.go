package guest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestclone"
)

// mayMount says whether this process holds CAP_SYS_ADMIN, which unmounting needs, as its
// status gives its effective capabilities.
func mayMount(t *testing.T) bool {
	t.Helper()

	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}

	for line := range strings.SplitSeq(string(status), "\n") {
		if hex, ok := strings.CutPrefix(line, "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(hex), 16, 64)
			if err != nil {
				t.Fatal(err)
			}

			return caps&(1<<21) != 0
		}
	}

	t.Fatal("this process's status gives no effective capabilities")

	return true
}

// A FORK'S COPY SAYS NOTHING WHILE ITS VIEW IS STILL MOUNTED (#1150): `billet guest clone
// fork`, handed a view that is a mount point it cannot let go of, leaves its outcome
// pending, whether the copy was refused or the request could not be read, and says why.
//
// /proc stands for a view that will not let go: a mount point of its own, which a process
// that is not root is refused the unmount of. As root the command would unmount it, so the
// test runs only as anyone else.
func TestAForksOutcomeIsNotSaidWhileItsViewIsMounted(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 || mayMount(t) {
		t.Skip("a process that may unmount would unmount /proc")
	}

	for name, request := range map[string]string{
		"a copy refused":                `{"branch":"billet/fork"}`,
		"a request that cannot be read": `not a request`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join(t.TempDir(), "clone")
			checkout := t.TempDir()

			// THE RELEASE ASKED AGAIN UNTIL ITS CONTEXT ENDS, which this one soon does.
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()

			var stderr bytes.Buffer

			err := Run(ctx, cli.Env{Stdin: strings.NewReader(request), Stdout: &bytes.Buffer{}, Stderr: &stderr},
				[]string{"clone", "fork", "--view", "/proc", "--checkout", checkout, "--dir", dir})
			if err == nil || !strings.Contains(err.Error(), "let go of the view") {
				t.Fatalf("a copy whose view would not let go = %v, want an error saying so", err)
			}

			got, readErr := guestclone.ReadOutcome(dir)
			if readErr != nil || got.State != guestclone.Pending {
				t.Errorf("the outcome said while the view was mounted is %+v, %v; want pending", got, readErr)
			}
		})
	}
}
