package host

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// A NODE WITHOUT A ROOT POOL PRINTS NOTHING; ONE CHECKED WITHOUT ROOT SAYS IT COULD
// NOT TELL, never that the drive is fine, and runs nothing; ONE CHECKED AS ROOT ON A
// DRIVE THE PROOF REFUSES FAILS, as the node's start would.
func TestTheRootPoolCheckSaysWhatTheStartWillFind(t *testing.T) {
	t.Parallel()

	ran := false
	run := func(context.Context, string, ...string) ([]byte, error) {
		ran = true

		return nil, nil
	}

	pooled := &config.Config{Node: &config.NodeConfig{Firecracker: &config.FirecrackerConfig{
		RootPool: &config.RootPoolConfig{Metadata: "/dev/disk/by-partlabel/billet-test-absent-metadata",
			Data: "/dev/disk/by-partlabel/billet-test-absent-data", FillLimitPercent: 85},
	}}}

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out}

	if err := checkRootPool(t.Context(), env, &config.Config{Node: &config.NodeConfig{
		Firecracker: &config.FirecrackerConfig{}}}, run, true); err != nil || out.Len() != 0 || ran {
		t.Errorf("a node without a root pool answered %v and printed %q", err, out.String())
	}

	if err := checkRootPool(t.Context(), env, pooled, run, false); err != nil ||
		!strings.Contains(out.String(), "cannot be told without root") || ran {
		t.Errorf("a check without root answered %v, printed %q, ran %v", err, out.String(), ran)
	}

	out.Reset()
	if err := checkRootPool(t.Context(), env, pooled, run, true); err == nil ||
		!strings.Contains(err.Error(), "will not start") {
		t.Errorf("a pool on devices the proof cannot find answered %v", err)
	}
}
