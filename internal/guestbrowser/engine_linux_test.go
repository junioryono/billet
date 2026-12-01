//go:build linux

package guestbrowser

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// countingPack counts what is read of it.
type countingPack struct{ read int }

func (c *countingPack) Read(p []byte) (int, error) {
	c.read += len(p)

	return 0, io.EOF
}

// tripwire is an executable that leaves a file behind if it is ever run.
func tripwire(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "chrome")

	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	return bin, ran
}

// NOTHING STARTS BEFORE THE BARRIER: without its proof a start is refused before the
// pack is read and before anything is run.
func TestAStartWithoutTheBarriersProofRunsNothing(t *testing.T) {
	t.Parallel()

	bin, ran := tripwire(t)
	marker := filepath.Join(t.TempDir(), "unique")

	e := NewEngine(Config{Chrome: bin, Xvfb: bin, User: "nobody", State: t.TempDir(),
		PolicyDir: t.TempDir(), FontDirs: []string{}})
	e.cfg.marker, e.cfg.markerOwner = marker, uint32(os.Getuid()) //nolint:gosec // a uid

	pack := &countingPack{}

	if _, err := e.Start(t.Context(), validIdentity(), pack); !errors.Is(err, ErrNotUnique) {
		t.Fatalf("Start = %v, want ErrNotUnique", err)
	}

	if pack.read != 0 {
		t.Error("the pack was read before the barrier was proved")
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the browser was run before the barrier was proved")
	}

	if e.Status() != StateIdle {
		t.Errorf("Status = %q after a refused start", e.Status())
	}

	// WITH THE PROOF THERE, the same start goes on to its next check: the fonts.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Start(t.Context(), validIdentity(), pack); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("with the proof, Start = %v, want the fonts' mismatch", err)
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the browser was run for an identity whose fonts differ")
	}
}

func TestAStopOfNoBrowser(t *testing.T) {
	t.Parallel()

	e := NewEngine(Config{State: t.TempDir()})

	if saved, err := e.Stop(t.Context(), false); err != nil || saved != nil {
		t.Errorf("a stop without a save of no browser: %v, %v", saved, err)
	}

	if _, err := e.Stop(t.Context(), true); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a save of no browser: %v, want ErrNotRunning", err)
	}
}

func TestDevToolsActivePortIsReadStrictly(t *testing.T) {
	t.Parallel()

	port, path, ok := parsePortFile("45289\n" + testBrowserPath)
	if !ok || port != 45289 || path != testBrowserPath {
		t.Errorf("parsePortFile = %d %q %v", port, path, ok)
	}

	for _, s := range []string{"", "45289", "0\n" + testBrowserPath, "70000\n" + testBrowserPath,
		"45289\n/devtools/page/x", "45289\n" + testBrowserPath + "/../x", "x\n" + testBrowserPath} {
		if _, _, ok := parsePortFile(s); ok {
			t.Errorf("%q was read as a port file", strings.ReplaceAll(s, "\n", `\n`))
		}
	}
}
