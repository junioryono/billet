package fleetops

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A COMMAND LINE THAT NAMES NO ONE JOB IS REFUSED BEFORE ANYTHING IS OPENED.
func TestAttachNamesOneJob(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"nothing":          nil,
		"two leases":       {"a", "b"},
		"a run and no job": {"--run", "5"},
		"a job and no run": {"--job", "test", "a"},
		"a run and lease":  {"--run", "5", "--job", "test", "a"},
		"a run of none":    {"--run", "0", "--job", "test"},
	} {
		var out bytes.Buffer

		err := JobsAttach(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}, args)
		if err == nil {
			t.Errorf("%s: no refusal", name)
		}
	}
}

// WHAT IS HELD IS SAID, and a hold whose VM went some other way is not: its row says nothing until its
// bound, and a line offering to open a VM that has gone would send someone after it.
func TestWhatIsHeldIsSaid(t *testing.T) {
	t.Parallel()

	a := waitAllocator(t, ledgertest.Dir(t), nil)
	lease := startWaitedJob(t, a, 1, alloc.HistoryJob{JobID: "job-1"})

	until := time.Now().Add(time.Hour)

	for _, id := range []string{lease, "a-lease-that-has-gone"} {
		if _, err := a.OpenLeaseHold(t.Context(), id, waitTier.Label, until); err != nil {
			t.Fatalf("OpenLeaseHold: %v", err)
		}
	}

	var status, waiting bytes.Buffer

	PrintHolds(t.Context(), cli.Env{Stdout: &status}, a)

	if !strings.Contains(status.String(), lease) {
		t.Errorf("status says %q, without the held lease", status.String())
	}
	if strings.Contains(status.String(), "a-lease-that-has-gone") {
		t.Errorf("status says %q, offering a VM that has gone", status.String())
	}

	sayHolds(t.Context(), cli.Env{Stdout: &waiting}, a)

	if !strings.Contains(waiting.String(), "1 failed jobs' VMs are held") {
		t.Errorf("a wait says %q", waiting.String())
	}
}
