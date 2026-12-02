package ceph

import (
	"errors"
	"testing"
)

// A CAPTURE'S GENERATION IS ONE ITS CLONE IS PROVED NOT TO HOLD (#1267): the second of the
// capture, or the next one free while the clone's own listing holds it, so its teardown
// never removes a snapshot that was there before; a listing that cannot be read names none.
func TestACapturesGenerationIsOneTheCloneDoesNotHold(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, list string
		listErr    error
		want       string
	}{
		{"a clone that holds none", `[]`, nil, testCaptureGeneration},
		{"a clone that holds that second's", `[{"id":1,"name":"g20261021030405"}]`, nil, "g20261021030406"},
		{"a clone that holds two seconds'", `[{"id":1,"name":"g20261021030405"},{"id":2,"name":"g20261021030406"}]`,
			nil, "g20261021030407"},
		{"a listing with an entry it cannot read", `[{"id":1}]`, nil, ""},
		{"a listing that fails", "", errors.New("rbd: (110) Connection timed out"), ""},
	} {
		f := newCloneFake()
		f.snapList, f.snapListErr = c.list, c.listErr

		got, err := cloneClient(t, f).FreeGeneration(t.Context(), testBuilderClone, testPublishedAt)

		switch {
		case c.want == "" && err == nil:
			t.Errorf("%s: FreeGeneration = %q, want could-not-tell", c.name, got)
		case c.want != "" && (err != nil || got != c.want):
			t.Errorf("%s: FreeGeneration = %q, %v, want %q", c.name, got, err, c.want)
		}

		f.ran(t, "snap", "ls", "billet-cache/"+testBuilderClone)
	}

	if _, err := cloneClient(t, newCloneFake()).FreeGeneration(t.Context(), testGolden, testPublishedAt); err == nil {
		t.Error("FreeGeneration named a generation for a golden's disk")
	}
}
