package config

import "testing"

// A MACHINE'S MEMORY READS AS A PERSON WOULD SAY IT: an exact whole MiB or
// larger stays exact, and anything else is the largest unit it reaches, to one
// decimal, marked approximate. String, which configs are written with, is
// unchanged.
func TestApproxIsForReadingAndStringIsUnchanged(t *testing.T) {
	t.Parallel()

	for size, want := range map[ByteSize]string{
		0:                   "0B",
		26 * GiB:            "26GiB",
		512 * MiB:           "512MiB",
		32306640 * KiB:      "~30.8GiB",
		1536 * KiB:          "~1.5MiB",
		3 * KiB:             "~3.0KiB",
		100:                 "100B",
		2*TiB + 512*GiB + 1: "~2.5TiB",
	} {
		if got := size.Approx(); got != want {
			t.Errorf("ByteSize(%d).Approx() = %q, want %q", int64(size), got, want)
		}
	}

	if got := (32306640 * KiB).String(); got != "32306640KiB" {
		t.Errorf("String() changed to %q; generated configs write it", got)
	}
}
