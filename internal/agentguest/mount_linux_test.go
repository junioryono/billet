//go:build linux

package agentguest

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
)

func aHome() agentauth.Home {
	return agentauth.Home{
		FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
		Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
		FS:       "homes",
		Path:     "/volumes/billet/h0/630acf60-1373-4b66-97ea-36306f84bb09",
		Entity:   "billet-home-billet-h0",
		Key:      "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA==",
	}
}

// WHAT A HOME IS NEVER MOUNTED ON IS REFUSED BEFORE THE KERNEL IS ASKED: a symlink,
// a file, a directory with files in it, and a home that is not valid.
func TestAHomeIsNeverMountedWhereItShouldNotBe(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	full := filepath.Join(dir, "full")
	if err := os.Mkdir(full, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(full, "login"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		target string
		home   agentauth.Home
		want   string
	}{
		"a symlink":       {link, aHome(), "as a directory"},
		"a file":          {file, aHome(), "as a directory"},
		"files in it":     {full, aHome(), "not an empty directory"},
		"an invalid home": {empty, agentauth.Home{}, "fsid"},
	} {
		err := Mount(tc.home, tc.target, -1)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}

		if err != nil && strings.Contains(err.Error(), aHome().Key.Reveal()) {
			t.Errorf("%s: the refusal quotes the key: %v", name, err)
		}
	}
}

// A TARGET WITH NO HOME ON IT IS ALREADY UNMOUNTED: an answer, not an error.
func TestUnmountingWhereNoHomeIsMountedIsAnAnswer(t *testing.T) {
	t.Parallel()

	if err := Unmount(t.TempDir()); err != nil {
		t.Errorf("Unmount of a plain directory: %v", err)
	}

	if err := Unmount(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("Unmount of a path that is not there read as unmounted")
	}
}
