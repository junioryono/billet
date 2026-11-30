package nodeclient

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A NODE RUN BY HAND IS TOLD, NOT ALARMED: with no systemd invocation and no
// runtime directory the missing record is logged at INFO, and every other case
// (a unit's own process, or a directory that is there and wrong) stays an ERROR.
// Serial: the invocation seam is package state.
func TestAMissingRecordDirectoryIsAnErrorOnlyUnderTheUnit(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "registration", "current")

	notADir := filepath.Join(t.TempDir(), "registration")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		path       string
		invocation string
		level      string
	}{
		{"by hand, no directory", missing, "", "level=INFO"},
		{"under the unit, no directory", missing, "0123456789abcdef", "level=ERROR"},
		{"by hand, not a directory", filepath.Join(notADir, "current"), "", "level=ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := SetInvocationIDForTest(func() string { return tc.invocation })
			defer restore()

			var out bytes.Buffer
			recordRegistration(&Client{}, slog.New(slog.NewTextHandler(&out, nil)),
				LoopOptions{RegistrationRecordPath: tc.path})

			if !strings.Contains(out.String(), tc.level) {
				t.Errorf("logged %q, want a line at %s", out.String(), tc.level)
			}
		})
	}
}
