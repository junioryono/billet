package node

import (
	"context"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// setRecordingJIT mints locally and records the scale set each proof was asked
// about, so a test can tell the resolved set's id from a name.
type setRecordingJIT struct {
	fakeJIT
	asked []int
}

func (s *setRecordingJIT) ValidatePrivatePool(_ context.Context, _, _ string, scaleSetID int) error {
	s.asked = append(s.asked, scaleSetID)

	return nil
}

// A LOCAL PROOF IS ABOUT THE SCALE SET THE REGISTRATION JOINS (ADR-034): the
// resolved set's id, not zero, which would fall back to the group's name.
func TestALocalPrivatePoolProofNamesTheResolvedScaleSet(t *testing.T) {
	source := &setRecordingJIT{fakeJIT: fakeJIT{setID: 7}}
	p := &fakeProvider{kind: config.ProviderDocker, acceptsAll: true}
	a, host := newAllocatorWithHost(t)
	runner := New(a, host, source, p, nil)
	tier := dockerSpec()
	tier.Trust = config.WorkloadUntrusted

	if err := runner.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if len(source.asked) != 1 || source.asked[0] != 7 {
		t.Errorf("the proof was asked about scale sets %v, want [7], the set the registration joins", source.asked)
	}
}
