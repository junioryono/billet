package provider

import (
	"strings"
	"testing"
)

// A SCOPE IS COMPARED EXACTLY, so only one a node can hold byte for byte is accepted:
// printable ASCII, present, and short enough to carry on every restore.
func TestCheckScopeAcceptsOnlyAScopeANodeCanCompareExactly(t *testing.T) {
	t.Parallel()

	for _, scope := range []string{"repository:acme/app", "workspace:0123abcd", "~", strings.Repeat("s", 256)} {
		if err := CheckScope(scope); err != nil {
			t.Errorf("CheckScope(%q) = %v, want it accepted", scope, err)
		}
	}

	for _, tc := range []struct{ scope, says string }{
		{"", "empty"},
		{strings.Repeat("s", 257), "257 bytes"},
		{"repository:acme/app\n", "0xa"},
		{"répo", "0xc3"},
		{"tab\there", "0x9"},
		{"del\x7f", "0x7f"},
		{"-repository:acme/app", `'-'`},
		{" repository:acme/app", `' '`},
	} {
		if err := CheckScope(tc.scope); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("CheckScope(%q) = %v, want a refusal saying %q", tc.scope, err, tc.says)
		}
	}
}

// EVERY FIELD OF THE EVIDENCE IS REQUIRED, and Missing names each one left empty.
func TestMissingNamesEachEmptyFieldOfTheEvidence(t *testing.T) {
	t.Parallel()

	full := SnapshotEvidence{
		Deployment: "d", Builder: "b", Scope: "s", Disk: "g@g1", Fingerprint: "sha256:f",
		Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}

	if missing := full.Missing(); missing != "" {
		t.Fatalf("Missing() = %q for evidence with every field", missing)
	}

	for _, tc := range []struct {
		name  string
		clear func(*SnapshotEvidence)
	}{
		{"deployment", func(e *SnapshotEvidence) { e.Deployment = "" }},
		{"builder", func(e *SnapshotEvidence) { e.Builder = "" }},
		{"scope", func(e *SnapshotEvidence) { e.Scope = "" }},
		{"system disk", func(e *SnapshotEvidence) { e.Disk = "" }},
		{"fingerprint", func(e *SnapshotEvidence) { e.Fingerprint = "" }},
		{"record digest", func(e *SnapshotEvidence) { e.Record = "" }},
		{"state digest", func(e *SnapshotEvidence) { e.State = "" }},
		{"memory digest", func(e *SnapshotEvidence) { e.Memory = "" }},
	} {
		e := full
		tc.clear(&e)

		if missing := e.Missing(); missing != tc.name {
			t.Errorf("Missing() = %q with the %s cleared", missing, tc.name)
		}
	}
}

// A JOB IS THE ZERO VALUE, so every spec built before workloads existed is one.
func TestTheZeroWorkloadIsAJob(t *testing.T) {
	t.Parallel()

	var spec Spec
	if spec.Workload != WorkloadJob || spec.Workload.String() != "job" {
		t.Errorf("a zero Spec runs %s", spec.Workload)
	}

	if got := WorkloadGoldenBuild.String(); got != "golden-build" {
		t.Errorf("WorkloadGoldenBuild is %q", got)
	}

	if got := Workload(9).String(); got != "workload(9)" {
		t.Errorf("an unknown workload is %q", got)
	}
}
