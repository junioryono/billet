package psi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `full avg10` IS READ FROM THE FULL LINE, and anything else is could-not-tell.
func TestTheFullLinesAvg10IsRead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		body  string
		want  float64
		known bool
	}{
		{body: "some avg10=14.19 avg60=15.36 avg300=18.84 total=1\nfull avg10=12.94 avg60=13.94 avg300=17.47 total=2\n",
			want: 12.94, known: true},
		{body: "some avg10=3.00 avg60=1.00 avg300=1.00 total=1\n"},
		{body: "full avg10=nope avg60=1.00\n"},
		{body: "full avg10=-1.00 avg60=1.00\n"},
		{body: ""},
	} {
		got, known := Full(strings.NewReader(tc.body))
		if got != tc.want || known != tc.known {
			t.Errorf("%q read as %v, %v; want %v, %v", tc.body, got, known, tc.want, tc.known)
		}
	}
}

// A FILE THAT CANNOT BE OPENED IS COULD-NOT-TELL, never zero pressure.
func TestAnUnreadableFileIsNotZeroPressure(t *testing.T) {
	t.Parallel()

	if _, known := ReadFull(filepath.Join(t.TempDir(), "absent")); known {
		t.Fatal("an absent file read as a pressure")
	}

	path := filepath.Join(t.TempDir(), "memory")
	if err := os.WriteFile(path, []byte("full avg10=2.50 avg60=1.00 avg300=0.50 total=9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, known := ReadFull(path); !known || got != 2.5 {
		t.Fatalf("read %v, %v; want 2.5", got, known)
	}
}
