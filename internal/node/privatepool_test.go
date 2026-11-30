package node

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// wireJIT is a registration source across the node wire, at a negotiated version.
type wireJIT struct {
	fakeJIT
	wire int
}

func (w *wireJIT) WireVersion() int { return w.wire }

// unprovenJIT mints locally and cannot prove a pool private.
type unprovenJIT struct{ fakeJIT }

func (*unprovenJIT) ValidatePrivatePool(context.Context, string, string, int) error {
	return errors.New("runner group 1 allows public repositories")
}

// A CONTAINER RUNS UNTRUSTED WORK ONLY WHERE THE MINT IS PROVED PRIVATE (ADR-034):
// through a plane at VersionPrivatePool, which proves it before every mint, or a
// local source that proves it. A plane below that version mints without asking,
// so the node refuses before anything is minted.
func TestAnUntrustedContainerLaunchNeedsAPlaneThatProvesThePoolPrivate(t *testing.T) {
	for name, tc := range map[string]struct {
		source   jitSourceForTest
		refuse   string
		launched int
	}{
		"a plane at the version": {&wireJIT{fakeJIT: fakeJIT{setID: 7}, wire: nodeapi.VersionPrivatePool}, "", 1},
		"an older plane": {&wireJIT{fakeJIT: fakeJIT{setID: 7}, wire: nodeapi.VersionPrivatePool - 1},
			"does not prove its pool private", 0},
		"a local source that proves it": {&fakeJIT{setID: 7}, "", 1},
		"a local source that cannot":    {&unprovenJIT{fakeJIT{setID: 7}}, "allows public repositories", 0},
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakeProvider{kind: config.ProviderDocker, acceptsAll: true}
			a, host := newAllocatorWithHost(t)
			runner := New(a, host, tc.source, p, nil)
			lease := assignedLease(t, a)
			tier := dockerSpec()
			tier.Trust = config.WorkloadUntrusted

			err := runner.Launch(t.Context(), lease, tier, Job{RequestID: 11})

			switch {
			case tc.refuse == "" && err != nil:
				t.Fatalf("Launch: %v", err)
			case tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)):
				t.Fatalf("Launch = %v, want a refusal saying %q", err, tc.refuse)
			}

			if len(p.launched) != tc.launched {
				t.Errorf("started %d containers, want %d", len(p.launched), tc.launched)
			}
			if tc.launched == 0 && len(tc.source.minted()) != 0 {
				t.Errorf("minted %v for a launch it refused", tc.source.minted())
			}
		})
	}
}

// jitSourceForTest is a fake source whose mints a test can read.
type jitSourceForTest interface {
	JITSource
	minted() []string
}

func (f *fakeJIT) minted() []string { return append([]string(nil), f.names...) }
