package node

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// setRecordingJIT mints locally and records the scale set each proof was asked
// about, so a test can tell the resolved set's id from a name; refuse fails the
// proof for one set id.
type setRecordingJIT struct {
	fakeJIT
	asked  []int
	refuse int
}

func (s *setRecordingJIT) ValidatePrivatePool(_ context.Context, _, _ string, scaleSetID int) error {
	s.asked = append(s.asked, scaleSetID)
	if scaleSetID == s.refuse {
		return errors.New("the group allows public repositories")
	}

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

// A FAILED LOCAL PROOF DROPS THE CACHED SCALE SET, as a failed mint does: a set
// recreated under the same name has another id, and the next launch proves that
// one rather than refusing forever on the old.
func TestAFailedLocalPrivatePoolProofResolvesTheSetAgain(t *testing.T) {
	source := &setRecordingJIT{fakeJIT: fakeJIT{setID: 7}, refuse: 7}
	p := &fakeProvider{kind: config.ProviderDocker, acceptsAll: true}
	a, host := newAllocatorWithHost(t)
	runner := New(a, host, source, p, nil)
	tier := dockerSpec()
	tier.Trust = config.WorkloadUntrusted

	if err := runner.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11}); err == nil {
		t.Fatal("a launch whose pool was not proved private succeeded")
	}

	if len(p.launched) != 0 {
		t.Fatalf("started %d containers for a pool not proved private", len(p.launched))
	}

	source.setID = 8

	if err := runner.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 12}); err != nil {
		t.Fatalf("Launch after the set was recreated: %v", err)
	}

	if source.describes != 2 {
		t.Errorf("the scale set was resolved %d times, want 2: the failed proof kept its cached id", source.describes)
	}

	if len(source.asked) != 2 || source.asked[1] != 8 {
		t.Errorf("the proofs were asked about scale sets %v, want [7 8]", source.asked)
	}
}
