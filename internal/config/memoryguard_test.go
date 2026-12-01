package config

import (
	"strings"
	"testing"
)

// A MEMORY GUARD LOADS WHERE IT MEANS SOMETHING, with its defaults, and is refused
// where it cannot (#754): a cloud node's host memory says nothing about its guests,
// a pressure outside what the kernel reports refuses every reading or none, and a
// reserve at a stated max_memory could never buy.
func TestAMemoryGuardIsRefusedWhereItCannotMeanWhatItSays(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{
			name: "a firecracker host's guard loads",
			body: strings.Replace(validConfig, "  name: epyc-1",
				"  name: epyc-1\n  memory_guard:\n    min_available: 32GiB\n    max_full_pressure: 2.5", 1),
		},
		{
			name: "an empty guard loads with its defaults",
			body: strings.Replace(validConfig, "  name: epyc-1", "  name: epyc-1\n  memory_guard: {}", 1),
		},
		{
			name: "a pressure of zero is refused",
			body: strings.Replace(validConfig, "  name: epyc-1",
				"  name: epyc-1\n  memory_guard:\n    max_full_pressure: 0", 1),
			want: "node.memory_guard.max_full_pressure must be above 0 and at most 100",
		},
		{
			name: "a pressure above 100 is refused",
			body: strings.Replace(validConfig, "  name: epyc-1",
				"  name: epyc-1\n  memory_guard:\n    max_full_pressure: 101", 1),
			want: "node.memory_guard.max_full_pressure must be above 0 and at most 100",
		},
		{
			name: "a reserve at a stated max_memory is refused",
			body: strings.Replace(validConfig, "  name: epyc-1",
				"  name: epyc-1\n  max_memory: 8GiB\n  memory_guard: {}", 1),
			want: "node.memory_guard.min_available 8GiB is not less than node.max_memory 8GiB",
		},
		{
			name: "on a cloud node is refused",
			body: cloudConfig(t, "  max_memory: 256GiB\n", "  max_memory: 256GiB\n  memory_guard: {}\n"),
			want: "node.memory_guard is set, but with node.provider ec2 the guests do not run on this host",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))

			if tc.want == "" {
				if err != nil {
					t.Fatalf("Load = %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load = %v, want a refusal saying %q", err, tc.want)
			}
		})
	}
}

// THE DEFAULTS APPLY TO WHAT WAS NOT WRITTEN, and a written value is kept.
func TestAMemoryGuardsDefaultsFillWhatWasNotWritten(t *testing.T) {
	t.Parallel()

	var empty MemoryGuard
	if got := empty.EffectiveMinAvailable(); got != DefaultMemoryGuardMinAvailable {
		t.Errorf("min_available = %s, want the default %s", got, DefaultMemoryGuardMinAvailable)
	}
	if got := empty.EffectiveMaxFullPressure(); got != DefaultMemoryGuardMaxFullPressure {
		t.Errorf("max_full_pressure = %v, want the default %v", got, DefaultMemoryGuardMaxFullPressure)
	}

	pressure := 1.5
	set := MemoryGuard{MinAvailable: 32 * GiB, MaxFullPressure: &pressure}
	if set.EffectiveMinAvailable() != 32*GiB || set.EffectiveMaxFullPressure() != 1.5 {
		t.Errorf("a written guard read as %s and %v", set.EffectiveMinAvailable(), set.EffectiveMaxFullPressure())
	}
}
